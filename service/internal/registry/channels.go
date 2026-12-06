// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package registry

import (
	"context"
	"fmt"

	"github.com/simple-container-com/sc-component-notifier/service/internal/channel"
)

// Resolve builds ONE live channel by name, for the SPA's probe and
// test-send endpoints.
//
// Deliberately ignores Enabled. "Create it, send a test, then enable
// it" is the order an operator actually works in, and refusing to test
// a disabled channel would force them to enable one they have not
// verified — which is how a storming channel gets turned on. The
// handler reports the enabled flag separately so the UI can say "this
// works, but it is muted".
//
// A missing channel returns an error wrapping storage.ErrNotFound, so
// the handler can answer 404 rather than 500.
func (r *Registry) Resolve(ctx context.Context, name string) (channel.Channel, error) {
	rec, err := r.store.GetChannel(ctx, name)
	if err != nil {
		return nil, err
	}
	ch, err := r.build(ctx, rec)
	if err != nil {
		return nil, fmt.Errorf("channel %q (%s) is configured but unusable: %w", rec.Name, rec.Type, err)
	}
	return ch, nil
}

// SealCredential seals a SPA-supplied credential for storage.
//
// Lives here rather than in the HTTP layer because this package owns
// CredentialScope: a handler that sealed under its own scope string
// would produce ciphertext this package's credential() cannot open, and
// the failure would surface as a channel that saves cleanly and never
// delivers.
//
// An empty plaintext seals to nil — "no credential held" — rather than
// to ciphertext over an empty string, so HasCredential() stays truthful.
func (r *Registry) SealCredential(plaintext string) ([]byte, error) {
	if plaintext == "" {
		return nil, nil
	}
	if r.sealer == nil {
		// Refused rather than stored in the clear. A build with no
		// encryption key must not be the reason a bot token lands
		// unsealed in object storage.
		return nil, fmt.Errorf("this process has no encryption key, so a channel credential cannot be sealed; " +
			"set the component's signingKey/encryptionKey and redeploy")
	}
	return r.sealer.Seal(CredentialScope, plaintext)
}

// Status1 returns the status of a single channel, or false when no such
// channel exists.
//
// Shares Statuses' rendering so the list view and the single-channel
// response a create/update returns cannot drift — in particular the
// effective-minSeverity substitution, which is the one field an
// operator reads to decide whether `info` is being delivered.
func (r *Registry) Status1(ctx context.Context, name string) (Status, bool, error) {
	all, err := r.Statuses(ctx)
	if err != nil {
		return Status{}, false, err
	}
	for _, st := range all {
		if st.Name == name {
			return st, true, nil
		}
	}
	return Status{}, false, nil
}

// ManagedNames returns the names declared in server.yaml, for callers
// that must refuse to write one.
//
// Read from the DECLARATION rather than from the stored records'
// Managed flag: a stored record is only marked managed once Seed has
// run, and a replica that could not seed (no go-embedb write lease)
// would otherwise treat a declared channel as SPA-owned and let the SPA
// overwrite it.
func (r *Registry) ManagedNames() map[string]struct{} {
	out := make(map[string]struct{}, len(r.managed))
	for name := range r.managed {
		out[name] = struct{}{}
	}
	return out
}
