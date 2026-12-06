// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package notifier

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"time"

	"github.com/pkg/errors"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
)

const resolveSecretTimeout = 10 * time.Second

// legacyUnwiredSecret is how SC cores released before ResolveSecret was
// implemented answered the call (codes.Unknown with this message).
const legacyUnwiredSecret = "ResolveSecret is not wired on this SC core"

// maxResolveAttempts sizes the ResolveSecret retry for an edge blip, not for
// an outage. The SCCore callback is a loopback TCP server inside the same
// deploy, so the realistic failures are the core still binding its listener,
// a connection reset while Pulumi is churning, or a per-attempt deadline that
// expired under load. Four attempts spanning ~15s of jittered backoff covers
// those; anything longer is a broken core, which the operator must see.
//
// Mirrors api's pkg/plugin/fetch_retry.go (api #650), whose rule this file
// now also keeps: a thing we failed to READ is never treated as a thing that
// is not THERE.
const maxResolveAttempts = 4

// Vars, not consts, so tests can zero the delay instead of sleeping.
var (
	resolveBaseBackoff = time.Second
	resolveMaxBackoff  = 8 * time.Second
)

// ResolveSecretFunc reads a secret of the current deploy.
//
// The three returns are deliberately distinct, and callers MUST keep them so:
//
//	value, true,  nil — the deploy can open the name
//	"",    false, nil — the name is not available to this deploy (absent, or
//	                    the core is too old to serve ResolveSecret)
//	"",    false, err — we could not find out
//
// Collapsing the third case into the second is the defect this signature
// exists to prevent: it turns "SC core blipped" into "the operator never
// sealed the key", which is both the wrong diagnosis and, once signingKey is
// provision-only, a silent downgrade to a key the core no longer sends.
type ResolveSecretFunc func(ctx context.Context, ref string) (value string, found bool, err error)

// NewSecretResolver asks SC core over its SCCore callback, retrying a
// transient failure. Nil when the core exposes no callback address (older
// core): callers then use signingKey.
func NewSecretResolver(header *scpluginv1.RequestHeader) ResolveSecretFunc {
	addr := header.GetSccoreAddress()
	if addr == "" {
		return nil
	}
	token := header.GetRunToken()
	return func(ctx context.Context, ref string) (string, bool, error) {
		// grpc.NewClient does not dial, so this only fails on a malformed
		// target — retrying cannot fix that.
		conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return "", false, errors.Wrapf(err, "connect to SC core at %q", addr)
		}
		defer func() { _ = conn.Close() }()
		return resolveWithRetry(ctx, scpluginv1.NewSCCoreClient(conn), token, ref)
	}
}

// resolveWithRetry runs resolveOnce until it answers, the error turns out not
// to be retryable, or the attempts run out.
func resolveWithRetry(ctx context.Context, client scpluginv1.SCCoreClient, token, ref string) (string, bool, error) {
	var firstErr error
	for attempt := 1; attempt <= maxResolveAttempts; attempt++ {
		value, found, err := resolveOnce(ctx, client, token, ref)
		switch {
		case err == nil:
			if attempt > 1 {
				fmt.Fprintf(os.Stderr, "resolve secret %q succeeded on attempt %d/%d\n", ref, attempt, maxResolveAttempts)
			}
			return value, found, nil
		case !retryableResolveCode(status.Code(err)):
			return "", false, err
		}
		// Keep the FIRST retryable error: a later attempt can fail for an
		// incidental reason (the core shutting down behind us), and losing the
		// original Unavailable strands whoever reads the deploy log.
		if firstErr == nil {
			firstErr = err
		}
		if attempt == maxResolveAttempts {
			break
		}
		delay := resolveBackoff(attempt)
		// stderr, so the retry trail lands in the plugin's CI output.
		fmt.Fprintf(os.Stderr, "Warning: resolve secret %q failed (attempt %d/%d), retrying in %s: %v\n",
			ref, attempt, maxResolveAttempts, delay, err)
		select {
		case <-ctx.Done():
			return "", false, errors.Wrapf(firstErr, "resolve secret %q: gave up after %d attempt(s) (%v)", ref, attempt, ctx.Err())
		case <-time.After(delay):
		}
	}
	return "", false, errors.Wrapf(firstErr, "resolve secret %q: all %d attempts failed", ref, maxResolveAttempts)
}

// resolveOnce classifies one ResolveSecret call. Same mapping as api's
// scPlugin.ResolveSecret, which this plugin cannot call yet: the api version
// it pins predates pkg/plugin/resolve_secret.go.
func resolveOnce(ctx context.Context, client scpluginv1.SCCoreClient, token, ref string) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, resolveSecretTimeout)
	defer cancel()
	resp, err := client.ResolveSecret(ctx, &scpluginv1.ResolveSecretRequest{RunToken: token, SecretRef: ref})
	switch status.Code(err) {
	case codes.OK:
		if resp.GetValue() == "" {
			// The core answered, and the answer is "nothing". Absent, not unread.
			return "", false, nil
		}
		return resp.GetValue(), true, nil
	case codes.NotFound, codes.Unimplemented:
		// The deploy cannot open the name, or the core is too old to serve
		// the call at all. Both are "not there", neither is a failure.
		return "", false, nil
	case codes.Unknown:
		if strings.Contains(status.Convert(err).Message(), legacyUnwiredSecret) {
			return "", false, nil
		}
	}
	// PermissionDenied lands here on purpose: a plugin asking for a name it
	// does not serve is an authoring bug the operator has to see, never a
	// quiet fallback to the master key.
	return "", false, errors.Wrapf(err, "resolve secret %q", ref)
}

// retryableResolveCode says whether another attempt can plausibly answer.
// Canceled is deliberately absent: a cancelled context means the deploy is
// going away, and retrying into it only delays the failure.
func retryableResolveCode(c codes.Code) bool {
	switch c {
	case codes.Unavailable:
		// The core's callback listener is not accepting yet, or the
		// connection went away ("transport is closing").
		return true
	case codes.DeadlineExceeded:
		// Our own per-attempt timeout expired.
		return true
	case codes.ResourceExhausted, codes.Aborted:
		return true
	case codes.Internal:
		// gRPC reports a reset or truncated transport frame as Internal. The
		// core's handler itself only ever answers OK/NotFound/PermissionDenied,
		// so Internal here is always transport, never logic.
		return true
	}
	return false
}

// resolveBackoff is exponential with full jitter, capped. Mirrors
// fetchBackoff in api's pkg/plugin/fetch_retry.go.
func resolveBackoff(attempt int) time.Duration {
	backoff := resolveBaseBackoff << (attempt - 1)
	if backoff > resolveMaxBackoff {
		backoff = resolveMaxBackoff
	}
	if backoff <= 0 {
		// Tests zero the base out to keep the retry loop instant;
		// rand.Int63n PANICS on a non-positive bound.
		return 0
	}
	return time.Duration(rand.Int63n(int64(backoff)) + 1) //nolint:gosec // jitter, not a secret
}

// ProjectKeyRef names the per-project tenant key of one component resource.
func ProjectKeyRef(resName, project string) string {
	return resName + "-project-key--" + project
}

// TenantSigningKey is the project key sealed for this consumer's project when
// the deploy can open it, else the component's signingKey (accepted by the
// service only while acceptLegacyTenantKey is on).
//
// A non-nil error means the project key could NOT BE READ. The key is empty
// and perProject false in that case, and callers must fail rather than fall
// back: signing with signingKey after a failed read mints tokens the service
// will reject once acceptLegacyTenantKey is off, and before this signature
// existed it surfaced an unreadable key as a missing one.
func TenantSigningKey(ctx context.Context, resolve ResolveSecretFunc, resName, project, signingKey string) (key string, perProject bool, err error) {
	if resolve == nil || project == "" {
		return signingKey, false, nil
	}
	ref := ProjectKeyRef(resName, project)
	v, found, err := resolve(ctx, ref)
	if err != nil {
		return "", false, errors.Wrapf(err, "could not read the project key %q from SC core", ref)
	}
	if found {
		return v, true, nil
	}
	return signingKey, false, nil
}
