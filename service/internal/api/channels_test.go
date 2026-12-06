// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/simple-container-com/sc-component-notifier/service/internal/channel"
	"github.com/simple-container-com/sc-component-notifier/service/internal/events"
	"github.com/simple-container-com/sc-component-notifier/service/internal/registry"
	"github.com/simple-container-com/sc-component-notifier/service/internal/storage"
)

// channelStub is the narrow ChannelStore the handlers declare.
//
// Records writes and deletes rather than just applying them, because
// most of the guards below are "the handler refused AND did not write" —
// and a stub that only applied would make the second half unobservable.
type channelStub struct {
	channels map[string]*events.ChannelRecord
	routes   *events.RouteDocument
	defaults *events.DefaultsDocument

	getErr    error
	routesErr error
	putErr    error
	deleteErr error

	puts    []*events.ChannelRecord
	deletes []string
}

func newChannelStub() *channelStub {
	return &channelStub{
		channels: map[string]*events.ChannelRecord{
			"ops-telegram": {
				Name: "ops-telegram", Type: events.ChannelTypeTelegram, ChatID: "-100123",
				Enabled: true, Credential: []byte("sealed-ciphertext"),
				CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			},
		},
		routes:   &events.RouteDocument{},
		defaults: &events.DefaultsDocument{},
	}
}

func (s *channelStub) GetChannel(_ context.Context, name string) (*events.ChannelRecord, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	rec, ok := s.channels[name]
	if !ok {
		return nil, storage.ErrNotFound
	}
	// A copy: a handler that mutated the stored record in place would
	// pass a test that handed it the same pointer it later asserts on.
	cp := *rec
	return &cp, nil
}

func (s *channelStub) ListChannels(context.Context) ([]*events.ChannelRecord, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	out := make([]*events.ChannelRecord, 0, len(s.channels))
	for _, rec := range s.channels {
		cp := *rec
		out = append(out, &cp)
	}
	return out, nil
}

func (s *channelStub) PutChannel(_ context.Context, c *events.ChannelRecord) error {
	if s.putErr != nil {
		return s.putErr
	}
	s.puts = append(s.puts, c)
	cp := *c
	s.channels[c.Name] = &cp
	return nil
}

func (s *channelStub) DeleteChannel(_ context.Context, name string) error {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	s.deletes = append(s.deletes, name)
	delete(s.channels, name)
	return nil
}

func (s *channelStub) GetRoutes(context.Context) (*events.RouteDocument, error) {
	if s.routesErr != nil {
		return nil, s.routesErr
	}
	return s.routes, nil
}

func (s *channelStub) GetDefaults(context.Context) (*events.DefaultsDocument, error) {
	if s.routesErr != nil {
		return nil, s.routesErr
	}
	return s.defaults, nil
}

// lastPut is the record the handler most recently wrote.
func (s *channelStub) lastPut(t *testing.T) *events.ChannelRecord {
	t.Helper()
	if len(s.puts) == 0 {
		t.Fatal("the handler wrote nothing")
	}
	return s.puts[len(s.puts)-1]
}

// registryStub is the narrow ChannelRegistry the handlers declare.
//
// Statuses is derived from the store stub rather than fixed, so a test
// that asserts on a create/update RESPONSE is asserting on what was
// actually stored — which is the drift Status1 exists to prevent.
type registryStub struct {
	store   *channelStub
	managed map[string]struct{}

	statusErr  error
	status1Err error
	// status1Missing makes Status1 report not-found for a channel that
	// was just written, which is the degraded-render path.
	status1Missing bool

	resolveErr error
	resolved   *apiFakeChannel

	sealErr error
	// sealedPlaintexts records every value passed to SealCredential, so
	// a test can tell "sealed the submitted secret" from "sealed
	// something else" WITHOUT any test ever holding a real credential.
	sealedPlaintexts []string
}

func newRegistryStub(store *channelStub) *registryStub {
	return &registryStub{
		store:    store,
		managed:  map[string]struct{}{},
		resolved: &apiFakeChannel{name: "ops-telegram"},
	}
}

func (r *registryStub) Statuses(ctx context.Context) ([]registry.Status, error) {
	if r.statusErr != nil {
		return nil, r.statusErr
	}
	recs, err := r.store.ListChannels(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]registry.Status, 0, len(recs))
	for _, rec := range recs {
		out = append(out, registry.Status{
			Name: rec.Name, Type: rec.Type, Managed: rec.Managed, Enabled: rec.Enabled,
			MinSeverity: rec.MinSeverity, Sources: rec.Sources, Kinds: rec.Kinds,
			HasCredential: rec.HasCredential(), Usable: true,
		})
	}
	return out, nil
}

func (r *registryStub) Status1(ctx context.Context, name string) (registry.Status, bool, error) {
	if r.status1Err != nil {
		return registry.Status{}, false, r.status1Err
	}
	if r.status1Missing {
		return registry.Status{}, false, nil
	}
	all, err := r.Statuses(ctx)
	if err != nil {
		return registry.Status{}, false, err
	}
	for _, st := range all {
		if st.Name == name {
			return st, true, nil
		}
	}
	return registry.Status{}, false, nil
}

func (r *registryStub) Resolve(context.Context, string) (channel.Channel, error) {
	if r.resolveErr != nil {
		return nil, r.resolveErr
	}
	return r.resolved, nil
}

// SealCredential mirrors registry.SealCredential closely enough for the
// handler tests, with one property the real one also has and a naive
// fake would not: the ciphertext does NOT contain its own plaintext.
//
// That is load-bearing, not decoration. The assertion that matters here
// is "the bytes that reached the store are not the submitted secret",
// and against a fake that sealed to "sealed:"+plaintext a handler which
// skipped sealing entirely and one which sealed correctly would both
// store something containing the secret — the fake would hide exactly
// the bug it exists to catch. A digest is used rather than encryption
// because these tests need determinism, not confidentiality.
func (r *registryStub) SealCredential(plaintext string) ([]byte, error) {
	if r.sealErr != nil {
		return nil, r.sealErr
	}
	r.sealedPlaintexts = append(r.sealedPlaintexts, plaintext)
	if plaintext == "" {
		// Mirrors registry.SealCredential: empty seals to nil, so
		// HasCredential() stays truthful.
		return nil, nil
	}
	sum := sha256.Sum256([]byte("notifier-test-seal:" + plaintext))
	return []byte("sealed:" + hex.EncodeToString(sum[:])), nil
}

func (r *registryStub) ManagedNames() map[string]struct{} { return r.managed }

// apiFakeChannel is the channel a probe or a test-send resolves to.
//
// Modelled on events/drain_test.go's fakeChannel, kept separate because
// these handlers need Health and Send to fail INDEPENDENTLY: "the probe
// says healthy but the send is refused" is a real configuration (a bot
// whose token is valid and whose chat id is wrong).
type apiFakeChannel struct {
	name      string
	healthErr error
	sendErr   error
	sent      []channel.Message
}

func (f *apiFakeChannel) Name() string                       { return f.name }
func (f *apiFakeChannel) Type() string                       { return "fake" }
func (f *apiFakeChannel) Capabilities() channel.Capabilities { return channel.Capabilities{} }
func (f *apiFakeChannel) Health(context.Context) error       { return f.healthErr }

func (f *apiFakeChannel) Send(_ context.Context, m channel.Message) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	f.sent = append(f.sent, m)
	return nil
}

// testClockStart is the fixed instant the channel fixtures run at.
var testClockStart = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// advancingClock moves forward one second per read.
//
// Used where a handler must derive something from the CURRENT time
// rather than from a value captured when it was constructed — the
// test-send's message id is the case that matters. A fixed clock cannot
// tell the two apart: it makes a correct handler and one that stamped
// the id once look identical.
func advancingClock() func() time.Time {
	var n int64
	return func() time.Time {
		n++
		return testClockStart.Add(time.Duration(n) * time.Second)
	}
}

func channelsRouter(s *channelStub, reg ChannelRegistry) http.Handler {
	return channelsRouterAt(s, reg, func() time.Time { return testClockStart })
}

func channelsRouterAt(s *channelStub, reg ChannelRegistry, at func() time.Time) http.Handler {
	r := chi.NewRouter()
	r.Group(func(r chi.Router) {
		r.Use(JWTMiddleware([]byte(testKey)))
		r.Get("/api/v1/channels", ChannelsList(reg))
		r.Post("/api/v1/channels", ChannelsCreate(s, reg, at))
		r.Put("/api/v1/channels/{name}", ChannelsUpdate(s, reg, at))
		r.Delete("/api/v1/channels/{name}", ChannelsDelete(s, reg))
		r.Post("/api/v1/channels/{name}/probe", ChannelProbe(s, reg))
		r.Post("/api/v1/channels/{name}/test", ChannelTest(s, reg, at))
	})
	return r
}

// newChannelsRouter is the fixture-and-router pair most tests want.
func newChannelsRouter() (*channelStub, *registryStub, http.Handler) {
	s := newChannelStub()
	reg := newRegistryStub(s)
	return s, reg, channelsRouter(s, reg)
}

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }

// Trap 19, restated for the channel endpoints — and this is the row the
// P2 design doc (§5.4) requires by name.
//
// A channel is a DESTINATION PLUS A CREDENTIAL. Every publisher stack in
// the fleet holds a valid `event` token for this service, so a
// merely-signed token must not be able to list the operator's alerting
// topology, point a webhook somewhere of its choosing, or make the
// notifier send on command. The probe and the test-send matter most:
// both make an outbound request per call, so a non-operator that could
// reach them has a traffic amplifier.
//
// A FRESH fixture per call, deliberately: delete removes a channel and
// create adds one, so a shared fixture would make this table's result
// depend on its own row order.
func TestChannelEndpointsRequireAnOperatorToken(t *testing.T) {
	type req struct {
		method, path string
		body         []byte
	}
	calls := []req{
		{"GET", "/api/v1/channels", nil},
		{"POST", "/api/v1/channels", mustJSON(t, ChannelWriteRequest{
			Name: "fresh", Type: events.ChannelTypeTelegram, ChatID: "-100999", Credential: strPtr("x"),
		})},
		{"PUT", "/api/v1/channels/ops-telegram", mustJSON(t, ChannelWriteRequest{
			Type: events.ChannelTypeTelegram, ChatID: "-100123",
		})},
		{"DELETE", "/api/v1/channels/ops-telegram", nil},
		{"POST", "/api/v1/channels/ops-telegram/probe", nil},
		{"POST", "/api/v1/channels/ops-telegram/test", nil},
	}

	for _, c := range calls {
		_, _, h := newChannelsRouter()
		if rr := call(h, c.method, c.path, "", c.body); rr.Code != http.StatusUnauthorized {
			t.Errorf("%s %s unauthenticated: %d, want 401", c.method, c.path, rr.Code)
		}
		for _, op := range []string{"event", "register", "deregister", "scheduler"} {
			_, _, h := newChannelsRouter()
			rr := call(h, c.method, c.path, tokenFor(t, op, "some--stack"), c.body)
			if rr.Code != http.StatusForbidden {
				t.Errorf("%s %s with a valid %q token: %d, want 403 — a publisher must not read or write the operator's channels, nor make the notifier send on command",
					c.method, c.path, op, rr.Code)
			}
		}
		_, _, h = newChannelsRouter()
		rr := call(h, c.method, c.path, tokenFor(t, "operator", ""), c.body)
		if rr.Code < 200 || rr.Code > 299 {
			t.Errorf("%s %s as operator: %d %s", c.method, c.path, rr.Code, rr.Body.String())
		}
	}
}

// A refused request must not reach the store at all. Checked separately
// from the status codes above because "403 and wrote anyway" is a real
// shape — requireOperator returns a bool, and a handler that ignored it
// would still render the 403 the matrix asserts.
func TestChannelWritesRefusedBeforeTheStore(t *testing.T) {
	s, reg, h := newChannelsRouter()

	body := mustJSON(t, ChannelWriteRequest{
		Name: "fresh", Type: events.ChannelTypeTelegram, ChatID: "-1", Credential: strPtr("x"),
	})
	for _, op := range []string{"", "event", "scheduler"} {
		token := ""
		if op != "" {
			token = tokenFor(t, op, "some--stack")
		}
		call(h, "POST", "/api/v1/channels", token, body)
		call(h, "PUT", "/api/v1/channels/ops-telegram", token, body)
		call(h, "DELETE", "/api/v1/channels/ops-telegram", token, nil)
		call(h, "POST", "/api/v1/channels/ops-telegram/test", token, nil)
	}
	if len(s.puts) != 0 || len(s.deletes) != 0 {
		t.Errorf("non-operator requests produced %d writes and %d deletes, want none", len(s.puts), len(s.deletes))
	}
	if len(reg.sealedPlaintexts) != 0 {
		t.Errorf("a non-operator request reached SealCredential %d times", len(reg.sealedPlaintexts))
	}
	if len(reg.resolved.sent) != 0 {
		t.Errorf("a non-operator request sent %d messages", len(reg.resolved.sent))
	}
}

// The three-state credential, and the nil arm is the whole reason the
// field is a pointer: it is the "every save wipes the token" bug.
func TestChannelUpdateCredentialThreeStates(t *testing.T) {
	const sealed = "sealed-ciphertext"

	t.Run("omitted preserves", func(t *testing.T) {
		s, reg, h := newChannelsRouter()
		rr := call(h, "PUT", "/api/v1/channels/ops-telegram", tokenFor(t, "operator", ""),
			// An ordinary edit of an unrelated field, which is what the
			// SPA posts when an operator changes a severity floor.
			[]byte(`{"type":"telegram","chatId":"-100123","minSeverity":"error"}`))
		if rr.Code != http.StatusOK {
			t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
		}
		rec := s.lastPut(t)
		if string(rec.Credential) != sealed {
			t.Errorf("credential = %q, want the stored one preserved — an omitted `credential` must not wipe the token, or every unrelated save silently stops delivery", rec.Credential)
		}
		if rec.MinSeverity != channel.SeverityError {
			t.Errorf("minSeverity = %q, want the edit applied", rec.MinSeverity)
		}
		if len(reg.sealedPlaintexts) != 0 {
			t.Errorf("an omitted credential was sealed %d times, want 0", len(reg.sealedPlaintexts))
		}
	})

	t.Run("empty clears", func(t *testing.T) {
		s, _, h := newChannelsRouter()
		rr := call(h, "PUT", "/api/v1/channels/ops-telegram", tokenFor(t, "operator", ""),
			[]byte(`{"type":"telegram","chatId":"-100123","credential":""}`))
		if rr.Code != http.StatusOK {
			t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
		}
		if rec := s.lastPut(t); rec.HasCredential() {
			t.Error("an explicit empty `credential` left a credential held; that is how an operator revokes a token without deleting the channel and its routes")
		}
	})

	t.Run("value replaces", func(t *testing.T) {
		s, reg, h := newChannelsRouter()
		rr := call(h, "PUT", "/api/v1/channels/ops-telegram", tokenFor(t, "operator", ""),
			[]byte(`{"type":"telegram","chatId":"-100123","credential":"next-token"}`))
		if rr.Code != http.StatusOK {
			t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
		}
		rec := s.lastPut(t)
		if string(rec.Credential) == sealed {
			t.Error("a submitted credential did not replace the stored one")
		}
		assertSealedThroughTheRegistry(t, s, reg, "next-token")
	})
}

// assertSealedThroughTheRegistry checks that the plaintext the SPA
// submitted reached the store ONLY as ciphertext the registry produced.
//
// Two distinct failures, and neither is visible from HasCredential():
//
//  1. Stored verbatim — a bot token in plaintext in object storage.
//  2. Sealed by the handler under its own scope — ciphertext that
//     registry.credential() cannot open, so the channel saves cleanly,
//     lists as having a credential, and never delivers.
//
// Asserted on every write path, because the create and update arms seal
// in separate switch statements and a refactor can fix one of them.
func assertSealedThroughTheRegistry(t *testing.T, s *channelStub, reg *registryStub, plaintext string) {
	t.Helper()
	rec := s.lastPut(t)
	if !rec.HasCredential() {
		t.Fatal("no credential was stored for a write that supplied one")
	}
	if strings.Contains(string(rec.Credential), plaintext) {
		t.Errorf("the credential reached the store containing its own plaintext (%q); a bot token must not sit unsealed in object storage", plaintext)
	}
	if len(reg.sealedPlaintexts) != 1 || reg.sealedPlaintexts[0] != plaintext {
		t.Fatalf("SealCredential was called with %q, want exactly [%q] once — sealing anywhere but the registry produces ciphertext its own credential() cannot open, and the channel would save cleanly and never deliver",
			reg.sealedPlaintexts, plaintext)
	}
	want, err := reg.SealCredential(plaintext)
	if err != nil {
		t.Fatalf("re-seal for comparison: %v", err)
	}
	// Undo this helper's own recording, so a caller that asserts on
	// sealedPlaintexts afterwards sees only the handler's calls.
	reg.sealedPlaintexts = reg.sealedPlaintexts[:len(reg.sealedPlaintexts)-1]
	if string(rec.Credential) != string(want) {
		t.Errorf("stored credential is not what the registry returned for this plaintext; it was sealed somewhere else")
	}
}

// No read path renders a credential back, in any state. Asserted over
// every response body an operator can reach, because the regression
// this guards is a `json:"credential"` tag added to the wrong struct.
func TestChannelResponsesNeverEchoACredential(t *testing.T) {
	s, _, h := newChannelsRouter()
	s.channels["hook"] = &events.ChannelRecord{
		Name: "hook", Type: events.ChannelTypeWebhook, URL: "https://example.com/hook",
		Enabled: true, Credential: []byte("sealed-ciphertext"),
	}
	op := tokenFor(t, "operator", "")

	bodies := map[string]string{
		"list":   call(h, "GET", "/api/v1/channels", op, nil).Body.String(),
		"probe":  call(h, "POST", "/api/v1/channels/hook/probe", op, nil).Body.String(),
		"update": call(h, "PUT", "/api/v1/channels/hook", op, []byte(`{"type":"webhook","url":"https://example.com/hook","credential":"a-submitted-secret"}`)).Body.String(),
		"create": call(h, "POST", "/api/v1/channels", op, []byte(`{"name":"fresh","type":"telegram","chatId":"-1","credential":"another-secret"}`)).Body.String(),
	}
	for name, body := range bodies {
		for _, leak := range []string{"a-submitted-secret", "another-secret", "sealed-ciphertext", "sealed:"} {
			if strings.Contains(body, leak) {
				t.Errorf("the %s response contains %q: %s", name, leak, body)
			}
		}
		if !strings.Contains(body, "hasCredential") && name != "probe" {
			t.Errorf("the %s response does not report hasCredential, which is what replaces the value: %s", name, body)
		}
	}
}

// Managed channels are read-only here, and the refusal is checked
// against the DECLARATION before the store is read — a replica that
// could not seed has the declared name stored without Managed set.
func TestChannelWritesRefuseAManagedName(t *testing.T) {
	op := tokenFor(t, "operator", "")

	t.Run("declared but not yet seeded", func(t *testing.T) {
		s, reg, h := newChannelsRouter()
		reg.managed = map[string]struct{}{"declared": {}}
		// Deliberately absent from the store AND absent as a record:
		// this is the un-seeded replica.
		for _, c := range []struct{ method, path string }{
			{"POST", "/api/v1/channels"},
			{"PUT", "/api/v1/channels/declared"},
			{"DELETE", "/api/v1/channels/declared"},
		} {
			body := mustJSON(t, ChannelWriteRequest{Name: "declared", Type: events.ChannelTypeTelegram, ChatID: "-1"})
			if c.method == "PUT" {
				body = mustJSON(t, ChannelWriteRequest{Type: events.ChannelTypeTelegram, ChatID: "-1"})
			}
			rr := call(h, c.method, c.path, op, body)
			if rr.Code != http.StatusConflict {
				t.Errorf("%s %s on a declared name: %d, want 409", c.method, c.path, rr.Code)
				continue
			}
			msg := errorBody(t, rr.Body.Bytes())
			if !strings.Contains(msg, "server.yaml") {
				t.Errorf("%s %s error = %q, want it to name server.yaml — a bare 409 sends an operator looking for a conflict they cannot find", c.method, c.path, msg)
			}
		}
		if len(s.puts) != 0 || len(s.deletes) != 0 {
			t.Errorf("a declared channel was written (%d puts, %d deletes)", len(s.puts), len(s.deletes))
		}
	})

	t.Run("stored as managed", func(t *testing.T) {
		s, _, h := newChannelsRouter()
		// ManagedNames is EMPTY: the record's own flag must still refuse,
		// which is what covers a channel removed from server.yaml whose
		// record has not been re-seeded yet.
		s.channels["seeded"] = &events.ChannelRecord{
			Name: "seeded", Type: events.ChannelTypeTelegram, ChatID: "-1", Enabled: true, Managed: true,
		}
		for _, c := range []struct{ method, path string }{
			{"POST", "/api/v1/channels"},
			{"PUT", "/api/v1/channels/seeded"},
			{"DELETE", "/api/v1/channels/seeded"},
		} {
			body := mustJSON(t, ChannelWriteRequest{Name: "seeded", Type: events.ChannelTypeTelegram, ChatID: "-1"})
			if c.method == "PUT" {
				body = mustJSON(t, ChannelWriteRequest{Type: events.ChannelTypeTelegram, ChatID: "-1"})
			}
			if rr := call(h, c.method, c.path, op, body); rr.Code != http.StatusConflict {
				t.Errorf("%s %s on a stored-managed channel: %d, want 409", c.method, c.path, rr.Code)
			}
		}
		if len(s.puts) != 0 || len(s.deletes) != 0 {
			t.Errorf("a managed channel was written (%d puts, %d deletes)", len(s.puts), len(s.deletes))
		}
	})
}

// A POST onto an existing name is 409, not an implicit update: a
// mistyped name must not discard another channel's credential and
// filters.
func TestChannelCreateRefusesAnExistingName(t *testing.T) {
	s, _, h := newChannelsRouter()
	rr := call(h, "POST", "/api/v1/channels", tokenFor(t, "operator", ""),
		mustJSON(t, ChannelWriteRequest{Name: "ops-telegram", Type: events.ChannelTypeTelegram, ChatID: "-999"}))
	if rr.Code != http.StatusConflict {
		t.Fatalf("duplicate create: %d, want 409", rr.Code)
	}
	if msg := errorBody(t, rr.Body.Bytes()); !strings.Contains(msg, "PUT /api/v1/channels/") {
		t.Errorf("error = %q, want it to name the request that would work", msg)
	}
	if len(s.puts) != 0 {
		t.Error("a duplicate create overwrote the existing channel")
	}
	if string(s.channels["ops-telegram"].Credential) != "sealed-ciphertext" {
		t.Error("the existing channel's credential was replaced by a duplicate create")
	}
}

// Create defaults Enabled to true; update PRESERVES it. Different
// defaults on the two verbs, and the update side is the one that
// matters: otherwise saving a filter change un-mutes a channel an
// operator deliberately muted.
func TestChannelEnabledDefaults(t *testing.T) {
	op := tokenFor(t, "operator", "")

	t.Run("create defaults to enabled", func(t *testing.T) {
		s, _, h := newChannelsRouter()
		if rr := call(h, "POST", "/api/v1/channels", op,
			[]byte(`{"name":"fresh","type":"telegram","chatId":"-1"}`)); rr.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
		}
		if !s.lastPut(t).Enabled {
			t.Error("a newly created channel is muted; configure-test-enable should not need a second action")
		}
	})

	t.Run("create honours an explicit false", func(t *testing.T) {
		s, _, h := newChannelsRouter()
		if rr := call(h, "POST", "/api/v1/channels", op,
			mustJSON(t, ChannelWriteRequest{Name: "fresh", Type: events.ChannelTypeTelegram, ChatID: "-1", Enabled: boolPtr(false)})); rr.Code != http.StatusCreated {
			t.Fatalf("create: %d", rr.Code)
		}
		if s.lastPut(t).Enabled {
			t.Error("an explicit `\"enabled\": false` was overridden by the create default; that is what the pointer exists to distinguish")
		}
	})

	t.Run("update preserves a muted channel", func(t *testing.T) {
		s, _, h := newChannelsRouter()
		s.channels["muted"] = &events.ChannelRecord{
			Name: "muted", Type: events.ChannelTypeTelegram, ChatID: "-1", Enabled: false,
		}
		if rr := call(h, "PUT", "/api/v1/channels/muted", op,
			[]byte(`{"type":"telegram","chatId":"-1","minSeverity":"critical"}`)); rr.Code != http.StatusOK {
			t.Fatalf("update: %d %s", rr.Code, rr.Body.String())
		}
		if s.lastPut(t).Enabled {
			t.Error("an omitted `enabled` on UPDATE un-muted the channel; the create default must not leak onto the update path")
		}
	})

	t.Run("update honours an explicit true", func(t *testing.T) {
		s, _, h := newChannelsRouter()
		s.channels["muted"] = &events.ChannelRecord{
			Name: "muted", Type: events.ChannelTypeTelegram, ChatID: "-1", Enabled: false,
		}
		if rr := call(h, "PUT", "/api/v1/channels/muted", op,
			mustJSON(t, ChannelWriteRequest{Type: events.ChannelTypeTelegram, ChatID: "-1", Enabled: boolPtr(true)})); rr.Code != http.StatusOK {
			t.Fatalf("update: %d", rr.Code)
		}
		if !s.lastPut(t).Enabled {
			t.Error("an explicit un-mute did not apply")
		}
	})
}

// An update preserves CreatedAt and stamps UpdatedAt: "when was this
// channel last changed" is the audit question, and a create stamp that
// moved on every save answers it wrongly.
func TestChannelUpdatePreservesCreatedAt(t *testing.T) {
	s, _, h := newChannelsRouter()
	created := s.channels["ops-telegram"].CreatedAt
	rr := call(h, "PUT", "/api/v1/channels/ops-telegram", tokenFor(t, "operator", ""),
		[]byte(`{"type":"telegram","chatId":"-100123"}`))
	if rr.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rr.Code, rr.Body.String())
	}
	rec := s.lastPut(t)
	if !rec.CreatedAt.Equal(created) {
		t.Errorf("createdAt = %v, want the original %v", rec.CreatedAt, created)
	}
	if !rec.UpdatedAt.After(created) {
		t.Errorf("updatedAt = %v, want the write's stamp", rec.UpdatedAt)
	}
}

// A rename is refused rather than ignored. Routes reference channels by
// name, so a body that looks like a rename must not appear to have
// worked — it would leave the route dangling and every delivery failing
// permanently.
func TestChannelUpdateRefusesARename(t *testing.T) {
	s, _, h := newChannelsRouter()
	rr := call(h, "PUT", "/api/v1/channels/ops-telegram", tokenFor(t, "operator", ""),
		mustJSON(t, ChannelWriteRequest{Name: "renamed", Type: events.ChannelTypeTelegram, ChatID: "-1"}))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("mismatched body name: %d, want 400", rr.Code)
	}
	msg := errorBody(t, rr.Body.Bytes())
	if !strings.Contains(msg, "cannot be renamed") || !strings.Contains(msg, "delete the old") {
		t.Errorf("error = %q, want it to say why and what to do instead", msg)
	}
	if len(s.puts) != 0 {
		t.Error("a refused rename still wrote")
	}

	// A body that REPEATS the path name is fine — that is what the SPA
	// posts when it round-trips the form it loaded.
	if rr := call(h, "PUT", "/api/v1/channels/ops-telegram", tokenFor(t, "operator", ""),
		mustJSON(t, ChannelWriteRequest{Name: "ops-telegram", Type: events.ChannelTypeTelegram, ChatID: "-1"})); rr.Code != http.StatusOK {
		t.Errorf("body name matching the path: %d, want 200 — the SPA round-trips the name it loaded", rr.Code)
	}
}

func TestChannelUpdateUnknownNameIs404(t *testing.T) {
	_, _, h := newChannelsRouter()
	for _, c := range []struct{ method, path string }{
		{"PUT", "/api/v1/channels/ghost"},
		{"DELETE", "/api/v1/channels/ghost"},
		{"POST", "/api/v1/channels/ghost/probe"},
		{"POST", "/api/v1/channels/ghost/test"},
	} {
		rr := call(h, c.method, c.path, tokenFor(t, "operator", ""),
			mustJSON(t, ChannelWriteRequest{Type: events.ChannelTypeTelegram, ChatID: "-1"}))
		if rr.Code != http.StatusNotFound {
			t.Errorf("%s %s: %d, want 404", c.method, c.path, rr.Code)
		}
	}
}

// Validation is the handler's, and it runs BEFORE the store. The cases
// here are the ones that would otherwise save cleanly and deliver
// nothing.
func TestChannelWriteValidates(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"no name", `{"type":"telegram","chatId":"-1"}`, "`name` is required"},
		{"bad charset", `{"name":"ops telegram","type":"telegram","chatId":"-1"}`, "may contain only"},
		{"reserved suffix", `{"name":"ops-legacy","type":"telegram","chatId":"-1"}`, "reserved"},
		{"no type", `{"name":"fresh","chatId":"-1"}`, "needs a `type`"},
		{"unknown type", `{"name":"fresh","type":"carrier-pigeon"}`, "unknown `type`"},
		{"telegram without a chat id", `{"name":"fresh","type":"telegram"}`, "needs a `chatId`"},
		{"webhook without a url", `{"name":"fresh","type":"webhook"}`, "needs a `url`"},
		{"unknown severity", `{"name":"fresh","type":"telegram","chatId":"-1","minSeverity":"loud"}`, "unknown `minSeverity`"},
		// The SSRF gate, reached through the handler rather than only
		// through the validator's own unit test — the wiring is the part
		// that can be dropped by a refactor.
		{"webhook at the metadata endpoint", `{"name":"fresh","type":"webhook","url":"https://169.254.169.254/latest/meta-data/"}`, "link-local"},
		{"webhook over http", `{"name":"fresh","type":"webhook","url":"http://example.com/hook"}`, "must be https"},
		{"telegram with a url", `{"name":"fresh","type":"telegram","chatId":"-1","url":"https://example.com"}`, "must not set `url`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, h := newChannelsRouter()
			rr := call(h, "POST", "/api/v1/channels", tokenFor(t, "operator", ""), []byte(tc.body))
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("%d, want 400 (%s)", rr.Code, rr.Body.String())
			}
			if msg := errorBody(t, rr.Body.Bytes()); !strings.Contains(msg, tc.want) {
				t.Errorf("error = %q, want it to mention %q", msg, tc.want)
			}
			if len(s.puts) != 0 {
				t.Error("an invalid channel was written")
			}
		})
	}
}

func TestChannelWriteMalformedBody(t *testing.T) {
	s, _, h := newChannelsRouter()
	for _, c := range []struct{ method, path string }{
		{"POST", "/api/v1/channels"},
		{"PUT", "/api/v1/channels/ops-telegram"},
	} {
		rr := call(h, c.method, c.path, tokenFor(t, "operator", ""), []byte(`{"name":`))
		if rr.Code != http.StatusBadRequest {
			t.Errorf("%s malformed JSON: %d, want 400", c.method, rr.Code)
		}
	}
	if len(s.puts) != 0 {
		t.Error("a malformed body reached the store")
	}
}

// Delete is refused while anything still names the channel. The
// alternative is a routing table the SPA cannot save until the operator
// works out which rule is broken — ValidateRouteTable already refuses a
// dangling reference on the routing side.
func TestChannelDeleteRefusedWhileReferenced(t *testing.T) {
	op := tokenFor(t, "operator", "")

	for _, tc := range []struct {
		name  string
		setup func(*channelStub)
		want  string
	}{
		{
			name: "a UI route",
			setup: func(s *channelStub) {
				s.routes.Routes = []events.RouteRecord{
					{Name: "pager", Enabled: true, Channels: []string{"ops-telegram"}},
				}
			},
			want: `route "pager"`,
		},
		{
			name: "a server.yaml route",
			setup: func(s *channelStub) {
				s.routes.Routes = []events.RouteRecord{
					{Name: "declared", Enabled: true, Channels: []string{"ops-telegram"}, Managed: true},
				}
			},
			// Distinguished, because the fix is in a different place: the
			// operator has to edit server.yaml and redeploy, not click
			// something in the SPA.
			want: `server.yaml route "declared"`,
		},
		{
			name: "the default channel",
			setup: func(s *channelStub) {
				s.defaults = &events.DefaultsDocument{Channel: "ops-telegram"}
			},
			want: "the default channel",
		},
		{
			name: "the server.yaml default channel",
			setup: func(s *channelStub) {
				s.defaults = &events.DefaultsDocument{Channel: "ops-telegram", Managed: true}
			},
			want: "the server.yaml default channel",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, h := newChannelsRouter()
			tc.setup(s)
			rr := call(h, "DELETE", "/api/v1/channels/ops-telegram", op, nil)
			if rr.Code != http.StatusConflict {
				t.Fatalf("%d, want 409", rr.Code)
			}
			if msg := errorBody(t, rr.Body.Bytes()); !strings.Contains(msg, tc.want) {
				t.Errorf("error = %q, want it to name %q so the operator knows where to look", msg, tc.want)
			}
			if len(s.deletes) != 0 {
				t.Error("a referenced channel was deleted")
			}
		})
	}

	t.Run("every blocker is named at once", func(t *testing.T) {
		s, _, h := newChannelsRouter()
		s.routes.Routes = []events.RouteRecord{
			{Name: "first", Enabled: true, Channels: []string{"ops-telegram"}},
			{Name: "second", Enabled: true, Channels: []string{"other", "ops-telegram"}},
		}
		s.defaults = &events.DefaultsDocument{Channel: "ops-telegram"}
		rr := call(h, "DELETE", "/api/v1/channels/ops-telegram", op, nil)
		msg := errorBody(t, rr.Body.Bytes())
		for _, want := range []string{`"first"`, `"second"`, "the default channel"} {
			if !strings.Contains(msg, want) {
				// One-at-a-time would make an operator delete-and-retry
				// once per reference to discover the list.
				t.Errorf("error = %q, want it to name %s too", msg, want)
			}
		}
	})

	t.Run("an unreferenced channel deletes", func(t *testing.T) {
		s, _, h := newChannelsRouter()
		s.routes.Routes = []events.RouteRecord{
			{Name: "pager", Enabled: true, Channels: []string{"somebody-else"}},
		}
		if rr := call(h, "DELETE", "/api/v1/channels/ops-telegram", op, nil); rr.Code != http.StatusNoContent {
			t.Fatalf("%d, want 204", rr.Code)
		}
		if len(s.deletes) != 1 || s.deletes[0] != "ops-telegram" {
			t.Errorf("deletes = %v, want exactly the one channel", s.deletes)
		}
	})
}

// A probe or a test against an UNBUILDABLE channel answers 200 with
// healthy/sent false. The instinct is 5xx, and it is wrong: "this
// channel cannot be built" is the ANSWER to the question asked, and a
// 500 renders in the SPA as "the probe is broken" rather than "the
// channel is".
func TestProbeAndTestAnswer200ForAnUnusableChannel(t *testing.T) {
	op := tokenFor(t, "operator", "")

	t.Run("probe, unbuildable", func(t *testing.T) {
		_, reg, h := newChannelsRouter()
		reg.resolveErr = errors.New(`channel "ops-telegram" (telegram) is configured but unusable: no credential held`)
		rr := call(h, "POST", "/api/v1/channels/ops-telegram/probe", op, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("%d, want 200 — an unusable channel is an answer, not a server error", rr.Code)
		}
		var resp ChannelProbeResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Healthy {
			t.Error("healthy = true for a channel that could not be built")
		}
		if !strings.Contains(resp.Reason, "no credential held") {
			t.Errorf("reason = %q, want the build failure verbatim", resp.Reason)
		}
	})

	t.Run("probe, Health fails", func(t *testing.T) {
		_, reg, h := newChannelsRouter()
		reg.resolved.healthErr = errors.New("telegram getMe: 401 unauthorized")
		rr := call(h, "POST", "/api/v1/channels/ops-telegram/probe", op, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("%d, want 200", rr.Code)
		}
		var resp ChannelProbeResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Healthy || !strings.Contains(resp.Reason, "401") {
			t.Errorf("resp = %+v, want unhealthy with the channel's own reason", resp)
		}
	})

	t.Run("probe reports enabled alongside healthy", func(t *testing.T) {
		s, _, h := newChannelsRouter()
		s.channels["ops-telegram"].Enabled = false
		rr := call(h, "POST", "/api/v1/channels/ops-telegram/probe", op, nil)
		var resp ChannelProbeResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !resp.Healthy {
			t.Fatalf("resp = %+v, want healthy", resp)
		}
		if resp.Enabled {
			// Healthy AND muted is a real state, and "I tested it and it
			// works" must not be read as "it will deliver".
			t.Error("a muted channel reported enabled=true; the UI could not then say \"this works, but it is muted\"")
		}
	})

	t.Run("test, unbuildable", func(t *testing.T) {
		_, reg, h := newChannelsRouter()
		reg.resolveErr = errors.New("configured but unusable: no credential held")
		rr := call(h, "POST", "/api/v1/channels/ops-telegram/test", op, nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("%d, want 200", rr.Code)
		}
		var resp ChannelTestResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Sent {
			t.Error("sent = true for a channel that could not be built")
		}
		if !resp.Permanent {
			t.Error("permanent = false for a configuration failure; the SPA would tell the operator to try again rather than to fix the config")
		}
	})
}

// The test-send classifies its failure the same way the delivery queue
// does, so "fix your config" and "try again" do not become the same
// message.
func TestChannelTestClassifiesTheFailure(t *testing.T) {
	op := tokenFor(t, "operator", "")

	for _, tc := range []struct {
		name          string
		err           error
		wantPermanent bool
	}{
		{"permanent", channel.Permanent(errors.New("telegram sendMessage: 400 chat not found")), true},
		{"transient", errors.New("Post https://api.telegram.org: i/o timeout"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, reg, h := newChannelsRouter()
			reg.resolved.sendErr = tc.err
			rr := call(h, "POST", "/api/v1/channels/ops-telegram/test", op, nil)
			if rr.Code != http.StatusOK {
				t.Fatalf("%d, want 200", rr.Code)
			}
			var resp ChannelTestResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.Sent {
				t.Error("sent = true after a failed send")
			}
			if resp.Permanent != tc.wantPermanent {
				t.Errorf("permanent = %v, want %v", resp.Permanent, tc.wantPermanent)
			}
			// Verbatim: the whole point of a test message is to show the
			// operator what the channel said.
			if !strings.Contains(resp.Error, tc.err.Error()) {
				t.Errorf("error = %q, want the channel's own text %q", resp.Error, tc.err.Error())
			}
		})
	}
}

// A test-send sends exactly one message, through the channel, with the
// severity and markers that say it is not a real alert.
func TestChannelTestSendsOneMessage(t *testing.T) {
	s := newChannelStub()
	reg := newRegistryStub(s)
	// An ADVANCING clock: the id must come from the time of the request,
	// not from one captured when the handler was built.
	h := channelsRouterAt(s, reg, advancingClock())
	rr := call(h, "POST", "/api/v1/channels/ops-telegram/test", tokenFor(t, "operator", ""), nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	var resp ChannelTestResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.Sent || resp.Error != "" {
		t.Fatalf("resp = %+v, want a clean send", resp)
	}
	if len(reg.resolved.sent) != 1 {
		t.Fatalf("sent %d messages, want exactly 1", len(reg.resolved.sent))
	}
	m := reg.resolved.sent[0]
	if m.Severity != channel.SeverityInfo {
		t.Errorf("severity = %q, want info", m.Severity)
	}
	if m.Kind != "notifier.test" {
		t.Errorf("kind = %q, want notifier.test so the receiver can tell a test from an alert", m.Kind)
	}
	if !strings.Contains(m.ID, "notifier-test:ops-telegram:") {
		t.Errorf("id = %q, want the channel-scoped test prefix", m.ID)
	}
	if !strings.Contains(m.Body, "not a real alert") {
		t.Errorf("body = %q, want it to say so in the message itself — the person reading it in Telegram has no other context", m.Body)
	}

	// A second test produces a DIFFERENT id, so a receiver that dedupes
	// on X-SC-Event-Id does not swallow the retest after a fix.
	rr = call(h, "POST", "/api/v1/channels/ops-telegram/test", tokenFor(t, "operator", ""), nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("second test: %d", rr.Code)
	}
	if len(reg.resolved.sent) != 2 {
		t.Fatalf("sent %d messages after two tests", len(reg.resolved.sent))
	}
	if reg.resolved.sent[1].ID == m.ID {
		t.Error("two test sends produced the same id; a deduping receiver would swallow the second, and the operator would read that as \"my fix did not work\"")
	}
}

// Overrides, and an EMPTY body, both work. The empty-body case is the
// one the SPA's button actually posts, and an EOF from the decoder must
// not read as a malformed body.
func TestChannelTestBodyHandling(t *testing.T) {
	op := tokenFor(t, "operator", "")

	t.Run("empty body", func(t *testing.T) {
		_, reg, h := newChannelsRouter()
		if rr := call(h, "POST", "/api/v1/channels/ops-telegram/test", op, nil); rr.Code != http.StatusOK {
			t.Fatalf("%d %s", rr.Code, rr.Body.String())
		}
		if len(reg.resolved.sent) != 1 {
			t.Fatal("an empty body sent nothing")
		}
	})

	t.Run("overrides", func(t *testing.T) {
		_, reg, h := newChannelsRouter()
		if rr := call(h, "POST", "/api/v1/channels/ops-telegram/test", op,
			mustJSON(t, ChannelTestRequest{Title: "my title", Body: "my body"})); rr.Code != http.StatusOK {
			t.Fatalf("%d", rr.Code)
		}
		m := reg.resolved.sent[0]
		if m.Title != "my title" || m.Body != "my body" {
			t.Errorf("message = %+v, want the submitted overrides", m)
		}
	})

	t.Run("malformed body", func(t *testing.T) {
		_, reg, h := newChannelsRouter()
		if rr := call(h, "POST", "/api/v1/channels/ops-telegram/test", op, []byte(`{"title":`)); rr.Code != http.StatusBadRequest {
			t.Errorf("%d, want 400", rr.Code)
		}
		if len(reg.resolved.sent) != 0 {
			t.Error("a malformed body still sent a message")
		}
	})
}

// A DISABLED channel is testable. "Configure, test, then enable" is the
// order an operator works in, and refusing would force enabling an
// unverified channel — which is how a storming one gets turned on.
func TestChannelTestWorksOnADisabledChannel(t *testing.T) {
	s, reg, h := newChannelsRouter()
	s.channels["ops-telegram"].Enabled = false
	if rr := call(h, "POST", "/api/v1/channels/ops-telegram/test", tokenFor(t, "operator", ""), nil); rr.Code != http.StatusOK {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	if len(reg.resolved.sent) != 1 {
		t.Error("a disabled channel refused a test send; an operator would have to enable an unverified channel to check it")
	}
}

// A create/update response renders through the SAME projection the list
// uses, so the form an operator just saved and a page reload cannot
// disagree about the effective values.
func TestChannelWriteRendersThroughStatus1(t *testing.T) {
	s, reg, h := newChannelsRouter()
	rr := call(h, "POST", "/api/v1/channels", tokenFor(t, "operator", ""),
		mustJSON(t, ChannelWriteRequest{
			Name: "fresh", Type: events.ChannelTypeWebhook, URL: "https://example.com/hook",
			MinSeverity: channel.SeverityCritical, Credential: strPtr("hmac-secret"),
		}))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	// The CREATE arm seals in its own switch, separately from update's —
	// so it gets its own assertion rather than relying on that one.
	assertSealedThroughTheRegistry(t, s, reg, "hmac-secret")

	var st registry.Status
	if err := json.Unmarshal(rr.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if st.Name != "fresh" || st.Type != events.ChannelTypeWebhook || st.MinSeverity != channel.SeverityCritical {
		t.Fatalf("status = %+v, want the channel as stored", st)
	}
	if !st.HasCredential {
		t.Error("hasCredential = false after a create that supplied one")
	}
	if st.Managed {
		t.Error("a SPA-created channel came back managed; a client must not be able to forge that flag")
	}
	if _, ok := s.channels["fresh"]; !ok {
		t.Error("the response rendered a channel that was never stored")
	}
}

// The write SUCCEEDED and only the rendering failed. Answering 5xx here
// would tell the SPA to retry a write that already landed — and the
// second attempt would hit the duplicate-name 409, which reads as "the
// save failed" on a save that worked.
func TestChannelWriteKeepsItsStatusWhenRenderingFails(t *testing.T) {
	for _, tc := range []struct {
		name  string
		apply func(*registryStub)
	}{
		{"Status1 errors", func(r *registryStub) { r.status1Err = errors.New("storage unavailable") }},
		{"Status1 reports missing", func(r *registryStub) { r.status1Missing = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, reg, h := newChannelsRouter()
			tc.apply(reg)
			rr := call(h, "POST", "/api/v1/channels", tokenFor(t, "operator", ""),
				mustJSON(t, ChannelWriteRequest{Name: "fresh", Type: events.ChannelTypeTelegram, ChatID: "-1"}))
			if rr.Code != http.StatusCreated {
				t.Fatalf("%d, want 201 — the write landed", rr.Code)
			}
			if len(s.puts) != 1 {
				t.Fatalf("puts = %d, want the write to have happened", len(s.puts))
			}
			var st registry.Status
			if err := json.Unmarshal(rr.Body.Bytes(), &st); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if st.Name != "fresh" {
				t.Errorf("degraded body = %+v, want at least the name so the SPA can re-read it", st)
			}
		})
	}
}

// No encryption key is the one sealing failure an operator can act on,
// so its message is returned rather than swallowed into a bare 500 —
// and nothing is stored, because a channel that saved without its
// credential would list fine and deliver nothing.
func TestChannelWriteSealingFailureIsActionable(t *testing.T) {
	for _, c := range []struct {
		method, path, body string
	}{
		{"POST", "/api/v1/channels", `{"name":"fresh","type":"telegram","chatId":"-1","credential":"a-token"}`},
		{"PUT", "/api/v1/channels/ops-telegram", `{"type":"telegram","chatId":"-100123","credential":"a-token"}`},
	} {
		s, reg, h := newChannelsRouter()
		reg.sealErr = errors.New("this process has no encryption key, so a channel credential cannot be sealed; set the component's signingKey/encryptionKey and redeploy")
		rr := call(h, c.method, c.path, tokenFor(t, "operator", ""), []byte(c.body))
		if rr.Code != http.StatusInternalServerError {
			t.Errorf("%s: %d, want 500", c.method, rr.Code)
			continue
		}
		msg := errorBody(t, rr.Body.Bytes())
		if !strings.Contains(msg, "no encryption key") || !strings.Contains(msg, "redeploy") {
			t.Errorf("%s: error = %q, want the actionable message rather than a bare 500", c.method, msg)
		}
		if len(s.puts) != 0 {
			t.Errorf("%s: a channel was stored without the credential it was given; it would list fine and deliver nothing", c.method)
		}
	}
}

// A store failure is a 500 that does NOT carry the store's own error
// text: a bucket name or a path is infrastructure detail, and the SPA
// cannot act on it anyway.
func TestChannelStoreFailuresAre500(t *testing.T) {
	op := tokenFor(t, "operator", "")
	boom := errors.New("s3: AccessDenied on arn:aws:s3:::notifier-internal-bucket")

	for _, tc := range []struct {
		name         string
		apply        func(*channelStub, *registryStub)
		method, path string
		body         []byte
	}{
		{
			name:   "list",
			apply:  func(_ *channelStub, r *registryStub) { r.statusErr = boom },
			method: "GET", path: "/api/v1/channels",
		},
		{
			name:   "create read",
			apply:  func(s *channelStub, _ *registryStub) { s.getErr = boom },
			method: "POST", path: "/api/v1/channels",
			body: []byte(`{"name":"fresh","type":"telegram","chatId":"-1"}`),
		},
		{
			name:   "create write",
			apply:  func(s *channelStub, _ *registryStub) { s.putErr = boom },
			method: "POST", path: "/api/v1/channels",
			body: []byte(`{"name":"fresh","type":"telegram","chatId":"-1"}`),
		},
		{
			name:   "update write",
			apply:  func(s *channelStub, _ *registryStub) { s.putErr = boom },
			method: "PUT", path: "/api/v1/channels/ops-telegram",
			body: []byte(`{"type":"telegram","chatId":"-100123"}`),
		},
		{
			name:   "delete route read",
			apply:  func(s *channelStub, _ *registryStub) { s.routesErr = boom },
			method: "DELETE", path: "/api/v1/channels/ops-telegram",
		},
		{
			name:   "delete write",
			apply:  func(s *channelStub, _ *registryStub) { s.deleteErr = boom },
			method: "DELETE", path: "/api/v1/channels/ops-telegram",
		},
		{
			name:   "probe read",
			apply:  func(s *channelStub, _ *registryStub) { s.getErr = boom },
			method: "POST", path: "/api/v1/channels/ops-telegram/probe",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, reg, h := newChannelsRouter()
			tc.apply(s, reg)
			rr := call(h, tc.method, tc.path, op, tc.body)
			if rr.Code != http.StatusInternalServerError {
				t.Fatalf("%d, want 500 (%s)", rr.Code, rr.Body.String())
			}
			if strings.Contains(rr.Body.String(), "notifier-internal-bucket") {
				t.Errorf("body = %q, want the store's error kept out of the response", rr.Body.String())
			}
		})
	}
}

// An empty channel list renders as `[]`, not `null`: a SPA that does
// `channels.map(...)` on null throws, and the operator sees a blank page
// instead of "no channels configured" — which is exactly the state a
// fresh notifier is in.
func TestChannelsListNormalisesAnEmptyList(t *testing.T) {
	s, _, h := newChannelsRouter()
	s.channels = map[string]*events.ChannelRecord{}
	rr := call(h, "GET", "/api/v1/channels", tokenFor(t, "operator", ""), nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	if body := rr.Body.String(); strings.Contains(body, "null") {
		t.Errorf("body = %s, want an empty array rather than null", body)
	}
	var resp ChannelsResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Count != 0 || len(resp.Channels) != 0 {
		t.Fatalf("resp = %+v, want an empty list", resp)
	}
}
