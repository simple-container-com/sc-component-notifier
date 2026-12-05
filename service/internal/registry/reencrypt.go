// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package registry

import (
	"context"

	"github.com/simple-container-com/sc-component-notifier/service/internal/crypto"
	"github.com/simple-container-com/sc-component-notifier/service/internal/events"
)

// ReencryptCredentials checks every stored channel, including disabled ones.
func (r *Registry) ReencryptCredentials(ctx context.Context) {
	if r.sealer == nil || !r.sealer.RotationEnabled() {
		return
	}
	var resealed, legacyRemaining, legacyUnreadable, pending, unreadable int
	err := r.store.VisitChannels(ctx, func(id string, rec *events.ChannelRecord, err error) {
		if err != nil {
			unreadable++
			r.log.Warnf("credential re-encryption skipped channel record %q: could not read record", id)
			return
		}
		if !r.sealer.NeedsRotation(rec.Credential) {
			return
		}
		legacy := crypto.IsLegacy(rec.Credential)
		plaintext, err := r.sealer.Open(CredentialScope, rec.Credential)
		if err != nil {
			r.log.Warnf("credential re-encryption skipped channel %q: could not decrypt credential", rec.Name)
			if legacy {
				legacyUnreadable++
			}
		} else if r.reseal(ctx, rec, plaintext) {
			resealed++
			return
		}
		pending++
		if legacy {
			legacyRemaining++
		}
	})
	if err != nil {
		r.log.Errorf("credential re-encryption scan incomplete: resealed=%d", resealed)
		return
	}
	const summary = "credential re-encryption: resealed=%d legacy_remaining=%d legacy_unreadable=%d pending=%d unreadable_records=%d"
	switch {
	case legacyUnreadable > 0 || unreadable > 0:
		r.log.Errorf(summary, resealed, legacyRemaining, legacyUnreadable, pending, unreadable)
	case pending > 0:
		r.log.Warnf(summary, resealed, legacyRemaining, legacyUnreadable, pending, unreadable)
	default:
		r.log.Infof(summary, resealed, legacyRemaining, legacyUnreadable, pending, unreadable)
	}
}

func (r *Registry) reseal(ctx context.Context, rec *events.ChannelRecord, plaintext string) bool {
	sealed, err := r.sealer.Seal(CredentialScope, plaintext)
	if err != nil {
		r.log.Warnf("credential re-encryption skipped channel %q: could not seal credential", rec.Name)
		return false
	}
	updated, err := r.store.ReplaceChannelCredential(ctx, rec.Name, rec.Credential, sealed)
	if err != nil {
		r.log.Warnf("credential re-encryption skipped channel %q: could not update record", rec.Name)
	}
	return updated
}
