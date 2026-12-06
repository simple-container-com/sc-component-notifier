// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package channel

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
)

// TestRefuseInternalIPClassifies pins the predicate both layers of the
// SSRF guard share.
//
// Every case is a range, not an address: 169.254.169.254 is the famous
// one, but the guard has to hold for the whole /16 and for IPv6's
// equivalents, because an attacker picks the form that is not covered.
func TestRefuseInternalIPClassifies(t *testing.T) {
	for _, tc := range []struct{ ip, want string }{
		{"127.0.0.1", "loopback"},
		{"127.5.5.5", "loopback"},
		{"::1", "loopback"},
		{"169.254.169.254", "link-local"}, // the cloud metadata endpoint
		{"169.254.0.1", "link-local"},
		{"fe80::1", "link-local"},
		{"ff02::1", "link-local"}, // link-local MULTICAST, a separate predicate
		{"0.0.0.0", "unspecified"},
		{"::", "unspecified"},
		{"10.0.0.5", "private"},
		{"172.16.3.4", "private"},
		{"172.31.255.254", "private"}, // the far edge of 172.16/12
		{"192.168.1.10", "private"},
		{"fd00::1", "private"}, // IPv6 unique-local
	} {
		t.Run(tc.ip, func(t *testing.T) {
			err := RefuseInternalIP(net.ParseIP(tc.ip))
			if err == nil {
				t.Fatalf("%s accepted as a delivery destination", tc.ip)
			}
			if !errors.Is(err, ErrInternalDestination) {
				t.Errorf("error does not wrap ErrInternalDestination, so the send path cannot classify it permanent: %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not say %q", err, tc.want)
			}
			if !strings.Contains(err.Error(), tc.ip) {
				t.Errorf("error %q does not name the address, so an operator cannot tell which one was refused", err)
			}
		})
	}

	// Public addresses pass. Without this half the test would be
	// satisfied by `return error` — and a guard that refuses everything
	// is a notifier that never notifies, which is the failure mode this
	// component exists to avoid.
	for _, ok := range []string{
		"93.184.216.34",
		"8.8.8.8",
		"2606:2800:220:1:248:1893:25c8:1946",
		"172.32.0.1", // just OUTSIDE 172.16/12
		"172.15.0.1", // just below it
	} {
		if err := RefuseInternalIP(net.ParseIP(ok)); err != nil {
			t.Errorf("refused the public address %s: %v", ok, err)
		}
	}
}

// TestRefuseInternalDialFailsClosedOnAnUnparseableAddress: Control is a
// security gate, and an address shape we do not recognise is a reason to
// stop rather than to assume well. Fail-open here would be a bypass
// worth finding.
func TestRefuseInternalDialFailsClosedOnAnUnparseableAddress(t *testing.T) {
	for _, addr := range []string{
		"",
		"not-an-address",
		"192.168.1.1",  // no port: SplitHostPort fails
		"hostname:443", // a NAME post-resolution means something is wrong
	} {
		err := refuseInternalDial("tcp", addr, syscall.RawConn(nil))
		if err == nil {
			t.Errorf("dial to %q was allowed; this gate must fail closed", addr)
			continue
		}
		if !errors.Is(err, ErrInternalDestination) {
			t.Errorf("addr %q: error does not wrap ErrInternalDestination: %v", addr, err)
		}
	}

	// A well-formed public address still passes, so the above is not
	// passing by refusing everything.
	if err := refuseInternalDial("tcp", "93.184.216.34:443", syscall.RawConn(nil)); err != nil {
		t.Errorf("a public host:port was refused: %v", err)
	}
}

// TestGuardedClientBlocksTheConnection is the end-to-end proof at this
// layer: the guard must stop the CONNECTION, not merely report after the
// fact. If the request reaches the handler, the metadata endpoint has
// already answered and the response body is already in our process.
func TestGuardedClientBlocksTheConnection(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write([]byte("secret-credential"))
	}))
	t.Cleanup(srv.Close)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := NewHTTPClient().Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("the guarded client connected to a loopback server")
	}
	if !errors.Is(err, ErrInternalDestination) {
		t.Fatalf("failed for some other reason than the guard: %v", err)
	}
	if hits != 0 {
		t.Errorf("the handler ran %d time(s): the guard did not prevent the connection", hits)
	}

	// The unguarded client reaches the same server. This is what makes
	// the assertion above about the GUARD rather than about the server
	// being unreachable.
	req2, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp2, err := NewUnguardedHTTPClient().Do(req2)
	if err != nil {
		t.Fatalf("the unguarded client could not reach the test server either, so the test above proves nothing: %v", err)
	}
	resp2.Body.Close()
	if hits != 1 {
		t.Errorf("handler hits = %d, want 1", hits)
	}
}

// TestGuardedTransportKeepsTheStdlibDefaults: the guard is a DialContext
// override on a clone of http.DefaultTransport, not a bare
// &http.Transport{}. A hand-rolled transport loses connection pooling,
// HTTP/2 and proxy support — which is how a security fix becomes a
// latency regression nobody connects back to it.
func TestGuardedTransportKeepsTheStdlibDefaults(t *testing.T) {
	def, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Skip("http.DefaultTransport is no longer *http.Transport")
	}
	got := guardedTransport()

	if got.MaxIdleConns != def.MaxIdleConns {
		t.Errorf("MaxIdleConns = %d, want the stdlib default %d", got.MaxIdleConns, def.MaxIdleConns)
	}
	if got.IdleConnTimeout != def.IdleConnTimeout {
		t.Errorf("IdleConnTimeout = %s, want the stdlib default %s", got.IdleConnTimeout, def.IdleConnTimeout)
	}
	if got.ForceAttemptHTTP2 != def.ForceAttemptHTTP2 {
		t.Errorf("ForceAttemptHTTP2 = %v, want the stdlib default %v", got.ForceAttemptHTTP2, def.ForceAttemptHTTP2)
	}
	if got.Proxy == nil {
		t.Error("Proxy is nil: the clone dropped proxy support")
	}
	if got.DialContext == nil {
		t.Fatal("DialContext is nil, so the guard is not installed at all")
	}
}
