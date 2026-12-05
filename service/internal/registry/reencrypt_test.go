// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package registry

import (
	"bytes"
	"context"
	"testing"

	"github.com/simple-container-com/sc-component-notifier/service/internal/crypto"
	"github.com/simple-container-com/sc-component-notifier/service/internal/events"
)

const (
	currentKey = "current-encryption-key-with-at-least-32-bytes"
	oldKey     = "previous-encryption-key-with-at-least-32-bytes"
	newSigner  = "rotated-signing-key-with-at-least-32-bytes"
)

func rotatingSealer(t *testing.T, signing, encryption string, previous ...[]byte) *crypto.Sealer {
	t.Helper()
	s, err := crypto.NewRotatingSealer([]byte(signing), []byte(encryption), previous)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func storeTestCredential(t *testing.T, f *fixture, s *crypto.Sealer, name string, enabled bool) []byte {
	t.Helper()
	sealed, err := s.Seal(CredentialScope, botToken)
	if err != nil {
		t.Fatal(err)
	}
	rec := &events.ChannelRecord{
		Name: name, Type: TypeTelegram, ChatID: "42", Credential: sealed, Enabled: enabled,
	}
	if err := f.store.PutChannel(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	return sealed
}

func storedCredential(t *testing.T, f *fixture, name string) []byte {
	t.Helper()
	rec, err := f.store.GetChannel(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return rec.Credential
}

func TestReencryptLegacyCredential(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, rotatingSealer(t, testKEK, currentKey))
	legacy := storeTestCredential(t, f, testSealer(t), "legacy", false)
	f.reg.ReencryptCredentials(ctx)

	sealed := storedCredential(t, f, "legacy")
	if bytes.Equal(legacy, sealed) || crypto.IsLegacy(sealed) {
		t.Fatal("legacy credential was not migrated to a keyed envelope")
	}
	got, err := rotatingSealer(t, newSigner, currentKey).Open(CredentialScope, sealed)
	if err != nil || got != botToken {
		t.Fatalf("migrated credential cannot be opened after signing key rotation: %v", err)
	}
	if !f.log.contains(f.log.infos, "resealed=1 legacy_remaining=0") {
		t.Fatal("migration did not report one reseal and zero legacy credentials remaining")
	}
}

func TestReencryptPreviousCredential(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, rotatingSealer(t, newSigner, currentKey, []byte(oldKey)))
	previous := storeTestCredential(t, f, rotatingSealer(t, testKEK, oldKey), "previous", true)
	f.reg.ReencryptCredentials(ctx)

	sealed := storedCredential(t, f, "previous")
	got, err := rotatingSealer(t, newSigner, currentKey).Open(CredentialScope, sealed)
	if err != nil || got != botToken || bytes.Equal(previous, sealed) {
		t.Fatalf("previous credential was not migrated to the current key: %v", err)
	}
}

func TestReencryptCredentialsIsIdempotent(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, rotatingSealer(t, testKEK, currentKey))
	storeTestCredential(t, f, testSealer(t), "legacy", true)
	f.reg.ReencryptCredentials(ctx)
	first := storedCredential(t, f, "legacy")

	f.log.infos = nil
	f.reg.ReencryptCredentials(ctx)
	if !bytes.Equal(first, storedCredential(t, f, "legacy")) ||
		!f.log.contains(f.log.infos, "resealed=0 legacy_remaining=0") {
		t.Fatal("the second scan must leave the ciphertext byte-identical and report zero reseals")
	}
}

func TestReencryptContinuesAfterUnreadableCredential(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, rotatingSealer(t, newSigner, currentKey, []byte(oldKey)))
	bad := storeTestCredential(t, f, testSealer(t), "bad", true)
	storeTestCredential(t, f, rotatingSealer(t, testKEK, oldKey), "good", true)

	f.reg.ReencryptCredentials(ctx)
	if !bytes.Equal(bad, storedCredential(t, f, "bad")) || !f.log.contains(f.log.warns, `channel "bad"`) {
		t.Fatal("could not decrypt the bad record, but the scan did not both retain it and warn by name")
	}
	if !f.log.contains(f.log.errors, "resealed=1 legacy_remaining=1 legacy_unreadable=1") {
		t.Fatal("scan did not report the remaining unreadable legacy credential at ERROR")
	}
	for _, line := range append(f.log.warns, f.log.errors...) {
		if bytes.Contains([]byte(line), []byte(botToken)) {
			t.Fatal("migration log contains a credential")
		}
	}
	got, err := rotatingSealer(t, newSigner, currentKey).Open(CredentialScope, storedCredential(t, f, "good"))
	if err != nil || got != botToken {
		t.Fatalf("the readable credential was not migrated: %v", err)
	}
}

func TestChannelReadResealsCredential(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, rotatingSealer(t, testKEK, currentKey))
	storeTestCredential(t, f, testSealer(t), "legacy", true)

	channels, err := f.reg.Channels(ctx)
	if err != nil || channels["legacy"] == nil {
		t.Fatalf("could not build channel with a legacy credential: %v", err)
	}
	if crypto.IsLegacy(storedCredential(t, f, "legacy")) {
		t.Fatal("channel read did not reseal its legacy credential")
	}
}

func TestReplaceChannelCredentialKeepsConcurrentChange(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, rotatingSealer(t, testKEK, currentKey))
	legacy := storeTestCredential(t, f, testSealer(t), "changed", true)
	current := storeTestCredential(t, f, f.reg.sealer, "changed", true)

	updated, err := f.store.ReplaceChannelCredential(ctx, "changed", legacy, []byte("stale update"))
	if err != nil || updated || !bytes.Equal(current, storedCredential(t, f, "changed")) {
		t.Fatalf("a stale update replaced the concurrent change: %v", err)
	}
}
