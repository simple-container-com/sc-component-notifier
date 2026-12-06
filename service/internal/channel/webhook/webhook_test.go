// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/simple-container-com/sc-component-notifier/service/internal/channel"
	"github.com/simple-container-com/sc-component-notifier/service/internal/events"
)

var fixedNow = time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)

func testMessage() channel.Message {
	return channel.Message{
		ID:       "backup.failed:forge-conductor:run-77",
		Title:    "Backup failed",
		Body:     "mongodump exited 1",
		Severity: channel.SeverityError,
		Source:   "my-backup",
		Kind:     "backup.failed",
		Subject:  "forge-conductor",
		URL:      "https://backup.simple-forge.com/runs/77",
		Labels:   map[string]string{"region": "eu-west-1"},
		At:       fixedNow,
	}
}

type capture struct {
	headers http.Header
	body    []byte
	count   int
}

func newServer(t *testing.T, status int, respBody string) (string, *capture) {
	t.Helper()
	cap := &capture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		cap.headers = r.Header.Clone()
		cap.body = b
		cap.count++
		w.WriteHeader(status)
		_, _ = w.Write([]byte(respBody))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, cap
}

// newLocal builds a channel that may talk to an httptest server.
//
// Every test below needs this, and the reason is itself the point of the
// send-time guard: httptest listens on LOOPBACK, and New's default
// client refuses to dial loopback. So a test exercising signing or
// payload shape has to opt out of the destination guard explicitly,
// while the guard's own tests (TestSendToInternalAddressIsRefused,
// TestDefaultClientRefusesLoopback) use the real default.
//
// This is the seam working as intended: a channel built the normal way
// cannot reach anything internal, and a test that wants to has to say
// so in one visible place.
func newLocal(t *testing.T, cfg Config) *Channel {
	t.Helper()
	if cfg.Client == nil {
		cfg.Client = channel.NewUnguardedHTTPClient()
	}
	return New(cfg)
}

// TestSignatureVerifiesAgainstReceiverSide is the contract: a receiver
// recomputing the HMAC from the headers and the raw body must get the
// same value. If the separator or the field order drifts, every receiver
// in the world rejects every message — and the notifier looks fine from
// the inside.
func TestSignatureVerifiesAgainstReceiverSide(t *testing.T) {
	url, cap := newServer(t, 200, "")
	ch := newLocal(t, Config{
		Name: "ims", URL: url, Secret: "shhh",
		Now: func() time.Time { return fixedNow },
	})

	if err := ch.Send(context.Background(), testMessage()); err != nil {
		t.Fatalf("Send: %v", err)
	}

	ts := cap.headers.Get(TimestampHeader)
	sig := cap.headers.Get(SignatureHeader)
	if ts == "" || sig == "" {
		t.Fatalf("missing headers: ts=%q sig=%q", ts, sig)
	}
	if want := Sign("shhh", ts, cap.body); sig != want {
		t.Errorf("signature mismatch\n got %s\nwant %s", sig, want)
	}
	// The wrong secret must NOT verify — otherwise the test above would
	// pass for any implementation at all.
	if Sign("wrong", ts, cap.body) == sig {
		t.Error("the signature verifies under a different secret")
	}
	// Nor a tampered body.
	if Sign("shhh", ts, append(cap.body, ' ')) == sig {
		t.Error("the signature verifies over a modified body")
	}
}

// TestSignatureCoversTimestamp: signing the body alone would let an
// intercepted request be replayed forever. The timestamp must be inside
// the MAC, not merely alongside it.
func TestSignatureCoversTimestamp(t *testing.T) {
	body := []byte(`{"a":1}`)
	a := Sign("k", "1700000000", body)
	b := Sign("k", "1700000001", body)
	if a == b {
		t.Error("the signature is identical for two timestamps — a replayed body stays valid forever")
	}
}

// TestTimestampIsFresh: a receiver rejects a stale timestamp, so the
// header must carry send time rather than, say, the event time (which
// for a retried delivery can be hours old).
func TestTimestampIsFresh(t *testing.T) {
	url, cap := newServer(t, 200, "")
	// Event time well in the past; send time is now.
	sendTime := time.Date(2026, 11, 23, 18, 30, 0, 0, time.UTC)
	ch := newLocal(t, Config{
		Name: "ims", URL: url, Secret: "shhh",
		Now: func() time.Time { return sendTime },
	})

	m := testMessage()
	m.At = fixedNow // 6.5h earlier

	if err := ch.Send(context.Background(), m); err != nil {
		t.Fatalf("Send: %v", err)
	}
	got, err := strconv.ParseInt(cap.headers.Get(TimestampHeader), 10, 64)
	if err != nil {
		t.Fatalf("timestamp header not an integer: %v", err)
	}
	if got != sendTime.Unix() {
		t.Errorf("timestamp = %d (%s), want the SEND time %d — a receiver's freshness window would reject this",
			got, time.Unix(got, 0).UTC(), sendTime.Unix())
	}
}

// TestNoSecretSendsNoSignature: a signature computed over an empty key
// would look authenticated while proving nothing. Absent is honest.
func TestNoSecretSendsNoSignature(t *testing.T) {
	url, cap := newServer(t, 200, "")
	ch := newLocal(t, Config{Name: "local", URL: url}) // no secret

	if err := ch.Send(context.Background(), testMessage()); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got := cap.headers.Get(SignatureHeader); got != "" {
		t.Errorf("%s = %q with no secret configured; an empty-key MAC looks authenticated but proves nothing",
			SignatureHeader, got)
	}
	if got := cap.headers.Get(TimestampHeader); got != "" {
		t.Errorf("%s = %q with no signature to anchor", TimestampHeader, got)
	}
}

// TestPayloadContract pins the wire format. Receivers — including the
// future sc-component-ims — are written against these names, so a
// rename is a breaking change and should fail here first.
func TestPayloadContract(t *testing.T) {
	url, cap := newServer(t, 200, "")
	ch := newLocal(t, Config{Name: "ims", URL: url, Now: func() time.Time { return fixedNow }})

	if err := ch.Send(context.Background(), testMessage()); err != nil {
		t.Fatalf("Send: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal(cap.body, &got); err != nil {
		t.Fatalf("body is not JSON: %v\n%s", err, cap.body)
	}
	for k, want := range map[string]any{
		"version":  float64(PayloadVersion),
		"id":       "backup.failed:forge-conductor:run-77",
		"source":   "my-backup",
		"kind":     "backup.failed",
		"severity": "error",
		"subject":  "forge-conductor",
		"title":    "Backup failed",
		"body":     "mongodump exited 1",
	} {
		if got[k] != want {
			t.Errorf("payload[%q] = %#v, want %#v", k, got[k], want)
		}
	}
	if _, ok := got["at"]; !ok {
		t.Error("payload has no `at` — a receiver cannot order events")
	}
	if cap.headers.Get("Content-Type") != "application/json" {
		t.Errorf("Content-Type = %q", cap.headers.Get("Content-Type"))
	}
}

// TestEventIDHeaderAllowsDedupeWithoutParsing: a receiver should be able
// to drop a replay before unmarshalling anything.
func TestEventIDHeaderAllowsDedupeWithoutParsing(t *testing.T) {
	url, cap := newServer(t, 200, "")
	ch := newLocal(t, Config{Name: "ims", URL: url})

	if err := ch.Send(context.Background(), testMessage()); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got := cap.headers.Get(EventIDHeader); got != "backup.failed:forge-conductor:run-77" {
		t.Errorf("%s = %q", EventIDHeader, got)
	}
}

// TestSendUsesBrowserUserAgent — same Cloudflare 1010 scar as Telegram.
// A webhook pointed at anything behind Cloudflare (which is most things)
// gets 403'd on the default Go UA.
func TestSendUsesBrowserUserAgent(t *testing.T) {
	url, cap := newServer(t, 200, "")
	ch := newLocal(t, Config{Name: "ims", URL: url})

	if err := ch.Send(context.Background(), testMessage()); err != nil {
		t.Fatalf("Send: %v", err)
	}
	ua := cap.headers.Get("User-Agent")
	if ua != channel.UserAgent {
		t.Errorf("User-Agent = %q, want %q", ua, channel.UserAgent)
	}
	if strings.Contains(ua, "Go-http-client") {
		t.Error("the default Go User-Agent is 403'd by Cloudflare with error 1010")
	}
}

// TestPermanentVsRetryableStatus: a 404 webhook URL must not be retried
// five times; a 429 or 5xx must be.
func TestPermanentVsRetryableStatus(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		permanent bool
	}{
		{"bad request", 400, true},
		{"unauthorized", 401, true},
		{"not found", 404, true},
		{"gone", 410, true},
		{"rate limited", 429, false},
		{"server error", 500, false},
		{"bad gateway", 502, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, _ := newServer(t, tc.status, "nope")
			ch := newLocal(t, Config{Name: "ims", URL: url})
			err := ch.Send(context.Background(), testMessage())
			if err == nil {
				t.Fatalf("status %d returned nil", tc.status)
			}
			if got := channel.IsPermanent(err); got != tc.permanent {
				t.Errorf("status %d: IsPermanent=%v, want %v", tc.status, got, tc.permanent)
			}
			if !strings.Contains(err.Error(), "ims") {
				t.Errorf("error does not name the channel: %v", err)
			}
		})
	}
}

// TestMissingURLIsPermanent: never "degrade gracefully" on a mint/send
// path — that is how a notifier ends up quietly not notifying.
func TestMissingURLIsPermanent(t *testing.T) {
	ch := newLocal(t, Config{Name: "broken"})
	err := ch.Send(context.Background(), testMessage())
	if err == nil {
		t.Fatal("a channel with no URL reported success")
	}
	if !channel.IsPermanent(err) {
		t.Errorf("a missing URL is a config error, not a blip: %v", err)
	}
	if ch.Health(context.Background()) == nil {
		t.Error("Health() passed with no URL — the SPA would show it as fine")
	}
}

// TestHealthDoesNotProbeTheEndpoint: a probe POST would deliver a bogus
// notification to whatever is on the other end, and there is no safe GET
// for a write-only URL. Health must report config validity and claim
// nothing more.
func TestHealthDoesNotProbeTheEndpoint(t *testing.T) {
	url, cap := newServer(t, 500, "should never be called")
	ch := newLocal(t, Config{Name: "ims", URL: url, Secret: "s"})

	if err := ch.Health(context.Background()); err != nil {
		t.Fatalf("Health on a configured channel: %v", err)
	}
	if cap.count != 0 {
		t.Errorf("Health made %d request(s) to the webhook — it would deliver a bogus notification", cap.count)
	}
}

// TestSendTransportErrorIsRetryable keeps the cold-start case (the one a
// 3s timeout once lost real deliveries on) out of the give-up path.
func TestSendTransportErrorIsRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close() // nothing listening

	ch := newLocal(t, Config{Name: "ims", URL: url})
	err := ch.Send(context.Background(), testMessage())
	if err == nil {
		t.Fatal("expected a transport error")
	}
	if channel.IsPermanent(err) {
		t.Errorf("a transport failure must stay retryable: %v", err)
	}
}

// TestSendTimeoutIsGenerous: the 3s → 15s fix. A Lambda→Lambda POST into
// a cold receiver routinely takes longer than a few seconds, and the
// short timeout lost real deliveries.
func TestSendTimeoutIsGenerous(t *testing.T) {
	if channel.SendTimeout < 10*time.Second {
		t.Errorf("SendTimeout = %s; a cold-start receiver needs ~15s (a 3s timeout lost real deliveries)",
			channel.SendTimeout)
	}
}

// TestSendToInternalAddressIsRefused is the send-time half of the SSRF
// guard, exercised through Send with the DEFAULT client — the one
// production uses.
//
// A literal internal IP is already refused at write time, so a channel
// like this cannot be created through the SPA. It can still exist: a
// managed channel from server.yaml does not go through
// ValidateChannelRecord, and a record written before the write-time
// check shipped is still in storage. The send path must refuse it
// anyway, because "the other layer caught it" is not something this
// layer can verify.
func TestSendToInternalAddressIsRefused(t *testing.T) {
	for _, tc := range []struct{ name, url, want string }{
		{"cloud metadata endpoint", "https://169.254.169.254/latest/meta-data/", "link-local"},
		{"loopback", "https://127.0.0.1:9/hook", "loopback"},
		{"private", "https://10.0.0.5:9/hook", "private"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := New(Config{Name: "ims", URL: tc.url}) // default (guarded) client
			err := ch.Send(context.Background(), testMessage())
			if err == nil {
				t.Fatalf("Send to %s succeeded", tc.url)
			}
			if !errors.Is(err, channel.ErrInternalDestination) {
				t.Fatalf("error is not ErrInternalDestination, so the dialler guard is not what stopped it: %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error does not say %q, so an operator cannot tell why: %v", tc.want, err)
			}
			// Permanent, or the queue re-resolves four more times and the
			// guard becomes a race an attacker wins by waiting.
			if !channel.IsPermanent(err) {
				t.Errorf("a refused destination must not be retried: %v", err)
			}
		})
	}
}

// TestSendRefusesAHostnameThatResolvesInternally is THE test for this
// slice: the DNS-rebinding case that write-time validation cannot catch.
//
// `localhost` is a hostname, so events.ValidateWebhookURL accepts it —
// asserted here rather than assumed, because the whole claim is that
// one layer passes this and the other stops it. It then resolves to
// 127.0.0.1, and the dialler sees the resolved address.
//
// A real attack uses a name whose own DNS server answers differently on
// the second lookup. `localhost` is the same shape with no network and
// no timing: a name that is fine to store and internal to dial.
func TestSendRefusesAHostnameThatResolvesInternally(t *testing.T) {
	const raw = "https://localhost:9/hook"

	// Layer 1 passes. If this ever starts failing, the test below stops
	// proving anything about rebinding — it would just be testing a
	// URL that never gets stored.
	if err := events.ValidateWebhookURL(raw); err != nil {
		t.Fatalf("write-time validation refused %q (%v), so this is no longer the rebinding case", raw, err)
	}

	// Layer 2 refuses.
	ch := New(Config{Name: "ims", URL: raw})
	err := ch.Send(context.Background(), testMessage())
	if err == nil {
		t.Fatal("a hostname resolving to loopback was delivered to")
	}
	if !errors.Is(err, channel.ErrInternalDestination) {
		t.Fatalf("refused for some other reason than the destination guard — a connection error here would pass "+
			"this test while leaving rebinding open: %v", err)
	}
	if !channel.IsPermanent(err) {
		t.Errorf("a refused destination must not be retried: %v", err)
	}
}

// TestDefaultClientRefusesLoopback pins the DEFAULT, separately from any
// message-shaped assertion.
//
// Every other test in this file opts out of the guard via newLocal, so
// if New's default quietly became unguarded they would all still pass
// and nothing above would notice. This is the test that notices.
func TestDefaultClientRefusesLoopback(t *testing.T) {
	url, cap := newServer(t, 200, "")
	ch := New(Config{Name: "ims", URL: url}) // default client, loopback httptest

	if err := ch.Send(context.Background(), testMessage()); err == nil {
		t.Fatal("the default client delivered to a loopback address")
	}
	if cap.count != 0 {
		t.Errorf("the request reached the server %d time(s): the guard ran too late to prevent delivery", cap.count)
	}
}
