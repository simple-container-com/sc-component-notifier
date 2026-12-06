// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/simple-container-com/sc-component-notifier/service/internal/events"
	"github.com/simple-container-com/sc-component-notifier/service/internal/storage"
)

// DeliveryStore is the subset of events.Store the delivery handlers
// need.
type DeliveryStore interface {
	ListDeliveries(ctx context.Context, limit int) ([]*events.Delivery, error)
	GetDelivery(ctx context.Context, id string) (*events.Delivery, error)
	RequeueDelivery(ctx context.Context, d *events.Delivery) error
}

// Delivery-list paging bounds.
//
// The store reads every row under both prefixes and sorts in memory, so
// the limit is a cost control as much as a UI one: an unbounded limit
// on a notifier with months of history is a page load that reads the
// whole bucket.
const (
	DefaultDeliveryLimit = 100
	MaxDeliveryLimit     = 500
)

// DeliveryView is one row as the SPA renders it.
//
// A projection rather than events.Delivery itself, because the stored
// row carries the whole denormalised event and the SPA needs the few
// fields a table shows. Status is computed HERE rather than inferred in
// TypeScript from three nullable timestamps: "delivered / failed /
// pending" is the one thing this page exists to say, and deriving it
// twice is how the two ends disagree about whether an alert got out.
type DeliveryView struct {
	ID      string `json:"id"`
	EventID string `json:"eventId"`
	Channel string `json:"channel"`

	// Status is one of "delivered", "gave-up" or "pending".
	Status string `json:"status"`

	Severity string `json:"severity"`
	Source   string `json:"source,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Subject  string `json:"subject,omitempty"`
	Title    string `json:"title,omitempty"`

	Attempts    int        `json:"attempts"`
	MaxAttempts int        `json:"maxAttempts"`
	LastError   string     `json:"lastError,omitempty"`
	LastTriedAt *time.Time `json:"lastTriedAt,omitempty"`
	DeliveredAt *time.Time `json:"deliveredAt,omitempty"`
	GiveUpAt    *time.Time `json:"giveUpAt,omitempty"`
	RequeuedAt  *time.Time `json:"requeuedAt,omitempty"`
	Permanent   bool       `json:"permanent,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`

	// Retryable is the server's verdict on whether the retry button
	// applies to this row, so the SPA does not re-implement the rule
	// and offer a button the API refuses.
	Retryable bool `json:"retryable"`
}

// Delivery status values, as the SPA switches on them.
const (
	DeliveryStatusDelivered = "delivered"
	DeliveryStatusGaveUp    = "gave-up"
	DeliveryStatusPending   = "pending"
)

func viewDelivery(d *events.Delivery) DeliveryView {
	v := DeliveryView{
		ID:          d.ID,
		EventID:     d.EventID,
		Channel:     d.Channel,
		Severity:    d.Event.Severity,
		Source:      d.Event.Source,
		Kind:        d.Event.Kind,
		Subject:     d.Event.Subject,
		Title:       d.Event.Title,
		Attempts:    d.Attempts,
		MaxAttempts: events.MaxDeliveryAttempts,
		LastError:   d.LastError,
		LastTriedAt: d.LastTriedAt,
		DeliveredAt: d.DeliveredAt,
		GiveUpAt:    d.GiveUpAt,
		RequeuedAt:  d.RequeuedAt,
		Permanent:   d.Permanent,
		CreatedAt:   d.CreatedAt,
	}
	switch {
	case d.DeliveredAt != nil:
		v.Status = DeliveryStatusDelivered
	case d.GiveUpAt != nil:
		v.Status = DeliveryStatusGaveUp
		// Only a given-up row is retryable, and that is the same
		// predicate Delivery.Requeue enforces — see its comment on why
		// a delivered row is refused and a pending one is pointless.
		v.Retryable = true
	default:
		v.Status = DeliveryStatusPending
	}
	return v
}

// DeliveriesResponse is the delivery log page.
type DeliveriesResponse struct {
	Deliveries []DeliveryView `json:"deliveries"`
	Count      int            `json:"count"`

	// Limit echoes the effective limit, so a SPA that asked for 10000
	// can tell it was capped rather than concluding there are only
	// MaxDeliveryLimit rows in history.
	Limit int `json:"limit"`
}

// DeliveriesList returns the handler for GET /api/v1/deliveries.
//
// Filtering by status, channel and source is done HERE rather than in
// the store, because the store's list is a two-prefix scan either way;
// pushing the filter down would buy nothing and would put a query
// language in the Store interface.
//
// The filters are applied BEFORE the limit, so "show me the given-up
// rows" does not mean "the given-up rows among the most recent 100",
// which on a healthy notifier is usually none of them.
func DeliveriesList(store DeliveryStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireOperator(w, r) {
			return
		}
		limit := DefaultDeliveryLimit
		if raw := r.URL.Query().Get("limit"); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 {
				writeErr(w, http.StatusBadRequest, "`limit` must be a positive integer, got "+jsonQuote(raw))
				return
			}
			limit = n
		}
		if limit > MaxDeliveryLimit {
			limit = MaxDeliveryLimit
		}
		status := r.URL.Query().Get("status")
		switch status {
		case "", DeliveryStatusDelivered, DeliveryStatusGaveUp, DeliveryStatusPending:
		default:
			// Rejected, not ignored. A typo'd filter that silently
			// matched everything would read as "nothing was given up".
			writeErr(w, http.StatusBadRequest, "`status` must be one of "+
				DeliveryStatusDelivered+", "+DeliveryStatusGaveUp+", "+DeliveryStatusPending)
			return
		}
		wantChannel := r.URL.Query().Get("channel")
		wantSource := r.URL.Query().Get("source")

		// 0 = unlimited: the filters below run over the full list, so
		// the store must not truncate before they do.
		rows, err := store.ListDeliveries(r.Context(), 0)
		if err != nil {
			slog.Error("deliveries list failed", "err", err)
			http.Error(w, "list failed", http.StatusInternalServerError)
			return
		}

		out := make([]DeliveryView, 0, limit)
		for _, row := range rows {
			v := viewDelivery(row)
			if status != "" && v.Status != status {
				continue
			}
			if wantChannel != "" && v.Channel != wantChannel {
				continue
			}
			if wantSource != "" && v.Source != wantSource {
				continue
			}
			out = append(out, v)
			if len(out) >= limit {
				break
			}
		}
		writeJSON(w, http.StatusOK, DeliveriesResponse{Deliveries: out, Count: len(out), Limit: limit})
	}
}

// DeliveryRetryRequest names the row to re-queue.
//
// The id is in the BODY, not a path parameter, and that is not a style
// choice. A delivery id is "<eventID>|<channelName>" where the event id
// is PUBLISHER-SUPPLIED and free-form: the documented convention is
// "backup.failed:<tenant>:<run-id>", but nothing stops a publisher from
// putting a slash in one. A slash in a path parameter is a different
// route, so `/deliveries/{id}/retry` would 404 on exactly the rows a
// careless publisher produced — and it would do so only in production,
// where the ids come from other components.
type DeliveryRetryRequest struct {
	ID string `json:"id"`
}

// DeliveryRetry returns the handler for POST /api/v1/deliveries/retry.
//
// Re-queues a given-up row for the next scheduled drain; it does NOT
// send inline. The drain holds the single-flight tick lease, and
// sending from here would be a second sender with no lease — two
// deliveries of the same alert, which is the one failure this package
// is built to prevent. The cost is up to one tick of latency on a
// button an operator presses by hand.
func DeliveryRetry(store DeliveryStore, now func() time.Time) http.HandlerFunc {
	if now == nil {
		now = time.Now
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireOperator(w, r) {
			return
		}
		var req DeliveryRetryRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "malformed JSON body: "+err.Error())
			return
		}
		if req.ID == "" {
			writeErr(w, http.StatusBadRequest, "`id` is required — the delivery id from GET /api/v1/deliveries")
			return
		}
		id := req.ID
		row, err := store.GetDelivery(r.Context(), id)
		switch {
		case errors.Is(err, storage.ErrNotFound):
			writeErr(w, http.StatusNotFound, "no delivery with id "+jsonQuote(id))
			return
		case err != nil:
			slog.Error("delivery retry failed reading the row", "err", err, "delivery", id)
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}

		if err := row.Requeue(now().UTC()); err != nil {
			// 409: the row's STATE refuses this, not its shape. The
			// message says which state (still pending / already
			// delivered) and why re-queueing it would be wrong.
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		if err := store.RequeueDelivery(r.Context(), row); err != nil {
			slog.Error("delivery retry failed", "err", err, "delivery", id)
			http.Error(w, "write failed", http.StatusInternalServerError)
			return
		}
		slog.Info("delivery re-queued by an operator", "delivery", id, "channel", row.Channel,
			"lastError", row.LastError)
		writeJSON(w, http.StatusOK, viewDelivery(row))
	}
}
