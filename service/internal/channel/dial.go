// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package channel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"syscall"
	"time"
)

// ErrInternalDestination marks a connection refused because the address
// dialled is internal.
//
// A sentinel rather than a string match because the send path has to
// CLASSIFY it: a refused destination is a configuration fault, not a
// blip, so it must be wrapped Permanent and give up immediately instead
// of burning five attempts on an address that will be refused every
// time. Without this, the delivery log would show "attempts: 5,
// transient" for what is actually "this URL is not allowed".
var ErrInternalDestination = errors.New("destination is an internal address")

// RefuseInternalIP reports why ip must not be a delivery destination.
//
// ONE predicate, called from both layers of the webhook SSRF guard:
//
//   - write time, by events.ValidateWebhookURL, against a literal IP in
//     an operator-submitted URL;
//   - send time, by the dialler below, against the address actually
//     resolved and about to be connected to.
//
// It lives in this package rather than in `events` because of the import
// direction: `events` imports `channel`, so a predicate here is callable
// from both and a predicate there would need an import cycle to reach
// the send path.
//
// Two implementations of "is this address internal" is how one of them
// ends up more permissive than the other — which would be the worse
// outcome, because the permissive one is the one an attacker picks.
func RefuseInternalIP(ip net.IP) error {
	switch {
	case ip.IsLoopback():
		return fmt.Errorf("%w: the loopback address %s — that is this service itself, not a receiver", ErrInternalDestination, ip)
	case ip.IsLinkLocalUnicast(), ip.IsLinkLocalMulticast():
		// 169.254.0.0/16 and fe80::/10. This is the cloud metadata
		// endpoint's range, and a notifier that can be pointed at it
		// is a credential-exfiltration primitive.
		return fmt.Errorf("%w: the link-local address %s — that range carries the cloud metadata endpoint", ErrInternalDestination, ip)
	case ip.IsUnspecified():
		return fmt.Errorf("%w: the unspecified address %s", ErrInternalDestination, ip)
	case ip.IsPrivate():
		// Refused, and this one is a real trade-off: a receiver inside
		// the same VPC is a legitimate configuration. It is expressible
		// in server.yaml, which is operator-authored and deploy-gated;
		// what is refused is submitting one over HTTP to the SPA, where
		// the request body is the only thing vouching for it.
		return fmt.Errorf("%w: the private address %s — declare an in-VPC receiver in server.yaml's `channels:` instead, where it is reviewed and deploy-gated", ErrInternalDestination, ip)
	}
	return nil
}

// refuseInternalDial is the net.Dialer.Control hook that closes DNS
// rebinding.
//
// The write-time check in events.ValidateWebhookURL can only see what
// the operator typed. Given a HOSTNAME it has nothing to inspect — a
// name is not an address — so it allows it, by design and with the gap
// written down. That leaves rebinding: `hook.attacker.example` resolves
// to a public address while the URL is being saved and to
// 169.254.169.254 by the time the notifier sends, and the operator
// cookie that created the channel is the whole cost of the attack.
//
// Control is the right seam for the fix, and the only one without a
// race. It runs AFTER name resolution and BEFORE the connection is
// established, on the address the kernel is about to connect to — so
// there is no window between "we checked" and "we dialled". The obvious
// alternative, resolving the host in Send and comparing, is exactly that
// window: a second lookup can return a different answer than the one the
// transport goes on to use, and re-resolving to check is checking a
// different connection than the one you make.
//
// `address` here is always host:port with a literal IP, because
// resolution has already happened.
func refuseInternalDial(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		// Fail closed. This is a security gate on a path where every
		// real address splits cleanly, so an address shape we do not
		// recognise is a reason to stop, not a reason to assume well.
		return fmt.Errorf("%w: cannot parse dial address %q: %w", ErrInternalDestination, address, err)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		// Same reasoning: post-resolution this is an IP literal, so a
		// host that will not parse is unexplained rather than benign.
		return fmt.Errorf("%w: dial address %q has no parseable IP", ErrInternalDestination, address)
	}
	return RefuseInternalIP(ip)
}

// NewHTTPClient returns the client every channel implementation should
// use for outbound delivery.
//
// Its dialler REFUSES internal addresses — see refuseInternalDial. That
// is the default on purpose: the destinations this component POSTs to
// are operator-supplied, and the one that is not says so at its call
// site by asking for NewUnguardedHTTPClient instead.
func NewHTTPClient() *http.Client {
	return &http.Client{Timeout: SendTimeout, Transport: guardedTransport()}
}

// NewUnguardedHTTPClient returns a client with NO destination guard, for
// a destination that is NOT operator-supplied.
//
// Exactly one production caller: the Telegram channel, whose base URL is
// a compiled-in constant rather than anything a request body can set, so
// there is no SSRF surface to guard and the guard would only be in the
// way of its tests.
//
// Named for what it REMOVES rather than for who uses it. A
// "NewTestHTTPClient" reads as harmless and would end up in production
// for a destination somebody believed was safe; this name cannot be
// typed by accident.
func NewUnguardedHTTPClient() *http.Client {
	return &http.Client{Timeout: SendTimeout}
}

// guardedTransport clones the stdlib default rather than building a bare
// *http.Transport, so the guard does not silently cost us connection
// pooling, HTTP/2, proxy support or the idle-connection limits — a
// hand-rolled transport is how a security fix turns into a latency
// regression nobody connects to it.
func guardedTransport() *http.Transport {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		// Unreachable with the stdlib as it stands; if it ever is not,
		// a guarded transport with default-ish settings still beats an
		// unguarded one.
		base = &http.Transport{}
	}
	t := base.Clone()
	d := &net.Dialer{
		Timeout:   SendTimeout,
		KeepAlive: 30 * time.Second,
		Control:   refuseInternalDial,
	}
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return d.DialContext(ctx, network, addr)
	}
	return t
}
