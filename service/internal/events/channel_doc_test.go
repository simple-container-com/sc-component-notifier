// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package events

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/simple-container-com/sc-component-notifier/service/internal/channel"
)

func testChannelRecord(name, typ string) *ChannelRecord {
	c := &ChannelRecord{Name: name, Type: typ, Enabled: true}
	switch typ {
	case ChannelTypeTelegram:
		c.ChatID = "-1001234567890"
	case ChannelTypeWebhook:
		c.URL = "https://receiver.example.com/hook"
	}
	return c
}

func TestValidateChannelNameRejectsWhatRoutesCannotReference(t *testing.T) {
	if err := ValidateChannelName(""); err == nil {
		t.Error("an empty name was accepted; it is the delivery log's identifier and a route's reference")
	}
	if err := ValidateChannelName(strings.Repeat("a", MaxChannelNameLen+1)); err == nil {
		t.Errorf("a name of %d characters was accepted; the cap is %d", MaxChannelNameLen+1, MaxChannelNameLen)
	}
	if err := ValidateChannelName(strings.Repeat("a", MaxChannelNameLen)); err != nil {
		t.Errorf("a name of exactly the cap (%d) was refused: %v", MaxChannelNameLen, err)
	}
	for _, bad := range []string{"ops telegram", "ops/telegram", "ops\ntelegram", `ops"telegram`, "опс"} {
		if err := ValidateChannelName(bad); err == nil {
			t.Errorf("name %q was accepted; it is rendered into log lines and matched by routes verbatim", bad)
		}
	}
	for _, ok := range []string{"ops", "ops-telegram", "ops_telegram", "ops.telegram.v2", "ops2"} {
		if err := ValidateChannelName(ok); err != nil {
			t.Errorf("name %q was refused: %v", ok, err)
		}
	}
}

// TestValidateChannelNameRefusesTheLegacySuffix: the synthesised
// per-channel rule for a channel named "x" is "x-legacy". A channel
// actually named "x-legacy" would therefore synthesise
// "x-legacy-legacy", while a stored ROUTE named "x-legacy" is already
// refused — two confusing errors instead of one clear one.
func TestValidateChannelNameRefusesTheLegacySuffix(t *testing.T) {
	err := ValidateChannelName("ops" + LegacyRouteSuffix)
	if err == nil {
		t.Fatalf("a channel name ending in %q was accepted", LegacyRouteSuffix)
	}
	if !strings.Contains(err.Error(), LegacyRouteSuffix) {
		t.Errorf("the refusal does not name the reserved suffix: %v", err)
	}
}

func TestValidateChannelRecordChecksTypeSpecificDestinations(t *testing.T) {
	cases := []struct {
		name    string
		rec     *ChannelRecord
		wantErr string
	}{
		{"telegram without a chat id", &ChannelRecord{Name: "ops", Type: ChannelTypeTelegram}, "needs a `chatId`"},
		{"webhook without a url", &ChannelRecord{Name: "ops", Type: ChannelTypeWebhook}, "needs a `url`"},
		{
			"telegram with a url",
			&ChannelRecord{Name: "ops", Type: ChannelTypeTelegram, ChatID: "1", URL: "https://x.example.com"},
			"must not set `url`",
		},
		{
			"webhook with a chat id",
			&ChannelRecord{Name: "ops", Type: ChannelTypeWebhook, URL: "https://x.example.com", ChatID: "1"},
			"must not set `chatId`",
		},
		{"no type", &ChannelRecord{Name: "ops"}, "needs a `type`"},
		{"unknown type", &ChannelRecord{Name: "ops", Type: "email"}, "unknown `type`"},
		{
			"unknown minSeverity",
			&ChannelRecord{Name: "ops", Type: ChannelTypeTelegram, ChatID: "1", MinSeverity: "urgent"},
			"unknown `minSeverity`",
		},
		{
			"empty source entry",
			&ChannelRecord{Name: "ops", Type: ChannelTypeTelegram, ChatID: "1", Sources: []string{"a", ""}},
			"empty entry in `sources`",
		},
		{
			"empty kind entry",
			&ChannelRecord{Name: "ops", Type: ChannelTypeTelegram, ChatID: "1", Kinds: []string{""}},
			"empty entry in `kinds`",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateChannelRecord(tc.rec)
			if err == nil {
				t.Fatalf("accepted %+v", tc.rec)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error %q does not contain %q", err, tc.wantErr)
			}
		})
	}

	// An empty minSeverity is VALID: it means the default (warning),
	// which is what every channel declared without one already uses.
	for _, typ := range []string{ChannelTypeTelegram, ChannelTypeWebhook} {
		if err := ValidateChannelRecord(testChannelRecord("ops", typ)); err != nil {
			t.Errorf("a minimal %s channel was refused: %v", typ, err)
		}
	}
	for _, sev := range []string{channel.SeverityInfo, channel.SeverityWarning, channel.SeverityError, channel.SeverityCritical} {
		rec := testChannelRecord("ops", ChannelTypeTelegram)
		rec.MinSeverity = sev
		if err := ValidateChannelRecord(rec); err != nil {
			t.Errorf("minSeverity %q was refused: %v", sev, err)
		}
	}
}

// TestValidateWebhookURLRefusesInternalTargets is the SSRF gate.
//
// Before the SPA could create channels every webhook URL came from
// server.yaml — operator-authored, reviewed, deploy-gated. A
// SPA-created one is a URL submitted over HTTP to a service running
// inside the operator's own network, and the interesting target is
// 169.254.169.254.
func TestValidateWebhookURLRefusesInternalTargets(t *testing.T) {
	cases := []struct {
		url     string
		wantErr string
	}{
		{"http://receiver.example.com/hook", "must be https"},
		{"https://169.254.169.254/latest/meta-data/", "link-local"},
		{"https://[fe80::1]/hook", "link-local"},
		{"https://127.0.0.1/hook", "loopback"},
		{"https://[::1]/hook", "loopback"},
		{"https://10.0.0.5/hook", "private"},
		{"https://172.16.3.4/hook", "private"},
		{"https://192.168.1.10/hook", "private"},
		{"https://0.0.0.0/hook", "unspecified"},
		{"https://", "no host"},
		{"ftp://receiver.example.com/hook", "must be https"},
	}
	for _, tc := range cases {
		t.Run(tc.url, func(t *testing.T) {
			err := ValidateWebhookURL(tc.url)
			if err == nil {
				t.Fatalf("accepted %q as a webhook destination", tc.url)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error %q does not contain %q", err, tc.wantErr)
			}
		})
	}

	// A public address and a hostname are both accepted. The hostname
	// case is deliberate and it is this layer's limit: a name that
	// resolves to 169.254.169.254 passes here, because at write time
	// there is nothing to inspect but a name. That is rebinding, and it
	// is closed at SEND time by channel's guarded dialler — see
	// TestSendRefusesAHostnameThatResolvesInternally in
	// channel/webhook, which asserts this same acceptance before
	// proving the send path refuses the connection.
	//
	// So this stays an acceptance rather than becoming a refusal. Make
	// it strict here and the send-time test loses the thing it is
	// contrasting against, and a hostname-only receiver — the normal
	// case — stops being configurable.
	for _, ok := range []string{
		"https://receiver.example.com/hook",
		"https://receiver.example.com:8443/hook",
		"https://93.184.216.34/hook",
		"https://metadata.internal.example.com/hook",
	} {
		if err := ValidateWebhookURL(ok); err != nil {
			t.Errorf("refused %q: %v", ok, err)
		}
	}
}

// TestValidateChannelRecordAppliesTheWebhookURLGate: the SSRF check is
// reachable through the record validator the handler calls, not only
// through the URL helper a test can reach directly.
func TestValidateChannelRecordAppliesTheWebhookURLGate(t *testing.T) {
	rec := testChannelRecord("ops", ChannelTypeWebhook)
	rec.URL = "https://169.254.169.254/latest/meta-data/"
	err := ValidateChannelRecord(rec)
	if err == nil {
		t.Fatal("a webhook channel pointing at the metadata endpoint was accepted")
	}
	if !strings.Contains(err.Error(), "link-local") {
		t.Errorf("error %q does not explain that the destination is link-local", err)
	}
	if !strings.Contains(err.Error(), `"ops"`) {
		t.Errorf("error %q does not name the channel", err)
	}
}

func terminalDelivery(id string, at time.Time) *Delivery {
	gaveUp := at
	return &Delivery{
		ID:        id,
		EventID:   "ev-1",
		Channel:   "ops",
		Event:     *testEvent("ev-1", channel.SeverityError),
		Attempts:  MaxDeliveryAttempts,
		LastError: "telegram: 500 from api.telegram.org",
		GiveUpAt:  &gaveUp,
		CreatedAt: at.Add(-time.Hour),
	}
}

// TestRequeueResetsTheAttemptCounter: a row that gave up after five
// attempts must not come back already exhausted, or the retry button
// visibly does nothing — the drain would attempt it once, see
// Attempts >= MaxDeliveryAttempts, and give up again.
func TestRequeueResetsTheAttemptCounter(t *testing.T) {
	at := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	row := terminalDelivery("ev-1|ops", at)
	if err := row.Requeue(at); err != nil {
		t.Fatalf("Requeue: %v", err)
	}
	if row.Attempts != 0 {
		t.Errorf("Attempts = %d after Requeue, want 0 — a re-queued row that is already exhausted is a retry button that does nothing", row.Attempts)
	}
	if row.Done() {
		t.Error("the row is still terminal after Requeue; the drain would never pick it up")
	}
	if row.GiveUpAt != nil || row.Permanent {
		t.Errorf("GiveUpAt=%v Permanent=%v after Requeue; both must be cleared", row.GiveUpAt, row.Permanent)
	}
	if row.LastTriedAt != nil {
		t.Errorf("LastTriedAt = %v after Requeue, want nil", row.LastTriedAt)
	}
	if row.RequeuedAt == nil || !row.RequeuedAt.Equal(at) {
		t.Errorf("RequeuedAt = %v, want %v — without it a re-queued row is indistinguishable from one never tried", row.RequeuedAt, at)
	}
	// Kept deliberately: it is WHY the operator pressed retry, and
	// clearing it leaves the row looking untried until the next drain.
	if row.LastError == "" {
		t.Error("LastError was cleared by Requeue; it is the reason the operator pressed retry")
	}
}

// TestRequeueRefusesADeliveredRow: "retry" on a delivered row means
// "send this alert again", and a second copy of an alert that already
// arrived is the 2026-09-19 incident re-entered through the UI.
func TestRequeueRefusesADeliveredRow(t *testing.T) {
	at := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	row := terminalDelivery("ev-1|ops", at)
	row.GiveUpAt = nil
	delivered := at.Add(-time.Minute)
	row.DeliveredAt = &delivered

	err := row.Requeue(at)
	if err == nil {
		t.Fatal("Requeue accepted a delivered row; that re-sends an alert that already arrived")
	}
	if !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("error %q does not say the re-send would duplicate the alert", err)
	}
	if row.DeliveredAt == nil || row.Attempts == 0 {
		t.Error("a refused Requeue mutated the row; a rejected retry must leave the delivery untouched")
	}
}

// TestRequeueRefusesAPendingRow: resetting the counter of a row
// mid-chain is how one notification becomes an unbounded number of
// them, and the next drain picks a pending row up anyway.
func TestRequeueRefusesAPendingRow(t *testing.T) {
	at := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	row := terminalDelivery("ev-1|ops", at)
	row.GiveUpAt = nil
	row.Attempts = 2

	err := row.Requeue(at)
	if err == nil {
		t.Fatal("Requeue accepted a pending row")
	}
	if !strings.Contains(err.Error(), "still pending") {
		t.Errorf("error %q does not say the row is still pending", err)
	}
	if row.Attempts != 2 {
		t.Errorf("Attempts = %d after a refused Requeue, want the original 2", row.Attempts)
	}
}

// TestRequeueDeliveryMovesTheRowBackToPending is the store half: the
// row must leave done/ and appear in ListDue, or the retry is recorded
// and never acted on.
func TestRequeueDeliveryMovesTheRowBackToPending(t *testing.T) {
	ctx := context.Background()
	st := newTestStore()
	at := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	row := terminalDelivery("ev-1|ops", at)
	if err := st.PutDelivery(ctx, row); err != nil {
		t.Fatalf("PutDelivery: %v", err)
	}

	due, err := st.ListDue(ctx, at, 10)
	if err != nil {
		t.Fatalf("ListDue: %v", err)
	}
	if len(due) != 0 {
		t.Fatalf("a terminal row is due before any retry: %d rows", len(due))
	}

	if err := row.Requeue(at); err != nil {
		t.Fatalf("Requeue: %v", err)
	}
	if err := st.RequeueDelivery(ctx, row); err != nil {
		t.Fatalf("RequeueDelivery: %v", err)
	}

	due, err = st.ListDue(ctx, at, 10)
	if err != nil {
		t.Fatalf("ListDue: %v", err)
	}
	if len(due) != 1 || due[0].ID != row.ID {
		t.Fatalf("after RequeueDelivery the row is not due: %+v", due)
	}

	// And exactly ONCE in the SPA's list: the row was written to
	// pending/ before done/ was deleted, so a listing that merged the
	// prefixes naively would show it twice.
	all, err := st.ListDeliveries(ctx, 0)
	if err != nil {
		t.Fatalf("ListDeliveries: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("ListDeliveries returned %d rows for one delivery: %+v", len(all), all)
	}
	if all[0].RequeuedAt == nil {
		t.Error("ListDeliveries returned the stale terminal copy, not the re-queued one")
	}
}

// TestRequeueDeliveryRefusesATerminalRow: the store relocates, the
// model resets. A Done() row written into pending/ is one the drain
// skips forever while the SPA shows it queued.
func TestRequeueDeliveryRefusesATerminalRow(t *testing.T) {
	ctx := context.Background()
	st := newTestStore()
	at := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	row := terminalDelivery("ev-1|ops", at)

	err := st.RequeueDelivery(ctx, row)
	if err == nil {
		t.Fatal("RequeueDelivery stored a terminal row as pending")
	}
	if !strings.Contains(err.Error(), "Requeue") {
		t.Errorf("error %q does not point at the model method that resets the row", err)
	}
}

// TestListDeliveriesDedupesACrashedTransition.
//
// PutDelivery writes done/ then best-effort-deletes pending/; a crash
// between the two leaves BOTH copies, which is the deliberate
// trade-off (a duplicate listing beats a lost row). The SPA must still
// render one row per delivery, and it must be the newer copy.
func TestListDeliveriesDedupesACrashedTransition(t *testing.T) {
	ctx := context.Background()
	st := newTestStore()
	at := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	// Simulate the crash: write the pending copy, then the terminal
	// one, without the cleanup delete.
	pending := terminalDelivery("ev-1|ops", at)
	pending.GiveUpAt = nil
	pending.Attempts = 1
	if err := st.putJSON(ctx, st.pendingKey(pending.ID), pending); err != nil {
		t.Fatalf("putJSON pending: %v", err)
	}
	done := terminalDelivery("ev-1|ops", at)
	if err := st.putJSON(ctx, st.doneKey(done.ID), done); err != nil {
		t.Fatalf("putJSON done: %v", err)
	}

	rows, err := st.ListDeliveries(ctx, 0)
	if err != nil {
		t.Fatalf("ListDeliveries: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("ListDeliveries returned %d rows for one delivery; the SPA would show it twice: %+v", len(rows), rows)
	}
	// The terminal copy is the newer one: done/ is written first on a
	// give-up, so its presence means that transition was in flight.
	if !rows[0].Done() {
		t.Error("ListDeliveries preferred the stale pending copy; the SPA would show a given-up alert as still queued")
	}

	// And the other direction: a crashed REQUEUE wrote pending/ first,
	// so the pending copy with RequeuedAt set is the newer one.
	requeued := terminalDelivery("ev-2|ops", at)
	if err := st.putJSON(ctx, st.doneKey(requeued.ID), requeued); err != nil {
		t.Fatalf("putJSON done: %v", err)
	}
	fresh := terminalDelivery("ev-2|ops", at)
	if err := fresh.Requeue(at); err != nil {
		t.Fatalf("Requeue: %v", err)
	}
	if err := st.putJSON(ctx, st.pendingKey(fresh.ID), fresh); err != nil {
		t.Fatalf("putJSON pending: %v", err)
	}

	rows, err = st.ListDeliveries(ctx, 0)
	if err != nil {
		t.Fatalf("ListDeliveries: %v", err)
	}
	var found *Delivery
	for _, r := range rows {
		if r.ID == fresh.ID {
			if found != nil {
				t.Fatalf("delivery %s listed twice", fresh.ID)
			}
			found = r
		}
	}
	if found == nil {
		t.Fatalf("delivery %s missing from the listing", fresh.ID)
	}
	if found.RequeuedAt == nil {
		t.Error("ListDeliveries preferred the stale terminal copy of a re-queued row; the retry would look as though it never happened")
	}
}

// TestListDeliveriesOrderIsStable: two rows created in the same instant
// (one event fanned out to two channels) must not swap places between
// page loads.
func TestListDeliveriesOrderIsStable(t *testing.T) {
	ctx := context.Background()
	st := newTestStore()
	at := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	for _, id := range []string{"ev-1|zulu", "ev-1|alpha", "ev-1|mike"} {
		row := terminalDelivery(id, at)
		row.CreatedAt = at
		if err := st.PutDelivery(ctx, row); err != nil {
			t.Fatalf("PutDelivery %s: %v", id, err)
		}
	}
	var first []string
	for i := 0; i < 5; i++ {
		rows, err := st.ListDeliveries(ctx, 0)
		if err != nil {
			t.Fatalf("ListDeliveries: %v", err)
		}
		got := make([]string, 0, len(rows))
		for _, r := range rows {
			got = append(got, r.ID)
		}
		if i == 0 {
			first = got
			continue
		}
		if strings.Join(got, ",") != strings.Join(first, ",") {
			t.Fatalf("listing order changed between reads: %v then %v", first, got)
		}
	}
}
