// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/simple-container-com/sc-component-notifier/service/internal/channel"
	"github.com/simple-container-com/sc-component-notifier/service/internal/events"
)

// RoutingStore is the subset of events.Store the routing handlers need.
//
// Narrowed rather than taking the whole Store, so the handler tests can
// state exactly what they stub and a future reader can see that these
// endpoints cannot touch deliveries or credentials.
type RoutingStore interface {
	GetRoutes(ctx context.Context) (*events.RouteDocument, error)
	PutRoutes(ctx context.Context, doc *events.RouteDocument, expectVersion int) (bool, error)
	GetDefaults(ctx context.Context) (*events.DefaultsDocument, error)
	PutDefaults(ctx context.Context, doc *events.DefaultsDocument, expectVersion int) (bool, error)
	ListChannels(ctx context.Context) ([]*events.ChannelRecord, error)
}

// RoutesResponse is the SPA's view of the routing table.
type RoutesResponse struct {
	Routes  []events.RouteRecord `json:"routes"`
	Version int                  `json:"version"`

	// Legacy lists the rules synthesised from each channel's own
	// filters, read-only, so the SPA can render "these are also in
	// effect, below your routes" rather than showing an empty table on
	// a notifier that is in fact routing fine.
	Legacy []LegacyRouteView `json:"legacy"`
}

// LegacyRouteView is one channel-derived rule, as the SPA shows it.
type LegacyRouteView struct {
	Name        string   `json:"name"`
	Channel     string   `json:"channel"`
	Enabled     bool     `json:"enabled"`
	MinSeverity string   `json:"minSeverity"`
	Sources     []string `json:"sources,omitempty"`
	Kinds       []string `json:"kinds,omitempty"`
}

// RoutesList returns the handler for GET /api/v1/routes.
//
// Operator-gated. Every publisher stack in the fleet holds a valid
// `event` token for this service, so a merely-signed token must not
// read the routing table: it names every channel and every source
// filter the operator configured. See requireOperator.
func RoutesList(store RoutingStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireOperator(w, r) {
			return
		}
		doc, err := store.GetRoutes(r.Context())
		if err != nil {
			slog.Error("routes list failed", "err", err)
			http.Error(w, "list failed", http.StatusInternalServerError)
			return
		}
		chans, err := store.ListChannels(r.Context())
		if err != nil {
			slog.Error("routes list failed reading channels", "err", err)
			http.Error(w, "list failed", http.StatusInternalServerError)
			return
		}

		resp := RoutesResponse{Routes: doc.Routes, Version: doc.Version, Legacy: []LegacyRouteView{}}
		if resp.Routes == nil {
			resp.Routes = []events.RouteRecord{}
		}
		for _, c := range chans {
			min := c.MinSeverity
			if min == "" {
				// The EFFECTIVE value, not the empty literal. Showing
				// "" here is how an operator concludes `info` is
				// delivered when it is not — the forge-notifier scar
				// restated as a UI bug.
				min = events.DefaultChannelMinSeverity
			}
			resp.Legacy = append(resp.Legacy, LegacyRouteView{
				Name:        events.LegacyRouteName(c.Name),
				Channel:     c.Name,
				Enabled:     c.Enabled,
				MinSeverity: min,
				Sources:     c.Sources,
				Kinds:       c.Kinds,
			})
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// RoutesPutRequest is what the SPA posts.
type RoutesPutRequest struct {
	Routes []events.RouteRecord `json:"routes"`

	// Version is the version the client READ. Required (and so not a
	// pointer-with-default): an absent version would be indistinguishable
	// from version 0, which is a real version — the one every
	// never-yet-written table has — so defaulting it would let a stale
	// client blindly overwrite the first table ever saved.
	Version *int `json:"version"`
}

// RoutesPut returns the handler for PUT /api/v1/routes.
//
// Replaces the whole SPA-owned table in one write, because order is
// precedence and a per-route endpoint would make reordering a sequence
// of writes with no atomic point. Managed routes are NOT writable here.
func RoutesPut(store RoutingStore, now func() time.Time) http.HandlerFunc {
	if now == nil {
		now = time.Now
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireOperator(w, r) {
			return
		}
		var req RoutesPutRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "malformed JSON body: "+err.Error())
			return
		}
		if req.Version == nil {
			writeErr(w, http.StatusBadRequest, "`version` is required — send the version you read from GET /api/v1/routes, so a concurrent edit is refused rather than silently overwritten")
			return
		}

		current, err := store.GetRoutes(r.Context())
		if err != nil {
			slog.Error("routes put failed reading current table", "err", err)
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}
		managed := make(map[string]events.RouteRecord, len(current.Routes))
		var managedOrder []events.RouteRecord
		for _, rec := range current.Routes {
			if rec.Managed {
				managed[rec.Name] = rec
				managedOrder = append(managedOrder, rec)
			}
		}

		chans, err := store.ListChannels(r.Context())
		if err != nil {
			slog.Error("routes put failed reading channels", "err", err)
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}
		known := make(map[string]struct{}, len(chans))
		for _, c := range chans {
			known[c.Name] = struct{}{}
		}

		stamp := now().UTC()
		incoming := make([]events.RouteRecord, 0, len(req.Routes))
		existing := make(map[string]events.RouteRecord, len(current.Routes))
		for _, rec := range current.Routes {
			existing[rec.Name] = rec
		}
		for _, rec := range req.Routes {
			// A managed route is read-only here, and the refusal NAMES
			// server.yaml. "403 forbidden" alone would send an operator
			// looking for a permission problem they do not have.
			if _, isManaged := managed[rec.Name]; isManaged {
				writeErr(w, http.StatusConflict, "route "+jsonQuote(rec.Name)+" is declared in server.yaml and is read-only here; edit it there and redeploy")
				return
			}
			rec.Managed = false
			rec.UpdatedAt = stamp
			if prev, ok := existing[rec.Name]; ok && !prev.CreatedAt.IsZero() {
				rec.CreatedAt = prev.CreatedAt
			} else {
				rec.CreatedAt = stamp
			}
			incoming = append(incoming, rec)
		}

		defaults, err := store.GetDefaults(r.Context())
		if err != nil {
			slog.Error("routes put failed reading defaults", "err", err)
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}
		// Managed rules stay FIRST, in their declared order: order is
		// precedence, so letting a SPA write reorder them would let a
		// SPA rule with `stop: true` shadow a declared one.
		merged := make([]events.RouteRecord, 0, len(managedOrder)+len(incoming))
		merged = append(merged, managedOrder...)
		merged = append(merged, incoming...)

		// Validated against the SAME rules the plugin applies to
		// server.yaml, including the dangling-channel check — the
		// defect that otherwise produces a green save and no messages.
		if err := events.ValidateRouteTable(merged, defaults.Defaults(), known); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}

		doc := &events.RouteDocument{Routes: merged, UpdatedAt: stamp}
		ok, err := store.PutRoutes(r.Context(), doc, *req.Version)
		if err != nil {
			slog.Error("routes put failed", "err", err)
			http.Error(w, "write failed", http.StatusInternalServerError)
			return
		}
		if !ok {
			// 409, not 412: the client did not send a precondition
			// header, it sent a body field, and a 409 is what tells a
			// SPA "reload and reapply" rather than "your request was
			// malformed".
			writeErr(w, http.StatusConflict, "the routing table changed since you loaded it — reload and reapply your edit")
			return
		}
		slog.Info("routing table updated", "routes", len(incoming), "managed", len(managedOrder), "version", doc.Version)
		writeJSON(w, http.StatusOK, RoutesResponse{Routes: doc.Routes, Version: doc.Version, Legacy: []LegacyRouteView{}})
	}
}

// DefaultsResponse is the SPA's view of the fallback config.
type DefaultsResponse struct {
	Channel string `json:"channel"`

	// MinSeverity is the EFFECTIVE floor, never the empty literal.
	MinSeverity string `json:"minSeverity"`
	Managed     bool   `json:"managed"`
	Version     int    `json:"version"`
}

// DefaultsGet returns the handler for GET /api/v1/defaults.
func DefaultsGet(store RoutingStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireOperator(w, r) {
			return
		}
		doc, err := store.GetDefaults(r.Context())
		if err != nil {
			slog.Error("defaults get failed", "err", err)
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, DefaultsResponse{
			Channel:     doc.Channel,
			MinSeverity: doc.Defaults().ResolvedMinSeverity(),
			Managed:     doc.Managed,
			Version:     doc.Version,
		})
	}
}

// DefaultsPutRequest is what the SPA posts.
type DefaultsPutRequest struct {
	Channel     string `json:"channel"`
	MinSeverity string `json:"minSeverity,omitempty"`
	Version     *int   `json:"version"`
}

// DefaultsPut returns the handler for PUT /api/v1/defaults.
func DefaultsPut(store RoutingStore, now func() time.Time) http.HandlerFunc {
	if now == nil {
		now = time.Now
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireOperator(w, r) {
			return
		}
		var req DefaultsPutRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "malformed JSON body: "+err.Error())
			return
		}
		if req.Version == nil {
			writeErr(w, http.StatusBadRequest, "`version` is required — send the version you read from GET /api/v1/defaults")
			return
		}

		current, err := store.GetDefaults(r.Context())
		if err != nil {
			slog.Error("defaults put failed reading current", "err", err)
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}
		if current.Managed {
			writeErr(w, http.StatusConflict, "the default channel is declared in server.yaml and is read-only here; edit it there and redeploy")
			return
		}

		chans, err := store.ListChannels(r.Context())
		if err != nil {
			slog.Error("defaults put failed reading channels", "err", err)
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}
		known := make(map[string]struct{}, len(chans))
		for _, c := range chans {
			known[c.Name] = struct{}{}
		}
		next := events.RoutingDefaults{Channel: req.Channel, MinSeverity: req.MinSeverity}
		if err := events.ValidateDefaults(next, known); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}

		doc := &events.DefaultsDocument{
			Channel:     next.Channel,
			MinSeverity: next.MinSeverity,
			UpdatedAt:   now().UTC(),
		}
		ok, err := store.PutDefaults(r.Context(), doc, *req.Version)
		if err != nil {
			slog.Error("defaults put failed", "err", err)
			http.Error(w, "write failed", http.StatusInternalServerError)
			return
		}
		if !ok {
			writeErr(w, http.StatusConflict, "the default channel changed since you loaded it — reload and reapply your edit")
			return
		}
		slog.Info("routing defaults updated", "channel", doc.Channel, "version", doc.Version)
		writeJSON(w, http.StatusOK, DefaultsResponse{
			Channel:     doc.Channel,
			MinSeverity: doc.Defaults().ResolvedMinSeverity(),
			Managed:     false,
			Version:     doc.Version,
		})
	}
}

// RoutingPreviewRequest is a hypothetical event to evaluate.
type RoutingPreviewRequest struct {
	Severity string            `json:"severity"`
	Source   string            `json:"source,omitempty"`
	Kind     string            `json:"kind,omitempty"`
	Subject  string            `json:"subject,omitempty"`
	Labels   map[string]string `json:"labels,omitempty"`
}

// RoutingPreviewResponse answers "where would this go".
type RoutingPreviewResponse struct {
	Targets     []events.RouteTarget   `json:"targets"`
	Declined    []events.RouteDecision `json:"declined"`
	Matched     bool                   `json:"matched"`
	UsedDefault bool                   `json:"usedDefault"`
}

// RoutingPreview returns the handler for POST /api/v1/routes/preview.
//
// Evaluates the live table against a hypothetical event and returns the
// same reason strings a real ingest would produce — with NO side
// effects: no delivery row, no cooldown started, no dedupe record. That
// is why it goes through events.EvaluateRouting rather than the
// Router: a diagnostic that silenced the next real alert by starting a
// cooldown would be worse than no diagnostic at all.
func RoutingPreview(routes RouteSource) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireOperator(w, r) {
			return
		}
		var req RoutingPreviewRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "malformed JSON body: "+err.Error())
			return
		}
		// Rejected rather than defaulted, and for the same reason the
		// ingest rejects it: a typo'd severity fails every gate, so
		// previewing one would return "nothing matched" and read as a
		// broken routing table.
		if !channel.KnownSeverity(req.Severity) {
			writeErr(w, http.StatusBadRequest, "severity must be one of info, warning, error, critical")
			return
		}

		table, err := resolveRouting(r.Context(), routes)
		if err != nil {
			slog.Error("routing preview failed", "err", err)
			http.Error(w, "resolve routes failed", http.StatusInternalServerError)
			return
		}
		eval := events.EvaluateRouting(&events.Event{
			Severity: req.Severity,
			Source:   req.Source,
			Kind:     req.Kind,
			Subject:  req.Subject,
			Labels:   req.Labels,
		}, table)

		resp := RoutingPreviewResponse{
			Targets:     eval.Targets,
			Declined:    eval.Decisions,
			Matched:     eval.Matched,
			UsedDefault: eval.UsedDefault,
		}
		if resp.Targets == nil {
			resp.Targets = []events.RouteTarget{}
		}
		if resp.Declined == nil {
			resp.Declined = []events.RouteDecision{}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}
