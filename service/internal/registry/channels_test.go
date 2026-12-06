// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/simple-container-com/sc-component-notifier/service/internal/events"
	"github.com/simple-container-com/sc-component-notifier/service/internal/storage"
)

// spaChannel is what the SPA's create handler stores: a record with a
// SEALED credential, as distinct from a managed channel whose
// credential lives in memory only.
func (f *fixture) spaChannel(name, chatID, credential string) *events.ChannelRecord {
	f.t.Helper()
	sealed, err := f.reg.SealCredential(credential)
	if err != nil {
		f.t.Fatalf("SealCredential: %v", err)
	}
	rec := &events.ChannelRecord{
		Name:       name,
		Type:       TypeTelegram,
		Enabled:    true,
		ChatID:     chatID,
		Credential: sealed,
	}
	if err := f.store.PutChannel(context.Background(), rec); err != nil {
		f.t.Fatalf("PutChannel: %v", err)
	}
	return rec
}

// TestSealCredentialSealsUnderTheScopeCredentialOpens.
//
// This is the whole reason SealCredential lives in this package rather
// than in the handler. The sealer is scoped, and a handler sealing
// under its own scope string would produce ciphertext that
// credential() cannot open — a channel that saves cleanly, lists as
// holding a credential, and never delivers anything.
func TestSealCredentialSealsUnderTheScopeCredentialOpens(t *testing.T) {
	f := newFixture(t, testSealer(t))
	ctx := context.Background()
	f.spaChannel("spa-telegram", "-100999", botToken)

	ch, err := f.reg.Resolve(ctx, "spa-telegram")
	if err != nil {
		t.Fatalf("Resolve: %v — the credential was sealed under a scope the registry cannot open", err)
	}
	if ch == nil {
		t.Fatal("Resolve returned no channel and no error")
	}
}

// TestSealCredentialStoresCiphertext: the plaintext must not reach the
// object store, the same guard managed channels have.
func TestSealCredentialStoresCiphertext(t *testing.T) {
	f := newFixture(t, testSealer(t))
	f.spaChannel("spa-telegram", "-100999", botToken)

	if bytes.Contains(f.everyStoredByte(), []byte(botToken)) {
		t.Error("the bot token appears in the object store in the clear")
	}
}

// TestSealCredentialOfNothingIsNothing: an empty plaintext seals to
// nil, not to ciphertext over an empty string, so HasCredential() stays
// truthful. Otherwise a channel with no token would list as holding one
// and the operator would hunt a delivery failure with the UI telling
// them the credential is fine.
func TestSealCredentialOfNothingIsNothing(t *testing.T) {
	f := newFixture(t, testSealer(t))
	sealed, err := f.reg.SealCredential("")
	if err != nil {
		t.Fatalf("SealCredential(\"\"): %v", err)
	}
	if sealed != nil {
		t.Errorf("SealCredential(\"\") returned %d bytes, want nil — HasCredential() would then lie", len(sealed))
	}
	rec := &events.ChannelRecord{Credential: sealed}
	if rec.HasCredential() {
		t.Error("a record sealed from an empty credential reports HasCredential() == true")
	}
}

// TestSealCredentialWithoutAKeyStillAcceptsNoCredential pins the ORDER
// of the two checks in SealCredential: the empty-plaintext
// short-circuit comes BEFORE the missing-sealer refusal.
//
// Written as its own test because the empty check is layered — crypto's
// Sealer.Seal short-circuits "" too, so a mutation removing the
// registry's copy proves nothing on its own (see the harness docstring
// on layered guards). The ORDER is the part only this test can see, and
// it is load-bearing: a build with no encryption key must still be able
// to create a webhook channel that has no HMAC secret, which is a
// legitimate configuration for an unauthenticated receiver. With the
// checks the other way round, that create fails with "this process has
// no encryption key" — an error naming a setting the operator does not
// need, for a credential they never supplied.
func TestSealCredentialWithoutAKeyStillAcceptsNoCredential(t *testing.T) {
	f := newFixture(t, nil)
	sealed, err := f.reg.SealCredential("")
	if err != nil {
		t.Fatalf("SealCredential(\"\") on a keyless build: %v — a webhook with no HMAC secret is a legitimate channel, and this refuses to create one", err)
	}
	if sealed != nil {
		t.Errorf("SealCredential(\"\") returned %d bytes, want nil", len(sealed))
	}
}

// TestSealCredentialWithoutAKeyExplainsItself: a process booted with no
// encryption key cannot seal, and the refusal has to say what to fix.
// Silently storing the plaintext would be the worse failure.
func TestSealCredentialWithoutAKeyExplainsItself(t *testing.T) {
	f := newFixture(t, nil)
	_, err := f.reg.SealCredential(botToken)
	if err == nil {
		t.Fatal("SealCredential succeeded with no sealer; the credential would have been stored unsealed")
	}
	if !strings.Contains(err.Error(), "encryptionKey") {
		t.Errorf("error %q does not name the setting the operator has to add", err)
	}
	if strings.Contains(err.Error(), botToken) {
		t.Error("the refusal echoes the credential it was asked to seal")
	}
}

// TestResolveIgnoresTheEnabledFlag.
//
// "Create it, send a test, then enable it" is the order an operator
// actually works in. Refusing to test a disabled channel would force
// them to enable one they have not verified, which is how a storming
// channel gets turned on.
func TestResolveIgnoresTheEnabledFlag(t *testing.T) {
	f := newFixture(t, testSealer(t))
	ctx := context.Background()
	rec := f.spaChannel("spa-telegram", "-100999", botToken)
	rec.Enabled = false
	if err := f.store.PutChannel(ctx, rec); err != nil {
		t.Fatalf("PutChannel: %v", err)
	}

	if _, err := f.reg.Resolve(ctx, "spa-telegram"); err != nil {
		t.Fatalf("Resolve refused a disabled channel: %v — an operator cannot then test before enabling", err)
	}
}

// TestResolveMissingChannelWrapsErrNotFound: the handler answers 404
// off this, and errors.Is is how it tells "no such channel" from "the
// store is broken".
func TestResolveMissingChannelWrapsErrNotFound(t *testing.T) {
	f := newFixture(t, testSealer(t))
	_, err := f.reg.Resolve(context.Background(), "nope")
	if err == nil {
		t.Fatal("Resolve succeeded for a channel that does not exist")
	}
	if !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("error %v does not wrap storage.ErrNotFound; the handler would answer 500 instead of 404", err)
	}
}

// TestResolveUnusableChannelNamesTheChannel: the error reaches the
// operator through the probe endpoint, so it has to identify which
// channel and of what type failed to build.
func TestResolveUnusableChannelNamesTheChannel(t *testing.T) {
	f := newFixture(t, testSealer(t))
	ctx := context.Background()
	// A telegram channel with no credential at all: shape-valid,
	// unbuildable.
	if err := f.store.PutChannel(ctx, &events.ChannelRecord{
		Name: "broken", Type: TypeTelegram, Enabled: true, ChatID: "-100999",
	}); err != nil {
		t.Fatalf("PutChannel: %v", err)
	}

	_, err := f.reg.Resolve(ctx, "broken")
	if err == nil {
		t.Fatal("Resolve built a telegram channel with no credential")
	}
	if !strings.Contains(err.Error(), `"broken"`) || !strings.Contains(err.Error(), TypeTelegram) {
		t.Errorf("error %q names neither the channel nor its type", err)
	}
}

// TestStatus1SharesStatusesRendering: a create/update returns one
// status and the list page returns many. Rendering them separately is
// how the effective-minSeverity substitution ends up applied in one
// view and not the other — the operator then sees a channel's floor
// change by navigating.
func TestStatus1SharesStatusesRendering(t *testing.T) {
	f := newFixture(t, testSealer(t))
	ctx := context.Background()
	f.spaChannel("spa-telegram", "-100999", botToken)

	all, err := f.reg.Statuses(ctx)
	if err != nil {
		t.Fatalf("Statuses: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("Statuses returned %d channels, want 1", len(all))
	}
	one, ok, err := f.reg.Status1(ctx, "spa-telegram")
	if err != nil {
		t.Fatalf("Status1: %v", err)
	}
	if !ok {
		t.Fatal("Status1 reported the channel as missing")
	}
	if !sameStatus(one, all[0]) {
		t.Errorf("Status1 and Statuses disagree:\n  one = %+v\n  all = %+v", one, all[0])
	}
	// The substitution itself, pinned here so a drift between the two
	// views cannot pass by both being wrong in the same way.
	if one.MinSeverity != events.DefaultChannelMinSeverity {
		t.Errorf("MinSeverity = %q for a channel that declared none, want the default %q",
			one.MinSeverity, events.DefaultChannelMinSeverity)
	}
}

// sameStatus compares two rendered statuses. Status holds []string
// fields, so == does not apply; the JSON form is the right comparison
// anyway, because it is what both views actually send to the SPA.
func sameStatus(a, b Status) bool {
	ja, err := json.Marshal(a)
	if err != nil {
		return false
	}
	jb, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return bytes.Equal(ja, jb)
}

func TestStatus1ReportsAMissingChannelAsMissing(t *testing.T) {
	f := newFixture(t, testSealer(t))
	_, ok, err := f.reg.Status1(context.Background(), "nope")
	if err != nil {
		t.Fatalf("Status1: %v — a missing channel is an answer, not an error", err)
	}
	if ok {
		t.Error("Status1 reported a channel that does not exist as present")
	}
}

// TestManagedNamesReadsTheDeclarationNotTheStoredFlag.
//
// The SPA's refusals hang off this. A replica that could not seed (no
// go-embedb write lease — the 2026-11-24 crash-loop scar) has the
// declared channel stored WITHOUT Managed set: reading the stored flag
// there would let the SPA overwrite a server.yaml-declared channel,
// and the next successful seed would silently revert the operator's
// edit.
func TestManagedNamesReadsTheDeclarationNotTheStoredFlag(t *testing.T) {
	f := newFixture(t, testSealer(t), telegramManaged("ops-telegram"))
	ctx := context.Background()

	// Deliberately NOT seeded: this is the replica that lost the race.
	names := f.reg.ManagedNames()
	if _, ok := names["ops-telegram"]; !ok {
		t.Error("a declared channel is absent from ManagedNames before Seed has run; the SPA would treat it as its own")
	}
	if _, ok := names["spa-telegram"]; ok {
		t.Error("ManagedNames contains a channel that was never declared")
	}

	// A SPA-created channel stays SPA-owned after a seed, too.
	f.spaChannel("spa-telegram", "-100999", botToken)
	if err := f.reg.Seed(ctx); err != nil {
		t.Fatalf("Seed: %v", err)
	}
	names = f.reg.ManagedNames()
	if _, ok := names["spa-telegram"]; ok {
		t.Error("Seed made a SPA-created channel managed; the operator could no longer edit it")
	}
	if len(names) != 1 {
		t.Errorf("ManagedNames = %v, want exactly the one declared channel", names)
	}
}

// TestManagedNamesIsACopy: the handler iterates it per request, and a
// returned map aliasing the registry's own would let a careless caller
// delete the declaration that makes a channel read-only.
func TestManagedNamesIsACopy(t *testing.T) {
	f := newFixture(t, testSealer(t), telegramManaged("ops-telegram"))
	names := f.reg.ManagedNames()
	delete(names, "ops-telegram")

	again := f.reg.ManagedNames()
	if _, ok := again["ops-telegram"]; !ok {
		t.Error("mutating the returned map changed the registry's declarations")
	}
}
