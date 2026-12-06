// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/simple-container-com/sc-component-notifier/service/internal/channel"
	"github.com/simple-container-com/sc-component-notifier/service/internal/events"
)

// routingStub is the narrow RoutingStore the handlers declare, plus a
// RoutingSource so the preview handler can be driven from the same
// fixture.
type routingStub struct {
	routes   *events.RouteDocument
	defaults *events.DefaultsDocument
	channels []*events.ChannelRecord
	table    events.Routing

	getErr  error
	putOK   bool
	putCall int
	// putVersions records what each write was conditioned on, which is
	// the only way to tell "the handler forwarded the client's version"
	// from "the handler wrote unconditionally".
	putVersions []int
}

func newRoutingStub() *routingStub {
	return &routingStub{
		routes:   &events.RouteDocument{},
		defaults: &events.DefaultsDocument{},
		channels: []*events.ChannelRecord{
			{Name: "telegram", Type: "telegram", Enabled: true},
			{Name: "webhook", Type: "webhook", Enabled: true, MinSeverity: channel.SeverityCritical, Sources: []string{"prod-db"}},
		},
		putOK: true,
	}
}

func (s *routingStub) GetRoutes(context.Context) (*events.RouteDocument, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.routes, nil
}

func (s *routingStub) PutRoutes(_ context.Context, doc *events.RouteDocument, expectVersion int) (bool, error) {
	s.putCall++
	s.putVersions = append(s.putVersions, expectVersion)
	if !s.putOK {
		return false, nil
	}
	doc.Version = s.routes.Version + 1
	s.routes = doc
	return true, nil
}

func (s *routingStub) GetDefaults(context.Context) (*events.DefaultsDocument, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.defaults, nil
}

func (s *routingStub) PutDefaults(_ context.Context, doc *events.DefaultsDocument, expectVersion int) (bool, error) {
	s.putCall++
	s.putVersions = append(s.putVersions, expectVersion)
	if !s.putOK {
		return false, nil
	}
	doc.Version = s.defaults.Version + 1
	s.defaults = doc
	return true, nil
}

func (s *routingStub) ListChannels(context.Context) ([]*events.ChannelRecord, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.channels, nil
}

// Routes / Routing make the same stub usable as the preview's source.
func (s *routingStub) Routes(context.Context) ([]events.Route, error) { return s.table.Routes, nil }

func (s *routingStub) Routing(context.Context) (events.Routing, error) {
	return s.table, nil
}

func routingRouter(s *routingStub) http.Handler {
	at := func() time.Time { return time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC) }
	r := chi.NewRouter()
	r.Group(func(r chi.Router) {
		r.Use(JWTMiddleware([]byte(testKey)))
		r.Get("/api/v1/routes", RoutesList(s))
		r.Put("/api/v1/routes", RoutesPut(s, at))
		r.Post("/api/v1/routes/preview", RoutingPreview(s))
		r.Get("/api/v1/defaults", DefaultsGet(s))
		r.Put("/api/v1/defaults", DefaultsPut(s, at))
	})
	return r
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func errorBody(t *testing.T, body []byte) string {
	t.Helper()
	var env struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode error envelope from %q: %v", body, err)
	}
	return env.Error
}

// Trap 19 restated: validity is not authorization. Every publisher stack
// in the fleet holds a valid `event` token for this service, and the
// routing table names every channel and source filter the operator
// configured — so a merely-signed token must not read or write it.
func TestRoutingEndpointsRequireAnOperatorToken(t *testing.T) {
	h := routingRouter(newRoutingStub())

	type req struct {
		method, path string
		body         []byte
	}
	calls := []req{
		{"GET", "/api/v1/routes", nil},
		{"PUT", "/api/v1/routes", mustJSON(t, RoutesPutRequest{Version: intPtr(0)})},
		{"POST", "/api/v1/routes/preview", mustJSON(t, RoutingPreviewRequest{Severity: channel.SeverityError})},
		{"GET", "/api/v1/defaults", nil},
		{"PUT", "/api/v1/defaults", mustJSON(t, DefaultsPutRequest{Version: intPtr(0)})},
	}

	for _, c := range calls {
		if rr := call(h, c.method, c.path, "", c.body); rr.Code != http.StatusUnauthorized {
			t.Errorf("%s %s unauthenticated: %d, want 401", c.method, c.path, rr.Code)
		}
		// Every non-operator op a real caller can hold.
		for _, op := range []string{"event", "register", "deregister", "scheduler"} {
			rr := call(h, c.method, c.path, tokenFor(t, op, "some--stack"), c.body)
			if rr.Code != http.StatusForbidden {
				t.Errorf("%s %s with a valid %q token: %d, want 403 — a publisher must not read or write the routing table", c.method, c.path, op, rr.Code)
			}
		}
		if rr := call(h, c.method, c.path, tokenFor(t, "operator", ""), c.body); rr.Code != http.StatusOK {
			t.Errorf("%s %s as operator: %d %s", c.method, c.path, rr.Code, rr.Body.String())
		}
	}
}

func TestRoutesListRendersEffectiveChannelFloors(t *testing.T) {
	s := newRoutingStub()
	s.routes = &events.RouteDocument{
		Routes:  []events.RouteRecord{{Name: "pager", Enabled: true, Channels: []string{"telegram"}}},
		Version: 3,
	}
	h := routingRouter(s)

	rr := call(h, "GET", "/api/v1/routes", tokenFor(t, "operator", ""), nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", rr.Code, rr.Body.String())
	}
	var resp RoutesResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Version != 3 || len(resp.Routes) != 1 || resp.Routes[0].Name != "pager" {
		t.Fatalf("resp = %+v, want the stored table at version 3", resp)
	}
	if len(resp.Legacy) != 2 {
		t.Fatalf("legacy = %+v, want one view per channel — otherwise the SPA shows an empty table on a notifier that is in fact routing", resp.Legacy)
	}
	for _, lv := range resp.Legacy {
		if lv.MinSeverity == "" {
			t.Errorf("legacy view %q renders an empty minSeverity; showing \"\" is how an operator concludes `info` is delivered when it is not", lv.Name)
		}
		if lv.Name != events.LegacyRouteName(lv.Channel) {
			t.Errorf("legacy view name = %q, want %q", lv.Name, events.LegacyRouteName(lv.Channel))
		}
	}
	if resp.Legacy[0].MinSeverity != events.DefaultChannelMinSeverity {
		t.Errorf("a channel with no declared floor renders %q, want the effective %q", resp.Legacy[0].MinSeverity, events.DefaultChannelMinSeverity)
	}
	if resp.Legacy[1].MinSeverity != channel.SeverityCritical {
		t.Errorf("a channel with a declared floor renders %q, want %q", resp.Legacy[1].MinSeverity, channel.SeverityCritical)
	}
}

// An empty table must render as `[]`, not `null`: a SPA that does
// `routes.map(...)` on null throws, and the operator sees a blank page
// instead of "no routes configured".
func TestRoutesListNormalisesEmptySlices(t *testing.T) {
	s := newRoutingStub()
	s.channels = nil
	rr := call(routingRouter(s), "GET", "/api/v1/routes", tokenFor(t, "operator", ""), nil)
	if body := rr.Body.String(); strings.Contains(body, "null") {
		t.Errorf("body = %s, want empty arrays rather than null", body)
	}
}

// Absent is not zero. Version 0 is a REAL version — the one every
// never-yet-written table has — so defaulting an absent field would let
// a stale client blindly overwrite the first table ever saved.
func TestRoutesPutRequiresTheVersion(t *testing.T) {
	s := newRoutingStub()
	h := routingRouter(s)

	rr := call(h, "PUT", "/api/v1/routes", tokenFor(t, "operator", ""), []byte(`{"routes":[]}`))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("no version: %d, want 400", rr.Code)
	}
	if msg := errorBody(t, rr.Body.Bytes()); !strings.Contains(msg, "`version` is required") {
		t.Errorf("error = %q, want it to name the missing field", msg)
	}
	if s.putCall != 0 {
		t.Error("a request with no version reached the store")
	}

	// Explicit 0 IS acceptable.
	rr = call(h, "PUT", "/api/v1/routes", tokenFor(t, "operator", ""), []byte(`{"routes":[],"version":0}`))
	if rr.Code != http.StatusOK {
		t.Fatalf("version 0: %d %s", rr.Code, rr.Body.String())
	}
	if len(s.putVersions) != 1 || s.putVersions[0] != 0 {
		t.Errorf("put conditioned on %v, want [0] — the client's version must be forwarded, not replaced with -1", s.putVersions)
	}
}

func TestRoutesPutStaleVersionIs409(t *testing.T) {
	s := newRoutingStub()
	s.putOK = false
	rr := call(routingRouter(s), "PUT", "/api/v1/routes", tokenFor(t, "operator", ""),
		mustJSON(t, RoutesPutRequest{Routes: []events.RouteRecord{{Name: "r", Enabled: true, Channels: []string{"telegram"}}}, Version: intPtr(7)}))
	if rr.Code != http.StatusConflict {
		t.Fatalf("stale version: %d, want 409 — a 412 would need a precondition header the client never sent, and a 200 would discard an edit", rr.Code)
	}
	if msg := errorBody(t, rr.Body.Bytes()); !strings.Contains(msg, "reload and reapply") {
		t.Errorf("error = %q, want it to tell the SPA what to do", msg)
	}
}

// A managed route is read-only here, and the refusal must NAME
// server.yaml — "403 forbidden" alone sends an operator looking for a
// permission problem they do not have.
func TestRoutesPutRefusesToEditAManagedRoute(t *testing.T) {
	s := newRoutingStub()
	s.routes = &events.RouteDocument{Routes: []events.RouteRecord{
		{Name: "declared", Enabled: true, Channels: []string{"telegram"}, Managed: true},
	}, Version: 1}
	rr := call(routingRouter(s), "PUT", "/api/v1/routes", tokenFor(t, "operator", ""),
		mustJSON(t, RoutesPutRequest{
			Routes:  []events.RouteRecord{{Name: "declared", Enabled: false, Channels: []string{"telegram"}}},
			Version: intPtr(1),
		}))
	if rr.Code != http.StatusConflict {
		t.Fatalf("editing a managed route: %d, want 409", rr.Code)
	}
	msg := errorBody(t, rr.Body.Bytes())
	if !strings.Contains(msg, "server.yaml") || !strings.Contains(msg, "redeploy") {
		t.Errorf("error = %q, want it to name server.yaml and say what to do instead", msg)
	}
	if s.putCall != 0 {
		t.Error("a refused edit still wrote to the store")
	}
}

// Managed rules survive a SPA write and stay FIRST: order is precedence,
// so a SPA rule with `stop: true` must not be able to shadow a declared
// one.
func TestRoutesPutPreservesManagedRulesFirst(t *testing.T) {
	s := newRoutingStub()
	s.routes = &events.RouteDocument{Routes: []events.RouteRecord{
		{Name: "declared", Enabled: true, Channels: []string{"telegram"}, Managed: true},
		{Name: "old-ui", Enabled: true, Channels: []string{"telegram"}},
	}, Version: 4}

	rr := call(routingRouter(s), "PUT", "/api/v1/routes", tokenFor(t, "operator", ""),
		mustJSON(t, RoutesPutRequest{
			Routes: []events.RouteRecord{
				{Name: "new-ui", Enabled: true, Channels: []string{"telegram"}, Stop: true},
			},
			Version: intPtr(4),
		}))
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
	}

	var resp RoutesResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Routes) != 2 {
		t.Fatalf("stored = %+v, want the managed rule plus the one submitted rule (the replaced UI rule is gone)", resp.Routes)
	}
	if resp.Routes[0].Name != "declared" || !resp.Routes[0].Managed {
		t.Errorf("first stored rule = %+v, want the managed one — a SPA write must not reorder it below a `stop: true` rule", resp.Routes[0])
	}
	if resp.Routes[1].Name != "new-ui" || resp.Routes[1].Managed {
		t.Errorf("second stored rule = %+v, want the submitted rule, not managed", resp.Routes[1])
	}
	if resp.Version != 5 {
		t.Errorf("version = %d, want 5", resp.Version)
	}
}

func TestRoutesPutStampsAudit(t *testing.T) {
	s := newRoutingStub()
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	s.routes = &events.RouteDocument{Routes: []events.RouteRecord{
		{Name: "r", Enabled: true, Channels: []string{"telegram"}, CreatedAt: created},
	}, Version: 1}

	rr := call(routingRouter(s), "PUT", "/api/v1/routes", tokenFor(t, "operator", ""),
		mustJSON(t, RoutesPutRequest{
			Routes: []events.RouteRecord{
				{Name: "r", Enabled: false, Channels: []string{"telegram"}},
				{Name: "fresh", Enabled: true, Channels: []string{"telegram"}},
			},
			Version: intPtr(1),
		}))
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
	}
	var resp RoutesResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.Routes[0].CreatedAt.Equal(created) {
		t.Errorf("edited rule createdAt = %v, want the original %v", resp.Routes[0].CreatedAt, created)
	}
	if resp.Routes[0].UpdatedAt.Equal(created) || resp.Routes[0].UpdatedAt.IsZero() {
		t.Errorf("edited rule updatedAt = %v, want the write's stamp", resp.Routes[0].UpdatedAt)
	}
	if resp.Routes[1].CreatedAt.IsZero() {
		t.Error("a newly added rule has no createdAt")
	}
	// A client cannot forge the managed flag by sending it.
	for _, rec := range resp.Routes {
		if rec.Managed {
			t.Errorf("rule %q came back managed from a SPA write", rec.Name)
		}
	}
}

func TestRoutesPutValidates(t *testing.T) {
	for _, tc := range []struct {
		name string
		rec  events.RouteRecord
		want string
	}{
		{
			// The defect that otherwise produces a green save and no
			// messages: the route matches, enqueues, and fails every
			// delivery permanently.
			name: "dangling channel",
			rec:  events.RouteRecord{Name: "r", Enabled: true, Channels: []string{"ghost"}},
			want: "does not exist",
		},
		{
			name: "no channels",
			rec:  events.RouteRecord{Name: "r", Enabled: true},
			want: "needs at least one channel",
		},
		{
			name: "unknown severity",
			rec:  events.RouteRecord{Name: "r", Enabled: true, Channels: []string{"telegram"}, MinSeverity: "loud"},
			want: "unknown minSeverity",
		},
		{
			name: "inverted range",
			rec: events.RouteRecord{
				Name: "r", Enabled: true, Channels: []string{"telegram"},
				MinSeverity: channel.SeverityError, MaxSeverity: channel.SeverityInfo,
			},
			want: "can never match any event",
		},
		{
			name: "bad cooldown",
			rec:  events.RouteRecord{Name: "r", Enabled: true, Channels: []string{"telegram"}, Cooldown: "15 minutes"},
			want: "invalid cooldown",
		},
		{
			name: "reserved legacy name",
			rec:  events.RouteRecord{Name: "telegram-legacy", Enabled: true, Channels: []string{"telegram"}},
			want: "reserved",
		},
	} {
		s := newRoutingStub()
		rr := call(routingRouter(s), "PUT", "/api/v1/routes", tokenFor(t, "operator", ""),
			mustJSON(t, RoutesPutRequest{Routes: []events.RouteRecord{tc.rec}, Version: intPtr(0)}))
		if rr.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", tc.name, rr.Code)
			continue
		}
		if msg := errorBody(t, rr.Body.Bytes()); !strings.Contains(msg, tc.want) {
			t.Errorf("%s: error = %q, want it to mention %q", tc.name, msg, tc.want)
		}
		if s.putCall != 0 {
			t.Errorf("%s: an invalid table was written", tc.name)
		}
	}
}

func TestRoutesPutMalformedBody(t *testing.T) {
	s := newRoutingStub()
	rr := call(routingRouter(s), "PUT", "/api/v1/routes", tokenFor(t, "operator", ""), []byte(`{"routes":`))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("malformed JSON: %d, want 400", rr.Code)
	}
	if s.putCall != 0 {
		t.Error("a malformed body reached the store")
	}
}

func TestDefaultsGetRendersTheEffectiveFloor(t *testing.T) {
	s := newRoutingStub()
	h := routingRouter(s)

	// Nothing configured: the floor is still named, so an operator can
	// see what the fallback WOULD do before naming a channel.
	rr := call(h, "GET", "/api/v1/defaults", tokenFor(t, "operator", ""), nil)
	var resp DefaultsResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Channel != "" || resp.Managed {
		t.Fatalf("resp = %+v, want an unconfigured fallback", resp)
	}
	if resp.MinSeverity != events.DefaultFallbackMinSeverity {
		t.Errorf("minSeverity = %q, want the effective %q — the catch-all floors at error, not warning, because it is the storm-prone destination", resp.MinSeverity, events.DefaultFallbackMinSeverity)
	}

	s.defaults = &events.DefaultsDocument{Channel: "telegram", MinSeverity: channel.SeverityInfo, Managed: true, Version: 2}
	rr = call(h, "GET", "/api/v1/defaults", tokenFor(t, "operator", ""), nil)
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Channel != "telegram" || resp.MinSeverity != channel.SeverityInfo || !resp.Managed || resp.Version != 2 {
		t.Fatalf("resp = %+v, want the stored managed fallback", resp)
	}
}

func TestDefaultsPut(t *testing.T) {
	s := newRoutingStub()
	h := routingRouter(s)

	// Version required, same reasoning as the routes table.
	if rr := call(h, "PUT", "/api/v1/defaults", tokenFor(t, "operator", ""), []byte(`{"channel":"telegram"}`)); rr.Code != http.StatusBadRequest {
		t.Fatalf("no version: %d, want 400", rr.Code)
	}

	rr := call(h, "PUT", "/api/v1/defaults", tokenFor(t, "operator", ""),
		mustJSON(t, DefaultsPutRequest{Channel: "telegram", Version: intPtr(0)}))
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
	}
	var resp DefaultsResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Channel != "telegram" || resp.Managed || resp.Version != 1 {
		t.Fatalf("resp = %+v, want the UI-set fallback at version 1, not managed", resp)
	}
	if resp.MinSeverity != events.DefaultFallbackMinSeverity {
		t.Errorf("minSeverity = %q, want the effective floor echoed back", resp.MinSeverity)
	}
}

func TestDefaultsPutValidates(t *testing.T) {
	for _, tc := range []struct {
		name string
		body DefaultsPutRequest
		want string
	}{
		{
			name: "dangling channel",
			body: DefaultsPutRequest{Channel: "ghost", Version: intPtr(0)},
			want: "does not exist",
		},
		{
			// What an operator writes when they BELIEVE they configured a
			// fallback. Accepting it means a green save and no fallback.
			name: "floor with no channel",
			body: DefaultsPutRequest{MinSeverity: channel.SeverityInfo, Version: intPtr(0)},
			want: "no fallback channel exists",
		},
		{
			name: "unknown severity",
			body: DefaultsPutRequest{Channel: "telegram", MinSeverity: "loud", Version: intPtr(0)},
			want: "not one of",
		},
	} {
		s := newRoutingStub()
		rr := call(routingRouter(s), "PUT", "/api/v1/defaults", tokenFor(t, "operator", ""), mustJSON(t, tc.body))
		if rr.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", tc.name, rr.Code)
			continue
		}
		if msg := errorBody(t, rr.Body.Bytes()); !strings.Contains(msg, tc.want) {
			t.Errorf("%s: error = %q, want it to mention %q", tc.name, msg, tc.want)
		}
		if s.putCall != 0 {
			t.Errorf("%s: an invalid fallback was written", tc.name)
		}
	}

	// Clearing the fallback (both fields empty) is legitimate.
	s := newRoutingStub()
	s.defaults = &events.DefaultsDocument{Channel: "telegram", Version: 1}
	if rr := call(routingRouter(s), "PUT", "/api/v1/defaults", tokenFor(t, "operator", ""),
		mustJSON(t, DefaultsPutRequest{Version: intPtr(1)})); rr.Code != http.StatusOK {
		t.Errorf("clearing the fallback: %d, want 200", rr.Code)
	}
}

func TestDefaultsPutRefusesAManagedFallback(t *testing.T) {
	s := newRoutingStub()
	s.defaults = &events.DefaultsDocument{Channel: "telegram", Managed: true, Version: 1}
	rr := call(routingRouter(s), "PUT", "/api/v1/defaults", tokenFor(t, "operator", ""),
		mustJSON(t, DefaultsPutRequest{Channel: "webhook", Version: intPtr(1)}))
	if rr.Code != http.StatusConflict {
		t.Fatalf("editing a managed fallback: %d, want 409", rr.Code)
	}
	if msg := errorBody(t, rr.Body.Bytes()); !strings.Contains(msg, "server.yaml") {
		t.Errorf("error = %q, want it to name server.yaml", msg)
	}
	if s.putCall != 0 {
		t.Error("a refused edit still wrote")
	}
}

func TestDefaultsPutStaleVersionIs409(t *testing.T) {
	s := newRoutingStub()
	s.putOK = false
	rr := call(routingRouter(s), "PUT", "/api/v1/defaults", tokenFor(t, "operator", ""),
		mustJSON(t, DefaultsPutRequest{Channel: "telegram", Version: intPtr(9)}))
	if rr.Code != http.StatusConflict {
		t.Fatalf("stale version: %d, want 409", rr.Code)
	}
}

// The preview answers "where would this go" with the same reason strings
// a real ingest produces.
func TestRoutingPreview(t *testing.T) {
	s := newRoutingStub()
	s.table = events.Routing{
		Routes: []events.Route{
			{Name: "db-pager", Enabled: true, Channels: []string{"telegram"}, Sources: []string{"prod-db"}},
			{Name: "crit-only", Enabled: true, Channels: []string{"webhook"}, MinSeverity: channel.SeverityCritical},
		},
		Defaults: events.RoutingDefaults{Channel: "telegram"},
	}
	h := routingRouter(s)

	rr := call(h, "POST", "/api/v1/routes/preview", tokenFor(t, "operator", ""),
		mustJSON(t, RoutingPreviewRequest{Severity: channel.SeverityError, Source: "prod-db", Kind: events.KindBackupFailed}))
	if rr.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rr.Code, rr.Body.String())
	}
	var resp RoutingPreviewResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.Matched || resp.UsedDefault {
		t.Fatalf("resp = %+v, want matched without the fallback", resp)
	}
	if len(resp.Targets) != 1 || resp.Targets[0].Channel != "telegram" || resp.Targets[0].Rule != "db-pager" {
		t.Fatalf("targets = %+v, want telegram via db-pager", resp.Targets)
	}
	if len(resp.Declined) != 1 || resp.Declined[0].Rule != "crit-only" {
		t.Fatalf("declined = %+v, want the crit-only route explaining itself", resp.Declined)
	}
	if !strings.Contains(resp.Declined[0].Reason, "below") {
		t.Errorf("reason = %q, want the gate that stopped it", resp.Declined[0].Reason)
	}

	// An unrouted event shows the fallback, flagged as such.
	rr = call(h, "POST", "/api/v1/routes/preview", tokenFor(t, "operator", ""),
		mustJSON(t, RoutingPreviewRequest{Severity: channel.SeverityError, Source: "something-else"}))
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.UsedDefault || resp.Matched || len(resp.Targets) != 1 {
		t.Fatalf("resp = %+v, want the fallback used and matched=false", resp)
	}
}

// A diagnostic must not change the thing it measures: no delivery row,
// no cooldown started, no dedupe record.
func TestRoutingPreviewHasNoSideEffects(t *testing.T) {
	s := newRoutingStub()
	s.table = events.Routing{Routes: []events.Route{
		{Name: "r", Enabled: true, Channels: []string{"telegram"}},
	}}

	for i := 0; i < 3; i++ {
		rr := call(routingRouter(s), "POST", "/api/v1/routes/preview", tokenFor(t, "operator", ""),
			mustJSON(t, RoutingPreviewRequest{Severity: channel.SeverityCritical}))
		if rr.Code != http.StatusOK {
			t.Fatalf("preview %d: %d %s", i, rr.Code, rr.Body.String())
		}
		var resp RoutingPreviewResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		// A preview that started a cooldown would make the SECOND call
		// report "suppressed" — and would have silenced the next real
		// alert.
		if len(resp.Targets) != 1 {
			t.Fatalf("preview %d: targets = %+v, want one every time; a changing answer means the preview wrote something", i, resp.Targets)
		}
	}
	if s.putCall != 0 {
		t.Errorf("the preview made %d store writes, want 0", s.putCall)
	}
}

// Rejected rather than defaulted, for the same reason the ingest rejects
// it: a typo'd severity fails every gate, so previewing one would return
// "nothing matched" and read as a broken routing table.
func TestRoutingPreviewRejectsAnUnknownSeverity(t *testing.T) {
	h := routingRouter(newRoutingStub())
	for _, sev := range []string{"", "loud", "INFO", "catastrophic"} {
		rr := call(h, "POST", "/api/v1/routes/preview", tokenFor(t, "operator", ""),
			mustJSON(t, RoutingPreviewRequest{Severity: sev}))
		if rr.Code != http.StatusBadRequest {
			t.Errorf("severity %q: %d, want 400", sev, rr.Code)
		}
	}
}

// With nothing configured the preview must say so plainly, not return an
// error and not invent a destination.
func TestRoutingPreviewWithNothingConfigured(t *testing.T) {
	rr := call(routingRouter(newRoutingStub()), "POST", "/api/v1/routes/preview", tokenFor(t, "operator", ""),
		mustJSON(t, RoutingPreviewRequest{Severity: channel.SeverityCritical}))
	if rr.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rr.Code, rr.Body.String())
	}
	if body := rr.Body.String(); strings.Contains(body, "null") {
		t.Errorf("body = %s, want empty arrays rather than null", body)
	}
	var resp RoutingPreviewResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Matched || resp.UsedDefault || len(resp.Targets) != 0 {
		t.Fatalf("resp = %+v, want nothing matched and no targets", resp)
	}
}

func intPtr(i int) *int { return &i }
