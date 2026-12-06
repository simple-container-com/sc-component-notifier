// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package notifier

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	scPlugin "github.com/simple-container-com/api/pkg/plugin"
	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
)

// flakyCore answers the first failN calls with code, then serves value.
// A transient SCCore is the case CI never had: before the retry landed, every
// one of these answered "not found" and the deploy silently signed with the
// master key — or, once signingKey went provision-only, told the operator to
// declare a setting that no longer reaches a consumer.
type flakyCore struct {
	scpluginv1.UnimplementedSCCoreServer
	failN int32
	code  codes.Code
	value string
	calls int32
}

func (f *flakyCore) ResolveSecret(_ context.Context, _ *scpluginv1.ResolveSecretRequest) (*scpluginv1.ResolveSecretResponse, error) {
	n := atomic.AddInt32(&f.calls, 1)
	if n <= f.failN {
		return nil, status.Error(f.code, "transient")
	}
	return &scpluginv1.ResolveSecretResponse{Value: f.value}, nil
}

// noBackoff keeps the retry loop instant. Same idiom as compute_test.go
// zeroing backoffSeconds.
func noBackoff(t *testing.T) {
	t.Helper()
	base, max := resolveBaseBackoff, resolveMaxBackoff
	resolveBaseBackoff, resolveMaxBackoff = 0, 0
	t.Cleanup(func() { resolveBaseBackoff, resolveMaxBackoff = base, max })
}

func TestResolveSecret_RetriesTransientThenSucceeds(t *testing.T) {
	noBackoff(t)
	for name, code := range map[string]codes.Code{
		"unavailable":        codes.Unavailable,
		"deadline exceeded":  codes.DeadlineExceeded,
		"internal":           codes.Internal,
		"resource exhausted": codes.ResourceExhausted,
		"aborted":            codes.Aborted,
	} {
		t.Run(name, func(t *testing.T) {
			core := &flakyCore{failN: maxResolveAttempts - 1, code: code, value: deregKey}
			resolve := NewSecretResolver(&scpluginv1.RequestHeader{SccoreAddress: startCore(t, core)})
			key, perProject, err := TenantSigningKey(t.Context(), resolve, "my-comp", "app", masterKey)
			if err != nil {
				t.Fatalf("a core that answers on the last attempt must still resolve: %v", err)
			}
			if key != deregKey || !perProject {
				t.Errorf("key=%q perProject=%v, want the project key", key, perProject)
			}
			if got := atomic.LoadInt32(&core.calls); got != maxResolveAttempts {
				t.Errorf("calls = %d, want %d — the retry did not run to the last attempt", got, maxResolveAttempts)
			}
		})
	}
}

// The whole point of the signature: an unreadable key is an ERROR, never a
// quiet fallback to signingKey. Falling back here mints tokens the service
// rejects once acceptLegacyTenantKey is off.
func TestResolveSecret_ExhaustedRetriesAreAnError(t *testing.T) {
	noBackoff(t)
	core := &flakyCore{failN: 1 << 30, code: codes.Unavailable}
	resolve := NewSecretResolver(&scpluginv1.RequestHeader{SccoreAddress: startCore(t, core)})
	key, perProject, err := TenantSigningKey(t.Context(), resolve, "my-comp", "app", masterKey)
	if err == nil {
		t.Fatalf("an unreadable project key must not fall back: key=%q perProject=%v", key, perProject)
	}
	if key != "" || perProject {
		t.Errorf("key=%q perProject=%v, want empty on a failed read", key, perProject)
	}
	if !strings.Contains(err.Error(), "could not read the project key") {
		t.Errorf("error does not name the real cause: %v", err)
	}
	if got := atomic.LoadInt32(&core.calls); got != maxResolveAttempts {
		t.Errorf("calls = %d, want exactly %d attempts", got, maxResolveAttempts)
	}
}

// PermissionDenied is an authoring bug (the plugin asked for a name it does
// not serve). It must surface, and it must NOT burn the retry budget.
func TestResolveSecret_PermissionDeniedIsNotRetried(t *testing.T) {
	noBackoff(t)
	core := &flakyCore{failN: 1 << 30, code: codes.PermissionDenied}
	resolve := NewSecretResolver(&scpluginv1.RequestHeader{SccoreAddress: startCore(t, core)})
	_, perProject, err := TenantSigningKey(t.Context(), resolve, "my-comp", "app", masterKey)
	if err == nil {
		t.Fatal("PermissionDenied must not become a silent fallback to signingKey")
	}
	if perProject {
		t.Error("perProject must be false on a failed read")
	}
	if got := atomic.LoadInt32(&core.calls); got != 1 {
		t.Errorf("calls = %d, want 1 — a permission error is not retryable", got)
	}
}

// NotFound is the legitimate "the operator has not sealed it" answer: one
// call, no error, fall back to signingKey.
func TestResolveSecret_NotFoundIsNotRetried(t *testing.T) {
	noBackoff(t)
	core := &fakeCore{secrets: map[string]string{}}
	resolve := NewSecretResolver(&scpluginv1.RequestHeader{SccoreAddress: startCore(t, core)})
	key, perProject, err := TenantSigningKey(t.Context(), resolve, "my-comp", "app", masterKey)
	if err != nil {
		t.Fatalf("an absent secret is not a failure: %v", err)
	}
	if key != masterKey || perProject {
		t.Errorf("key=%q perProject=%v, want the signingKey fallback", key, perProject)
	}
	if len(core.refs) != 1 {
		t.Errorf("refs = %v, want a single call — NotFound is not retryable", core.refs)
	}
}

// A core that never accepts: retried to exhaustion, then surfaced. Before the
// fix this was indistinguishable from "the key is not sealed".
func TestResolveSecret_UndialableCoreIsAnError(t *testing.T) {
	noBackoff(t)
	// Bind then release, so the address is well-formed but nothing listens.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	if err := lis.Close(); err != nil {
		t.Fatal(err)
	}
	resolve := NewSecretResolver(&scpluginv1.RequestHeader{SccoreAddress: addr})
	_, perProject, err := TenantSigningKey(t.Context(), resolve, "my-comp", "app", masterKey)
	if err == nil {
		t.Fatal("a core we could not reach must not read as a key that is not there")
	}
	if perProject {
		t.Error("perProject must be false on a failed read")
	}
}

// Process must hard-fail on an unreadable key, and must NOT reuse
// readSigningKey's "operator must declare config.signingKey" text: that
// setting is provision-only now, so the advice is a dead end.
func TestProcess_UnreadableProjectKeyHardFails(t *testing.T) {
	resolve := func(context.Context, string) (string, bool, error) {
		return "", false, status.Error(codes.Unavailable, "SC core callback not accepting")
	}
	in := consumerInput("app--staging", "notify.example.com")
	err := runProcessWith(t, in, newCollector("app--staging"), ProcessorConfig{Project: "app", ResolveSecret: resolve})
	if err == nil {
		t.Fatal("an unreadable project key must fail ComputeProcess, not sign with signingKey")
	}
	if !strings.Contains(err.Error(), "could not read its project key") {
		t.Errorf("error does not name the real cause: %v", err)
	}
	if strings.Contains(err.Error(), "operator must declare") {
		t.Errorf("error still blames a missing signingKey setting: %v", err)
	}
}

// Destroy is the other side: DeregisterUsed only ever WARNs, so an
// unreadable key must not block a destroy — but it must still be SAID.
// Swallowing it sends a DELETE signed with the master key and shows the
// operator whatever the service answers, which is the wrong diagnosis.
func TestResolveSecret_DeregisterSurfacesAnUnreadableKey(t *testing.T) {
	noBackoff(t)
	srv, calls := deregServer(t, http.StatusOK, 0)
	core := &flakyCore{failN: 1 << 30, code: codes.Unavailable}
	req := destroyReq(false, usedResource("my-comp", srv.URL, map[string]any{"signingKey": masterKey}))
	req.Header.SccoreAddress = startCore(t, core)

	pub := scPlugin.NewPublisher(0)
	if err := PreDestroy(t.Context(), pub, req); err != nil {
		t.Fatalf("an unreadable key must not fail the destroy: %v", err)
	}
	w := drain(pub, scpluginv1.LogSeverity_LOG_SEVERITY_WARN)
	if len(w) != 1 || !strings.Contains(w[0], "could not read the project key") {
		t.Errorf("warnings = %v, want one naming the unreadable project key", w)
	}
	if got := calls(); len(got) != 0 {
		t.Errorf("calls = %+v, want none — a DELETE must not be signed after a failed read", got)
	}
}
