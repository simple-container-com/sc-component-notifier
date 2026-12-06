// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/simple-container-com/sc-component-notifier/service/internal/channel"
	"github.com/simple-container-com/sc-component-notifier/service/internal/events"
	"github.com/simple-container-com/sc-component-notifier/service/internal/storage"
)

// deliveryStub is the narrow DeliveryStore the handlers declare.
//
// Requeues are RECORDED rather than only applied: every state guard
// below is "refused AND did not relocate the row", and a row that was
// moved back to pending after a refusal is a duplicate alert on the next
// drain — the one failure the delivery package is shaped around.
type deliveryStub struct {
	rows []*events.Delivery

	listErr    error
	getErr     error
	requeueErr error

	// listLimits records what each list call was asked for, which is how
	// a test can tell "the handler filtered the full list" from "the
	// handler filtered the most recent N".
	listLimits []int
	requeued   []*events.Delivery
}

func (s *deliveryStub) ListDeliveries(_ context.Context, limit int) ([]*events.Delivery, error) {
	s.listLimits = append(s.listLimits, limit)
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.rows, nil
}

func (s *deliveryStub) GetDelivery(_ context.Context, id string) (*events.Delivery, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	for _, row := range s.rows {
		if row.ID == id {
			cp := *row
			return &cp, nil
		}
	}
	return nil, storage.ErrNotFound
}

func (s *deliveryStub) RequeueDelivery(_ context.Context, d *events.Delivery) error {
	if s.requeueErr != nil {
		return s.requeueErr
	}
	s.requeued = append(s.requeued, d)
	return nil
}

func deliveriesRouter(s *deliveryStub) http.Handler {
	at := func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC) }
	r := chi.NewRouter()
	r.Group(func(r chi.Router) {
		r.Use(JWTMiddleware([]byte(testKey)))
		r.Get("/api/v1/deliveries", DeliveriesList(s))
		r.Post("/api/v1/deliveries/retry", DeliveryRetry(s, at))
	})
	return r
}

// delivery builds a row in one of the three states the SPA switches on.
func delivery(id, chName, state string) *events.Delivery {
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	tried := created.Add(time.Minute)
	d := &events.Delivery{
		ID:      id,
		EventID: strings.SplitN(id, "|", 2)[0],
		Channel: chName,
		Event: events.Event{
			ID: strings.SplitN(id, "|", 2)[0], Source: "my-backup", Kind: events.KindBackupFailed,
			Severity: channel.SeverityError, Subject: "forge-conductor", Title: "backup failed",
		},
		CreatedAt: created,
	}
	switch state {
	case DeliveryStatusDelivered:
		at := tried
		d.Attempts, d.LastTriedAt, d.DeliveredAt = 1, &tried, &at
	case DeliveryStatusGaveUp:
		at := tried
		d.Attempts, d.LastTriedAt, d.GiveUpAt = events.MaxDeliveryAttempts, &tried, &at
		d.LastError = "telegram sendMessage: 500 internal error"
	case DeliveryStatusPending:
		d.Attempts = 1
		d.LastTriedAt = &tried
		d.LastError = "telegram sendMessage: i/o timeout"
	default:
		panic("unknown state " + state)
	}
	return d
}

func decodeDeliveries(t *testing.T, body []byte) DeliveriesResponse {
	t.Helper()
	var resp DeliveriesResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}
	return resp
}

// Trap 19 for the delivery log — the §5.4 row for these two routes.
//
// The log carries every alert the notifier has handled: the failing
// stacks, the services, the titles. That is the operator's incident
// history, and a publisher's `event` token must not read it. Retry is
// worse still: a non-operator that could re-queue rows could replay
// alerts at will.
func TestDeliveryEndpointsRequireAnOperatorToken(t *testing.T) {
	type req struct {
		method, path string
		body         []byte
	}
	calls := []req{
		{"GET", "/api/v1/deliveries", nil},
		{"POST", "/api/v1/deliveries/retry", mustJSON(t, DeliveryRetryRequest{ID: "evt-1|ops-telegram"})},
	}

	for _, c := range calls {
		s := &deliveryStub{rows: []*events.Delivery{delivery("evt-1|ops-telegram", "ops-telegram", DeliveryStatusGaveUp)}}
		h := deliveriesRouter(s)

		if rr := call(h, c.method, c.path, "", c.body); rr.Code != http.StatusUnauthorized {
			t.Errorf("%s %s unauthenticated: %d, want 401", c.method, c.path, rr.Code)
		}
		for _, op := range []string{"event", "register", "deregister", "scheduler"} {
			rr := call(h, c.method, c.path, tokenFor(t, op, "some--stack"), c.body)
			if rr.Code != http.StatusForbidden {
				t.Errorf("%s %s with a valid %q token: %d, want 403 — the delivery log is the operator's incident history, and retry is an alert replay",
					c.method, c.path, op, rr.Code)
			}
		}
		if rr := call(h, c.method, c.path, tokenFor(t, "operator", ""), c.body); rr.Code != http.StatusOK {
			t.Errorf("%s %s as operator: %d %s", c.method, c.path, rr.Code, rr.Body.String())
		}
		if len(s.requeued) > 1 {
			t.Errorf("%s %s: %d rows re-queued, want at most the operator's one — a refused retry must not reach the store",
				c.method, c.path, len(s.requeued))
		}
	}
}

// Status is computed on the SERVER, from the timestamps, and Retryable
// is the server's verdict on the button. Deriving either in TypeScript
// is how the two ends disagree about whether an alert got out.
func TestDeliveriesListComputesStatusAndRetryable(t *testing.T) {
	s := &deliveryStub{rows: []*events.Delivery{
		delivery("evt-1|ops-telegram", "ops-telegram", DeliveryStatusDelivered),
		delivery("evt-2|ops-telegram", "ops-telegram", DeliveryStatusGaveUp),
		delivery("evt-3|ops-telegram", "ops-telegram", DeliveryStatusPending),
	}}
	rr := call(deliveriesRouter(s), "GET", "/api/v1/deliveries", tokenFor(t, "operator", ""), nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	resp := decodeDeliveries(t, rr.Body.Bytes())
	if len(resp.Deliveries) != 3 {
		t.Fatalf("got %d rows, want 3", len(resp.Deliveries))
	}

	want := []struct {
		status    string
		retryable bool
	}{
		{DeliveryStatusDelivered, false},
		{DeliveryStatusGaveUp, true},
		{DeliveryStatusPending, false},
	}
	for i, w := range want {
		got := resp.Deliveries[i]
		if got.Status != w.status {
			t.Errorf("row %d status = %q, want %q", i, got.Status, w.status)
		}
		if got.Retryable != w.retryable {
			// A pending row is the trap: offering retry on one invites an
			// operator to re-queue a row the next drain was going to
			// attempt anyway.
			t.Errorf("row %d (%s) retryable = %v, want %v", i, got.Status, got.Retryable, w.retryable)
		}
	}
	if resp.Deliveries[0].MaxAttempts != events.MaxDeliveryAttempts {
		t.Errorf("maxAttempts = %d, want %d — \"attempts: 5\" means nothing without the cap beside it",
			resp.Deliveries[0].MaxAttempts, events.MaxDeliveryAttempts)
	}
	// Kept, not tidied away: it is why an operator is looking at the row.
	if resp.Deliveries[1].LastError == "" {
		t.Error("a given-up row renders no lastError")
	}
}

// The filters run over the FULL list, before the limit. Otherwise "show
// me the given-up rows" means "the given-up rows among the most recent
// 100", which on a healthy notifier is none of them — the page would
// say nothing failed while rows sat failed in the store.
func TestDeliveriesListFiltersBeforeTheLimit(t *testing.T) {
	var rows []*events.Delivery
	// 150 delivered rows in front of the one that failed, so a
	// filter-after-limit implementation at the default limit of 100
	// cannot reach it.
	for i := 0; i < 150; i++ {
		rows = append(rows, delivery("evt-ok-"+strconv.Itoa(i)+"|ops-telegram", "ops-telegram", DeliveryStatusDelivered))
	}
	rows = append(rows, delivery("evt-bad|webhook", "webhook", DeliveryStatusGaveUp))
	s := &deliveryStub{rows: rows}

	rr := call(deliveriesRouter(s), "GET", "/api/v1/deliveries?status=gave-up", tokenFor(t, "operator", ""), nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	resp := decodeDeliveries(t, rr.Body.Bytes())
	if len(resp.Deliveries) != 1 || resp.Deliveries[0].ID != "evt-bad|webhook" {
		t.Fatalf("got %d rows (%+v), want the one given-up row past the limit's worth of delivered ones",
			len(resp.Deliveries), resp.Deliveries)
	}
	// The store must be asked for everything: a truncating read would
	// make the filter above unreachable however the handler is written.
	for _, lim := range s.listLimits {
		if lim != 0 {
			t.Errorf("the store was asked for limit %d, want 0 (unlimited) so the filters see every row", lim)
		}
	}
}

func TestDeliveriesListFilters(t *testing.T) {
	rows := []*events.Delivery{
		delivery("evt-1|ops-telegram", "ops-telegram", DeliveryStatusDelivered),
		delivery("evt-2|webhook", "webhook", DeliveryStatusGaveUp),
		delivery("evt-3|ops-telegram", "ops-telegram", DeliveryStatusPending),
	}
	rows[2].Event.Source = "other-stack"
	op := tokenFor(t, "operator", "")

	for _, tc := range []struct {
		query   string
		wantIDs []string
	}{
		{"", []string{"evt-1|ops-telegram", "evt-2|webhook", "evt-3|ops-telegram"}},
		{"?status=delivered", []string{"evt-1|ops-telegram"}},
		{"?status=pending", []string{"evt-3|ops-telegram"}},
		{"?channel=webhook", []string{"evt-2|webhook"}},
		{"?source=other-stack", []string{"evt-3|ops-telegram"}},
		{"?source=my-backup&status=gave-up", []string{"evt-2|webhook"}},
		// Both filters must hold: an AND that behaved as an OR would
		// show rows the operator explicitly narrowed away.
		{"?channel=webhook&status=delivered", nil},
	} {
		rr := call(deliveriesRouter(&deliveryStub{rows: rows}), "GET", "/api/v1/deliveries"+tc.query, op, nil)
		if rr.Code != http.StatusOK {
			t.Errorf("%q: %d %s", tc.query, rr.Code, rr.Body.String())
			continue
		}
		resp := decodeDeliveries(t, rr.Body.Bytes())
		if len(resp.Deliveries) != len(tc.wantIDs) {
			t.Errorf("%q: got %d rows, want %d", tc.query, len(resp.Deliveries), len(tc.wantIDs))
			continue
		}
		for i, id := range tc.wantIDs {
			if resp.Deliveries[i].ID != id {
				t.Errorf("%q: row %d = %q, want %q", tc.query, i, resp.Deliveries[i].ID, id)
			}
		}
		if resp.Count != len(tc.wantIDs) {
			t.Errorf("%q: count = %d, want %d", tc.query, resp.Count, len(tc.wantIDs))
		}
	}
}

// An unknown status is REJECTED, not ignored. A typo'd filter that
// silently matched everything would read as "nothing was given up",
// which is the opposite of what the operator asked.
func TestDeliveriesListRejectsAnUnknownStatus(t *testing.T) {
	op := tokenFor(t, "operator", "")
	for _, status := range []string{"failed", "gaveup", "GAVE-UP", "ok", "retrying"} {
		s := &deliveryStub{rows: []*events.Delivery{delivery("evt-1|c", "c", DeliveryStatusGaveUp)}}
		rr := call(deliveriesRouter(s), "GET", "/api/v1/deliveries?status="+status, op, nil)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("status %q: %d, want 400", status, rr.Code)
			continue
		}
		msg := errorBody(t, rr.Body.Bytes())
		for _, want := range []string{DeliveryStatusDelivered, DeliveryStatusGaveUp, DeliveryStatusPending} {
			if !strings.Contains(msg, want) {
				t.Errorf("status %q: error = %q, want it to list the accepted value %q", status, msg, want)
			}
		}
	}
}

func TestDeliveriesListLimit(t *testing.T) {
	var rows []*events.Delivery
	for i := 0; i < MaxDeliveryLimit+50; i++ {
		rows = append(rows, delivery("evt-"+strconv.Itoa(i)+"|c", "c", DeliveryStatusDelivered))
	}
	op := tokenFor(t, "operator", "")

	t.Run("default", func(t *testing.T) {
		rr := call(deliveriesRouter(&deliveryStub{rows: rows}), "GET", "/api/v1/deliveries", op, nil)
		resp := decodeDeliveries(t, rr.Body.Bytes())
		if resp.Limit != DefaultDeliveryLimit || len(resp.Deliveries) != DefaultDeliveryLimit {
			t.Errorf("limit = %d with %d rows, want the default %d", resp.Limit, len(resp.Deliveries), DefaultDeliveryLimit)
		}
	})

	t.Run("capped and echoed", func(t *testing.T) {
		rr := call(deliveriesRouter(&deliveryStub{rows: rows}), "GET", "/api/v1/deliveries?limit=10000", op, nil)
		resp := decodeDeliveries(t, rr.Body.Bytes())
		if resp.Limit != MaxDeliveryLimit {
			// Echoed so a SPA that asked for 10000 can tell it was capped
			// rather than concluding there are only this many rows in
			// history.
			t.Errorf("limit = %d, want the cap %d echoed back", resp.Limit, MaxDeliveryLimit)
		}
		if len(resp.Deliveries) != MaxDeliveryLimit {
			t.Errorf("got %d rows, want the cap %d", len(resp.Deliveries), MaxDeliveryLimit)
		}
	})

	t.Run("honoured below the cap", func(t *testing.T) {
		rr := call(deliveriesRouter(&deliveryStub{rows: rows}), "GET", "/api/v1/deliveries?limit=7", op, nil)
		resp := decodeDeliveries(t, rr.Body.Bytes())
		if resp.Limit != 7 || len(resp.Deliveries) != 7 {
			t.Errorf("limit = %d with %d rows, want 7", resp.Limit, len(resp.Deliveries))
		}
	})

	t.Run("rejected when not a positive integer", func(t *testing.T) {
		for _, raw := range []string{"0", "-1", "ten", "1.5", "1e3"} {
			rr := call(deliveriesRouter(&deliveryStub{rows: rows}), "GET", "/api/v1/deliveries?limit="+raw, op, nil)
			if rr.Code != http.StatusBadRequest {
				t.Errorf("limit %q: %d, want 400", raw, rr.Code)
			}
		}
	})
}

// An empty log renders as `[]`, not `null` — and an empty log is the
// normal state of a healthy notifier, so this is the page an operator
// sees most often.
func TestDeliveriesListNormalisesAnEmptyLog(t *testing.T) {
	rr := call(deliveriesRouter(&deliveryStub{}), "GET", "/api/v1/deliveries", tokenFor(t, "operator", ""), nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	if body := rr.Body.String(); strings.Contains(body, "null") {
		t.Errorf("body = %s, want an empty array rather than null", body)
	}
}

// Retry re-queues a given-up row: the terminal fields are cleared, the
// attempt counter is reset, RequeuedAt is stamped, and LastError is
// KEPT.
func TestDeliveryRetryRequeuesAGivenUpRow(t *testing.T) {
	row := delivery("evt-1|ops-telegram", "ops-telegram", DeliveryStatusGaveUp)
	row.Permanent = true
	s := &deliveryStub{rows: []*events.Delivery{row}}

	rr := call(deliveriesRouter(s), "POST", "/api/v1/deliveries/retry", tokenFor(t, "operator", ""),
		mustJSON(t, DeliveryRetryRequest{ID: row.ID}))
	if rr.Code != http.StatusOK {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	if len(s.requeued) != 1 {
		t.Fatalf("%d rows re-queued, want 1", len(s.requeued))
	}
	got := s.requeued[0]
	if got.GiveUpAt != nil || got.Permanent {
		t.Errorf("re-queued row still terminal: giveUpAt=%v permanent=%v — the drain's due filter would skip it, and the button would do nothing",
			got.GiveUpAt, got.Permanent)
	}
	if got.Attempts != 0 {
		t.Errorf("attempts = %d, want 0; a row at the cap gets no further attempt", got.Attempts)
	}
	if got.RequeuedAt == nil {
		t.Error("requeuedAt is nil; without it a re-queued row is indistinguishable from one never tried, and \"did somebody already press retry\" is the first question asked when an alert arrives twice")
	}
	if got.LastError == "" {
		t.Error("lastError was cleared; it is why the operator pressed retry, and the next drain has not run yet")
	}

	// The response renders the row in its NEW state, so the SPA does not
	// need a reload to stop offering the button.
	var view DeliveryView
	if err := json.Unmarshal(rr.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view.Status != DeliveryStatusPending || view.Retryable {
		t.Errorf("response = %+v, want the row rendered as pending and no longer retryable", view)
	}
}

// 409, not 400: the row's STATE refuses this, not its shape. A 400 would
// tell the SPA the request was malformed and send the operator looking
// at the id.
func TestDeliveryRetryStateRefusalIs409(t *testing.T) {
	op := tokenFor(t, "operator", "")

	for _, tc := range []struct {
		name, state, want string
	}{
		{"delivered", DeliveryStatusDelivered, "would duplicate an alert that already arrived"},
		{"pending", DeliveryStatusPending, "will be retried by the next scheduled drain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := delivery("evt-1|ops-telegram", "ops-telegram", tc.state)
			s := &deliveryStub{rows: []*events.Delivery{row}}
			rr := call(deliveriesRouter(s), "POST", "/api/v1/deliveries/retry", op,
				mustJSON(t, DeliveryRetryRequest{ID: row.ID}))
			if rr.Code != http.StatusConflict {
				t.Fatalf("%d, want 409", rr.Code)
			}
			if msg := errorBody(t, rr.Body.Bytes()); !strings.Contains(msg, tc.want) {
				t.Errorf("error = %q, want it to say why re-queueing this row would be wrong (%q)", msg, tc.want)
			}
			if len(s.requeued) != 0 {
				t.Error("a refused retry relocated the row anyway; the next drain would send it")
			}
		})
	}
}

// The id travels in the BODY, and this is why: a delivery id is
// "<eventID>|<channel>" where the event id is publisher-supplied and
// free-form. A slash in a path parameter is a different route, so
// /deliveries/{id}/retry would 404 on exactly the rows a careless
// publisher produced — and only in production, where the ids come from
// other components.
func TestDeliveryRetryIDWithASlashRoundTrips(t *testing.T) {
	row := delivery("backup.failed:acme/prod:run-7|ops-telegram", "ops-telegram", DeliveryStatusGaveUp)
	s := &deliveryStub{rows: []*events.Delivery{row}}

	rr := call(deliveriesRouter(s), "POST", "/api/v1/deliveries/retry", tokenFor(t, "operator", ""),
		mustJSON(t, DeliveryRetryRequest{ID: row.ID}))
	if rr.Code != http.StatusOK {
		t.Fatalf("%d %s — an id containing a slash must reach the handler intact", rr.Code, rr.Body.String())
	}
	if len(s.requeued) != 1 || s.requeued[0].ID != row.ID {
		t.Fatalf("re-queued %+v, want the row named verbatim", s.requeued)
	}
}

func TestDeliveryRetryBadRequests(t *testing.T) {
	op := tokenFor(t, "operator", "")
	row := delivery("evt-1|ops-telegram", "ops-telegram", DeliveryStatusGaveUp)

	t.Run("missing id", func(t *testing.T) {
		s := &deliveryStub{rows: []*events.Delivery{row}}
		rr := call(deliveriesRouter(s), "POST", "/api/v1/deliveries/retry", op, []byte(`{}`))
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("%d, want 400", rr.Code)
		}
		if msg := errorBody(t, rr.Body.Bytes()); !strings.Contains(msg, "`id` is required") {
			t.Errorf("error = %q, want it to name the missing field", msg)
		}
		if len(s.requeued) != 0 {
			t.Error("a request with no id reached the store")
		}
	})

	t.Run("malformed body", func(t *testing.T) {
		s := &deliveryStub{rows: []*events.Delivery{row}}
		if rr := call(deliveriesRouter(s), "POST", "/api/v1/deliveries/retry", op, []byte(`{"id":`)); rr.Code != http.StatusBadRequest {
			t.Errorf("%d, want 400", rr.Code)
		}
		if len(s.requeued) != 0 {
			t.Error("a malformed body reached the store")
		}
	})

	t.Run("unknown id", func(t *testing.T) {
		s := &deliveryStub{rows: []*events.Delivery{row}}
		rr := call(deliveriesRouter(s), "POST", "/api/v1/deliveries/retry", op,
			mustJSON(t, DeliveryRetryRequest{ID: "evt-ghost|ops-telegram"}))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("%d, want 404", rr.Code)
		}
		if msg := errorBody(t, rr.Body.Bytes()); !strings.Contains(msg, "evt-ghost") {
			t.Errorf("error = %q, want it to echo the id that was not found", msg)
		}
	})
}

// A store failure is a 500 whose body does not carry the store's own
// error text.
func TestDeliveryStoreFailuresAre500(t *testing.T) {
	op := tokenFor(t, "operator", "")
	boom := errors.New("s3: AccessDenied on arn:aws:s3:::notifier-internal-bucket")
	row := delivery("evt-1|ops-telegram", "ops-telegram", DeliveryStatusGaveUp)

	for _, tc := range []struct {
		name         string
		apply        func(*deliveryStub)
		method, path string
		body         []byte
	}{
		{
			name:   "list",
			apply:  func(s *deliveryStub) { s.listErr = boom },
			method: "GET", path: "/api/v1/deliveries",
		},
		{
			name:   "retry read",
			apply:  func(s *deliveryStub) { s.getErr = boom },
			method: "POST", path: "/api/v1/deliveries/retry",
			body: mustJSON(t, DeliveryRetryRequest{ID: row.ID}),
		},
		{
			name:   "retry write",
			apply:  func(s *deliveryStub) { s.requeueErr = boom },
			method: "POST", path: "/api/v1/deliveries/retry",
			body: mustJSON(t, DeliveryRetryRequest{ID: row.ID}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &deliveryStub{rows: []*events.Delivery{delivery(row.ID, row.Channel, DeliveryStatusGaveUp)}}
			tc.apply(s)
			rr := call(deliveriesRouter(s), tc.method, tc.path, op, tc.body)
			if rr.Code != http.StatusInternalServerError {
				t.Fatalf("%d, want 500 (%s)", rr.Code, rr.Body.String())
			}
			if strings.Contains(rr.Body.String(), "notifier-internal-bucket") {
				t.Errorf("body = %q, want the store's error kept out of the response", rr.Body.String())
			}
		})
	}
}

// The projection carries what a table row shows and nothing more. In
// particular it must not grow a field that renders a channel credential
// or the whole denormalised event — the row holds both.
func TestDeliveryViewProjectsOnlyWhatTheTableShows(t *testing.T) {
	row := delivery("evt-1|ops-telegram", "ops-telegram", DeliveryStatusGaveUp)
	row.Event.Labels = map[string]string{"internal-bucket": "notifier-internal-bucket"}
	s := &deliveryStub{rows: []*events.Delivery{row}}

	rr := call(deliveriesRouter(s), "GET", "/api/v1/deliveries", tokenFor(t, "operator", ""), nil)
	body := rr.Body.String()
	if strings.Contains(body, "credential") {
		t.Errorf("body mentions a credential: %s", body)
	}
	// Labels are publisher-supplied and unbounded; the table does not
	// render them, so shipping them to the browser is payload for
	// nothing. A deliberate projection boundary rather than a leak.
	if strings.Contains(body, "notifier-internal-bucket") {
		t.Errorf("body carries the denormalised event's labels: %s", body)
	}

	resp := decodeDeliveries(t, rr.Body.Bytes())
	v := resp.Deliveries[0]
	if v.Severity != channel.SeverityError || v.Source != "my-backup" || v.Title != "backup failed" {
		t.Errorf("view = %+v, want the event fields a table row shows", v)
	}
}
