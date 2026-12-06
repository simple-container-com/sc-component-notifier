// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/simple-container-com/sc-component-notifier/service/internal/channel"
	"github.com/simple-container-com/sc-component-notifier/service/internal/events"
	"github.com/simple-container-com/sc-component-notifier/service/internal/registry"
	"github.com/simple-container-com/sc-component-notifier/service/internal/storage"
)

// ChannelStore is the subset of events.Store the channel handlers need.
//
// Narrowed for the same reason RoutingStore is: a reader can see from
// the interface that these endpoints cannot touch the routing table or
// the delivery queue, and a test states exactly what it stubs.
type ChannelStore interface {
	GetChannel(ctx context.Context, name string) (*events.ChannelRecord, error)
	ListChannels(ctx context.Context) ([]*events.ChannelRecord, error)
	PutChannel(ctx context.Context, c *events.ChannelRecord) error
	DeleteChannel(ctx context.Context, name string) error
	GetRoutes(ctx context.Context) (*events.RouteDocument, error)
	GetDefaults(ctx context.Context) (*events.DefaultsDocument, error)
}

// ChannelRegistry is what the handlers need from the registry.
//
// An interface rather than *registry.Registry so the handler tests do
// not have to build a real sealer and a real channel set to exercise
// the request shapes — and so this package keeps no hard dependency on
// the one that constructs live HTTP clients.
type ChannelRegistry interface {
	// Statuses renders every channel, usable or not, WITHOUT calling
	// Health: it is read on a page load.
	Statuses(ctx context.Context) ([]registry.Status, error)

	// Status1 renders one, so a create/update response and the list
	// cannot drift.
	Status1(ctx context.Context, name string) (registry.Status, bool, error)

	// Resolve builds one live channel for a probe or a test-send.
	Resolve(ctx context.Context, name string) (channel.Channel, error)

	// SealCredential seals a SPA-supplied secret under the registry's
	// own credential scope.
	SealCredential(plaintext string) ([]byte, error)

	// ManagedNames lists the names declared in server.yaml, read from
	// the DECLARATION rather than from stored flags.
	ManagedNames() map[string]struct{}
}

// ChannelsResponse is the SPA's channel list.
type ChannelsResponse struct {
	Channels []registry.Status `json:"channels"`
	Count    int               `json:"count"`
}

// ChannelsList returns the handler for GET /api/v1/channels.
//
// Operator-gated: the list names every destination the notifier can
// reach and every source filter configured, which is the operator's
// alerting topology. Trap 19 — every publisher stack in the fleet holds
// a valid `event` token, and a merely-signed token must not read this.
func ChannelsList(reg ChannelRegistry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireOperator(w, r) {
			return
		}
		sts, err := reg.Statuses(r.Context())
		if err != nil {
			slog.Error("channels list failed", "err", err)
			http.Error(w, "list failed", http.StatusInternalServerError)
			return
		}
		if sts == nil {
			sts = []registry.Status{}
		}
		writeJSON(w, http.StatusOK, ChannelsResponse{Channels: sts, Count: len(sts)})
	}
}

// ChannelWriteRequest is what the SPA posts to create or update a
// channel.
//
// Credential is WRITE-ONLY: no read path ever renders it back, and the
// three-state pointer below is what makes an edit of the other fields
// possible without re-typing the secret.
type ChannelWriteRequest struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	MinSeverity string   `json:"minSeverity,omitempty"`
	Sources     []string `json:"sources,omitempty"`
	Kinds       []string `json:"kinds,omitempty"`
	ChatID      string   `json:"chatId,omitempty"`
	URL         string   `json:"url,omitempty"`

	// Enabled defaults to TRUE on create when omitted — a channel an
	// operator just configured and wants to test should not need a
	// second action to become live. A pointer so an explicit
	// `"enabled": false` is distinguishable from an omitted field.
	Enabled *bool `json:"enabled,omitempty"`

	// Credential is the bot token or webhook HMAC secret, in three
	// states, because an update form cannot echo the current value back
	// and so cannot round-trip it:
	//
	//   nil   — leave the stored credential exactly as it is.
	//   ""    — CLEAR it (a webhook moving to an unauthenticated
	//           receiver; also how an operator revokes a token without
	//           deleting the channel and its routes).
	//   "..." — replace it.
	//
	// Collapsing nil and "" into one string is the bug this shape
	// exists to prevent: every save of an unrelated field would wipe
	// the token, and the channel would keep listing fine while
	// delivering nothing.
	Credential *string `json:"credential,omitempty"`
}

func (req ChannelWriteRequest) record(name string, now time.Time) *events.ChannelRecord {
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	return &events.ChannelRecord{
		Name:        name,
		Type:        req.Type,
		MinSeverity: req.MinSeverity,
		Sources:     req.Sources,
		Kinds:       req.Kinds,
		ChatID:      req.ChatID,
		URL:         req.URL,
		Enabled:     enabled,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
}

// ChannelsCreate returns the handler for POST /api/v1/channels.
func ChannelsCreate(store ChannelStore, reg ChannelRegistry, now func() time.Time) http.HandlerFunc {
	if now == nil {
		now = time.Now
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireOperator(w, r) {
			return
		}
		var req ChannelWriteRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "malformed JSON body: "+err.Error())
			return
		}
		if err := events.ValidateChannelName(req.Name); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		// Declaration first, stored flag second. A replica that could
		// not seed (no go-embedb write lease) has the declared name
		// stored WITHOUT Managed set, and checking only the record
		// would let the SPA overwrite a server.yaml channel there.
		if _, managed := reg.ManagedNames()[req.Name]; managed {
			writeErr(w, http.StatusConflict, "channel "+jsonQuote(req.Name)+" is declared in server.yaml and is read-only here; edit it there and redeploy")
			return
		}

		existing, err := store.GetChannel(r.Context(), req.Name)
		switch {
		case err == nil && existing.Managed:
			writeErr(w, http.StatusConflict, "channel "+jsonQuote(req.Name)+" is declared in server.yaml and is read-only here; edit it there and redeploy")
			return
		case err == nil:
			// 409 rather than an implicit update: a POST that silently
			// replaced an existing channel would let a mistyped name
			// discard another channel's credential and filters.
			writeErr(w, http.StatusConflict, "channel "+jsonQuote(req.Name)+" already exists — PUT /api/v1/channels/"+req.Name+" to change it")
			return
		case !errors.Is(err, storage.ErrNotFound):
			slog.Error("channel create failed reading current", "err", err, "channel", req.Name)
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}

		rec := req.record(req.Name, now().UTC())
		if err := events.ValidateChannelRecord(rec); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if req.Credential != nil {
			sealed, err := reg.SealCredential(*req.Credential)
			if err != nil {
				// The MESSAGE is safe to return (it names no value),
				// and this is the one failure an operator can act on:
				// the build has no encryption key.
				slog.Error("channel create failed sealing the credential", "err", err, "channel", req.Name)
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			rec.Credential = sealed
		}

		if err := store.PutChannel(r.Context(), rec); err != nil {
			slog.Error("channel create failed", "err", err, "channel", req.Name)
			http.Error(w, "write failed", http.StatusInternalServerError)
			return
		}
		// Logged WITHOUT the credential, and without a boolean that
		// could be read as its value: hasCredential, not credential.
		slog.Info("channel created", "channel", rec.Name, "type", rec.Type,
			"enabled", rec.Enabled, "hasCredential", rec.HasCredential())
		writeChannelStatus(w, r.Context(), reg, rec.Name, http.StatusCreated)
	}
}

// ChannelsUpdate returns the handler for PUT /api/v1/channels/{name}.
func ChannelsUpdate(store ChannelStore, reg ChannelRegistry, now func() time.Time) http.HandlerFunc {
	if now == nil {
		now = time.Now
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireOperator(w, r) {
			return
		}
		name := chi.URLParam(r, "name")
		var req ChannelWriteRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "malformed JSON body: "+err.Error())
			return
		}
		// The path wins, and a mismatched body name is refused rather
		// than ignored: a rename is a create plus a delete (routes
		// reference channels by name and would silently dangle), so a
		// body that looks like one must not appear to have worked.
		if req.Name != "" && req.Name != name {
			writeErr(w, http.StatusBadRequest, "body `name` "+jsonQuote(req.Name)+" does not match the path "+jsonQuote(name)+
				"; a channel cannot be renamed (routes reference it by name) — create the new one and delete the old")
			return
		}
		if _, managed := reg.ManagedNames()[name]; managed {
			writeErr(w, http.StatusConflict, "channel "+jsonQuote(name)+" is declared in server.yaml and is read-only here; edit it there and redeploy")
			return
		}

		existing, err := store.GetChannel(r.Context(), name)
		switch {
		case errors.Is(err, storage.ErrNotFound):
			writeErr(w, http.StatusNotFound, "no channel named "+jsonQuote(name))
			return
		case err != nil:
			slog.Error("channel update failed reading current", "err", err, "channel", name)
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		case existing.Managed:
			writeErr(w, http.StatusConflict, "channel "+jsonQuote(name)+" is declared in server.yaml and is read-only here; edit it there and redeploy")
			return
		}

		rec := req.record(name, now().UTC())
		rec.CreatedAt = existing.CreatedAt
		if req.Enabled == nil {
			// An omitted `enabled` on an UPDATE preserves the stored
			// value rather than defaulting to true (which is the
			// create default). Otherwise saving a filter change would
			// un-mute a channel an operator had deliberately muted.
			rec.Enabled = existing.Enabled
		}
		if err := events.ValidateChannelRecord(rec); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		switch {
		case req.Credential == nil:
			rec.Credential = existing.Credential
		case *req.Credential == "":
			rec.Credential = nil
		default:
			sealed, err := reg.SealCredential(*req.Credential)
			if err != nil {
				slog.Error("channel update failed sealing the credential", "err", err, "channel", name)
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			rec.Credential = sealed
		}

		if err := store.PutChannel(r.Context(), rec); err != nil {
			slog.Error("channel update failed", "err", err, "channel", name)
			http.Error(w, "write failed", http.StatusInternalServerError)
			return
		}
		slog.Info("channel updated", "channel", rec.Name, "type", rec.Type,
			"enabled", rec.Enabled, "hasCredential", rec.HasCredential(),
			"credentialChanged", req.Credential != nil)
		writeChannelStatus(w, r.Context(), reg, rec.Name, http.StatusOK)
	}
}

// ChannelsDelete returns the handler for DELETE /api/v1/channels/{name}.
func ChannelsDelete(store ChannelStore, reg ChannelRegistry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireOperator(w, r) {
			return
		}
		name := chi.URLParam(r, "name")
		if _, managed := reg.ManagedNames()[name]; managed {
			writeErr(w, http.StatusConflict, "channel "+jsonQuote(name)+" is declared in server.yaml; remove it from `channels:` there and redeploy")
			return
		}

		existing, err := store.GetChannel(r.Context(), name)
		switch {
		case errors.Is(err, storage.ErrNotFound):
			writeErr(w, http.StatusNotFound, "no channel named "+jsonQuote(name))
			return
		case err != nil:
			slog.Error("channel delete failed reading current", "err", err, "channel", name)
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		case existing.Managed:
			writeErr(w, http.StatusConflict, "channel "+jsonQuote(name)+" is declared in server.yaml; remove it from `channels:` there and redeploy")
			return
		}

		// Refused while a route still names it. The alternative is a
		// dangling reference, which ValidateRouteTable already refuses
		// on the routing side — so allowing it here would leave a
		// routing table the SPA cannot save until the operator works
		// out which rule is broken. Managed routes are included: those
		// cannot be edited from the SPA at all, so deleting their
		// channel would wedge the table completely.
		if blockers, err := routesNaming(r.Context(), store, name); err != nil {
			slog.Error("channel delete failed reading routes", "err", err, "channel", name)
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		} else if len(blockers) > 0 {
			writeErr(w, http.StatusConflict, "channel "+jsonQuote(name)+" is still referenced by "+describeBlockers(blockers)+
				"; remove those references first (a route naming a channel that does not exist is refused)")
			return
		}

		if err := store.DeleteChannel(r.Context(), name); err != nil {
			slog.Error("channel delete failed", "err", err, "channel", name)
			http.Error(w, "delete failed", http.StatusInternalServerError)
			return
		}
		slog.Info("channel deleted", "channel", name)
		w.WriteHeader(http.StatusNoContent)
	}
}

// routesNaming lists the route rules and the defaults block that
// reference a channel.
func routesNaming(ctx context.Context, store ChannelStore, name string) ([]string, error) {
	doc, err := store.GetRoutes(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, rec := range doc.Routes {
		for _, c := range rec.Channels {
			if c == name {
				kind := "route"
				if rec.Managed {
					kind = "server.yaml route"
				}
				out = append(out, kind+" "+jsonQuote(rec.Name))
				break
			}
		}
	}
	defaults, err := store.GetDefaults(ctx)
	if err != nil {
		return nil, err
	}
	if defaults.Channel == name {
		what := "the default channel"
		if defaults.Managed {
			what = "the server.yaml default channel"
		}
		out = append(out, what)
	}
	return out, nil
}

func describeBlockers(b []string) string {
	s := b[0]
	for _, extra := range b[1:] {
		s += ", " + extra
	}
	return s
}

// writeChannelStatus renders one channel through the same projection
// the list uses, so a create/update response and a page reload cannot
// show different effective values.
func writeChannelStatus(w http.ResponseWriter, ctx context.Context, reg ChannelRegistry, name string, status int) {
	st, found, err := reg.Status1(ctx, name)
	if err != nil || !found {
		// The write SUCCEEDED; only the rendering failed. Answering 5xx
		// here would tell the SPA to retry a write that already landed,
		// so the status is kept and the body degraded.
		slog.Error("channel written but its status could not be rendered", "err", err, "channel", name, "found", found)
		writeJSON(w, status, registry.Status{Name: name})
		return
	}
	writeJSON(w, status, st)
}

// ChannelProbeResponse answers "is this channel usable right now".
type ChannelProbeResponse struct {
	Name string `json:"name"`

	// Healthy is the result of the channel's own Health() call: one
	// network round trip, no user-visible message.
	Healthy bool   `json:"healthy"`
	Reason  string `json:"reason,omitempty"`

	// Enabled is reported alongside, because a channel can be healthy
	// and muted — and "I tested it and it works" must not be read as
	// "it will deliver".
	Enabled bool `json:"enabled"`
}

// ChannelProbe returns the handler for POST /api/v1/channels/{name}/probe.
//
// POST, not GET: it makes an outbound request per call, so it must not
// be something a browser prefetch, a crawler or a retry-on-refresh can
// trigger. registry.Statuses deliberately does NOT call Health() for
// exactly this reason — one round trip per channel on every page load —
// and this is the probe-on-demand endpoint its comment points at.
func ChannelProbe(store ChannelStore, reg ChannelRegistry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireOperator(w, r) {
			return
		}
		name := chi.URLParam(r, "name")
		rec, err := store.GetChannel(r.Context(), name)
		switch {
		case errors.Is(err, storage.ErrNotFound):
			writeErr(w, http.StatusNotFound, "no channel named "+jsonQuote(name))
			return
		case err != nil:
			slog.Error("channel probe failed reading the channel", "err", err, "channel", name)
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}

		resp := ChannelProbeResponse{Name: name, Enabled: rec.Enabled}
		ch, err := reg.Resolve(r.Context(), name)
		if err != nil {
			// 200 with healthy=false, not a 4xx/5xx: "this channel
			// cannot be built" is the ANSWER to the question asked, not
			// a failure to answer it. A 500 here would render in the
			// SPA as "the probe is broken" rather than "the channel is".
			resp.Reason = err.Error()
			writeJSON(w, http.StatusOK, resp)
			return
		}
		probeCtx, cancel := context.WithTimeout(r.Context(), channel.SendTimeout)
		defer cancel()
		if err := ch.Health(probeCtx); err != nil {
			resp.Reason = err.Error()
			writeJSON(w, http.StatusOK, resp)
			return
		}
		resp.Healthy = true
		writeJSON(w, http.StatusOK, resp)
	}
}

// ChannelTestRequest optionally overrides the test message's text.
type ChannelTestRequest struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
}

// ChannelTestResponse reports what the send did.
type ChannelTestResponse struct {
	Name string `json:"name"`
	Sent bool   `json:"sent"`

	// Error is the send failure, verbatim, because the whole point of
	// a test message is to show the operator what the channel said.
	Error string `json:"error,omitempty"`

	// Permanent distinguishes "fix your config" (bad chat id, revoked
	// token) from "try again" (a timeout), using the same
	// classification the delivery queue uses to decide whether to
	// retry.
	Permanent bool `json:"permanent,omitempty"`
}

// ChannelTest returns the handler for POST /api/v1/channels/{name}/test.
//
// Sends ONE message, synchronously, and reports the result — it does
// NOT enqueue a delivery. Three reasons, in order of how much they
// matter:
//
//  1. An operator pressing "send test" needs the answer now, and an
//     enqueued row is delivered by the next EventBridge tick, up to a
//     minute later.
//  2. A delivery row would appear in the delivery log as a real alert,
//     and "did this fire for real" is the question that log answers.
//  3. The routing table and the severity gate are deliberately
//     bypassed: this is one explicit operator action against one
//     explicit channel, not an event being routed. A test that went
//     through the gate would be dropped by the default
//     minSeverity for an `info` message and read as a broken channel.
//
// A DISABLED channel is testable — "configure, test, then enable" is
// the order an operator works in, and refusing would force enabling an
// unverified channel. The response says so.
func ChannelTest(store ChannelStore, reg ChannelRegistry, now func() time.Time) http.HandlerFunc {
	if now == nil {
		now = time.Now
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireOperator(w, r) {
			return
		}
		name := chi.URLParam(r, "name")
		var req ChannelTestRequest
		if r.Body != nil {
			// An empty body is fine (the defaults below are the whole
			// message), so a decode failure on EOF is not an error.
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
				writeErr(w, http.StatusBadRequest, "malformed JSON body: "+err.Error())
				return
			}
		}

		if _, err := store.GetChannel(r.Context(), name); err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				writeErr(w, http.StatusNotFound, "no channel named "+jsonQuote(name))
				return
			}
			slog.Error("channel test failed reading the channel", "err", err, "channel", name)
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}
		ch, err := reg.Resolve(r.Context(), name)
		if err != nil {
			// 200 with sent=false, for the same reason the probe does:
			// this is the answer, not a failure to answer.
			writeJSON(w, http.StatusOK, ChannelTestResponse{Name: name, Error: err.Error(), Permanent: true})
			return
		}

		at := now().UTC()
		title := req.Title
		if title == "" {
			title = "Test message from the notifier"
		}
		body := req.Body
		if body == "" {
			body = fmt.Sprintf("Sent by an operator from the notifier UI at %s. "+
				"This is not a real alert: it bypassed the routing table and the severity gate, "+
				"and no delivery row was recorded for it.", at.Format(time.RFC3339))
		}
		msg := channel.Message{
			// The id is distinctive AND timestamped, so a receiver that
			// dedupes on X-SC-Event-Id does not swallow the second test
			// an operator sends after fixing something.
			ID:       fmt.Sprintf("notifier-test:%s:%d", name, at.UnixNano()),
			Title:    title,
			Body:     body,
			Severity: channel.SeverityInfo,
			Source:   "sc-component-notifier",
			Kind:     "notifier.test",
			Subject:  name,
			At:       at,
		}

		sendCtx, cancel := context.WithTimeout(r.Context(), channel.SendTimeout)
		defer cancel()
		if err := ch.Send(sendCtx, msg); err != nil {
			slog.Warn("channel test message failed", "channel", name, "err", err,
				"permanent", channel.IsPermanent(err))
			writeJSON(w, http.StatusOK, ChannelTestResponse{
				Name: name, Error: err.Error(), Permanent: channel.IsPermanent(err),
			})
			return
		}
		slog.Info("channel test message sent", "channel", name)
		writeJSON(w, http.StatusOK, ChannelTestResponse{Name: name, Sent: true})
	}
}
