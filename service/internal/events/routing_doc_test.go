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

// A store that has never held a routing table must read as an EMPTY
// table, not as an error. Every stack deployed before P1 is in exactly
// this state, and a boot that failed on the missing blob would be an
// outage caused by adding a feature nobody configured.
func TestRoutingDocumentsAbsentReadAsEmpty(t *testing.T) {
	ctx := context.Background()
	st := newTestStore()

	doc, err := st.GetRoutes(ctx)
	if err != nil {
		t.Fatalf("GetRoutes on a store that never held one: %v — every pre-P1 stack is in this state", err)
	}
	if doc == nil || len(doc.Routes) != 0 || doc.Version != 0 {
		t.Fatalf("GetRoutes = %+v, want an empty document at version 0", doc)
	}

	defaults, err := st.GetDefaults(ctx)
	if err != nil {
		t.Fatalf("GetDefaults on a store that never held one: %v", err)
	}
	if defaults == nil || defaults.Channel != "" || defaults.Version != 0 {
		t.Fatalf("GetDefaults = %+v, want an empty document at version 0", defaults)
	}
	if defaults.Defaults().Configured() {
		t.Error("an absent defaults document reports a configured fallback")
	}
}

func TestPutRoutesStampsVersion(t *testing.T) {
	ctx := context.Background()
	st := newTestStore()
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)

	doc := &RouteDocument{
		Routes:    []RouteRecord{{Name: "ops", Enabled: true, Channels: []string{"telegram"}}},
		UpdatedAt: now,
	}
	ok, err := st.PutRoutes(ctx, doc, 0)
	if err != nil || !ok {
		t.Fatalf("PutRoutes(expect 0) = (%v, %v), want (true, nil)", ok, err)
	}
	if doc.Version != 1 {
		t.Errorf("in-memory document version = %d, want 1 — the caller needs the new stamp to make a second write", doc.Version)
	}

	read, err := st.GetRoutes(ctx)
	if err != nil {
		t.Fatalf("GetRoutes: %v", err)
	}
	if read.Version != 1 || len(read.Routes) != 1 || read.Routes[0].Name != "ops" {
		t.Fatalf("round-trip = %+v, want version 1 holding the 'ops' route", read)
	}
}

// The optimistic check is why two operators with the SPA open cannot
// silently discard each other's rules.
func TestPutRoutesRefusesStaleVersion(t *testing.T) {
	ctx := context.Background()
	st := newTestStore()

	first := &RouteDocument{Routes: []RouteRecord{{Name: "a", Enabled: true, Channels: []string{"c"}}}}
	if ok, err := st.PutRoutes(ctx, first, 0); err != nil || !ok {
		t.Fatalf("first put = (%v, %v)", ok, err)
	}

	// A second writer who read version 0 before the first write lands.
	stale := &RouteDocument{Routes: []RouteRecord{{Name: "b", Enabled: true, Channels: []string{"c"}}}}
	ok, err := st.PutRoutes(ctx, stale, 0)
	if err != nil {
		t.Fatalf("a version conflict must not be an error (the caller renders a 409, not a 500): %v", err)
	}
	if ok {
		t.Fatal("a write against a stale version was accepted — this is the lost-update that discards an operator's rule")
	}

	read, err := st.GetRoutes(ctx)
	if err != nil {
		t.Fatalf("GetRoutes: %v", err)
	}
	if len(read.Routes) != 1 || read.Routes[0].Name != "a" {
		t.Fatalf("stored table = %+v, want the first writer's table untouched", read.Routes)
	}

	// Re-read, re-apply: the ordinary SPA retry must succeed.
	stale.Version = read.Version
	if ok, err := st.PutRoutes(ctx, stale, read.Version); err != nil || !ok {
		t.Fatalf("reapply at the current version = (%v, %v), want (true, nil)", ok, err)
	}
}

// -1 is the seeder's unconditional write: the declaration is the source
// of truth and has no read-modify-write to lose, so a boot must not fail
// because an operator saved a route a moment earlier.
func TestPutRoutesUnconditional(t *testing.T) {
	ctx := context.Background()
	st := newTestStore()

	if ok, err := st.PutRoutes(ctx, &RouteDocument{Routes: []RouteRecord{{Name: "a", Enabled: true, Channels: []string{"c"}}}}, 0); err != nil || !ok {
		t.Fatalf("seed put = (%v, %v)", ok, err)
	}
	// Deliberately the WRONG version.
	forced := &RouteDocument{Routes: []RouteRecord{{Name: "declared", Enabled: true, Channels: []string{"c"}}}}
	if ok, err := st.PutRoutes(ctx, forced, -1); err != nil || !ok {
		t.Fatalf("unconditional put = (%v, %v), want (true, nil)", ok, err)
	}
	read, err := st.GetRoutes(ctx)
	if err != nil {
		t.Fatalf("GetRoutes: %v", err)
	}
	if len(read.Routes) != 1 || read.Routes[0].Name != "declared" {
		t.Fatalf("stored table = %+v, want the unconditional write to have landed", read.Routes)
	}
	if read.Version != 2 {
		t.Errorf("version = %d, want 2 — an unconditional write still advances the stamp, so a concurrent SPA reader is told to reload", read.Version)
	}
}

func TestPutDefaultsVersioning(t *testing.T) {
	ctx := context.Background()
	st := newTestStore()

	doc := &DefaultsDocument{Channel: "catch-all", Managed: true}
	if ok, err := st.PutDefaults(ctx, doc, 0); err != nil || !ok {
		t.Fatalf("PutDefaults = (%v, %v)", ok, err)
	}
	if doc.Version != 1 {
		t.Errorf("version = %d, want 1", doc.Version)
	}

	if ok, err := st.PutDefaults(ctx, &DefaultsDocument{Channel: "other"}, 0); err != nil || ok {
		t.Fatalf("stale PutDefaults = (%v, %v), want (false, nil)", ok, err)
	}

	read, err := st.GetDefaults(ctx)
	if err != nil {
		t.Fatalf("GetDefaults: %v", err)
	}
	if read.Channel != "catch-all" || !read.Managed || read.Version != 1 {
		t.Fatalf("round-trip = %+v, want the managed catch-all at version 1", read)
	}
}

// The declared string is stored verbatim, so a round-trip through the
// SPA shows the operator what they wrote.
func TestRouteRecordCooldownRoundTripsAsWritten(t *testing.T) {
	ctx := context.Background()
	st := newTestStore()

	doc := &RouteDocument{Routes: []RouteRecord{
		{Name: "ops", Enabled: true, Channels: []string{"c"}, Cooldown: "90s"},
	}}
	if ok, err := st.PutRoutes(ctx, doc, 0); err != nil || !ok {
		t.Fatalf("PutRoutes = (%v, %v)", ok, err)
	}
	read, err := st.GetRoutes(ctx)
	if err != nil {
		t.Fatalf("GetRoutes: %v", err)
	}
	if got := read.Routes[0].Cooldown; got != "90s" {
		t.Errorf("cooldown = %q, want %q — a parsed duration would redisplay as \"1m30s\" and look like the notifier edited the operator's config", got, "90s")
	}

	d, err := read.Routes[0].ResolvedCooldown()
	if err != nil {
		t.Fatalf("ResolvedCooldown: %v", err)
	}
	if d == nil || *d != 90*time.Second {
		t.Errorf("ResolvedCooldown = %v, want 90s", d)
	}
}

func TestRouteRecordResolvedCooldown(t *testing.T) {
	// Unset: no override, no error.
	d, err := RouteRecord{Name: "r"}.ResolvedCooldown()
	if err != nil || d != nil {
		t.Errorf("unset = (%v, %v), want (nil, nil) so the notifier-wide value applies", d, err)
	}

	// Explicit zero is a STATEMENT: no quiet period.
	d, err = RouteRecord{Name: "r", Cooldown: "0"}.ResolvedCooldown()
	if err != nil {
		t.Fatalf(`Cooldown "0": %v`, err)
	}
	if d == nil || *d != 0 {
		t.Errorf(`Cooldown "0" = %v, want a non-nil zero — "no quiet period" and "no override" are different statements`, d)
	}

	// Unparseable is an ERROR, not a silent nil.
	if _, err := (RouteRecord{Name: "r", Cooldown: "15 minutes"}).ResolvedCooldown(); err == nil {
		t.Error("an unparseable cooldown was accepted; falling back to the notifier-wide value would silence a route written to suppress nothing")
	}
}

func TestRouteRecordRouteConversion(t *testing.T) {
	rec := RouteRecord{
		Name: "db", Enabled: true,
		MinSeverity: channel.SeverityError, MaxSeverity: channel.SeverityCritical,
		Sources: []string{"prod-db"}, Kinds: []string{KindBackupFailed},
		Labels:   map[string]string{"env": "prod"},
		Channels: []string{"pager"}, Stop: true, Cooldown: "2m",
		Managed: true,
	}
	rt, err := rec.Route()
	if err != nil {
		t.Fatalf("Route(): %v", err)
	}
	if rt.Name != "db" || !rt.Enabled || rt.MinSeverity != channel.SeverityError ||
		rt.MaxSeverity != channel.SeverityCritical || !rt.Stop {
		t.Errorf("Route() = %+v, want every gate carried over", rt)
	}
	if rt.Legacy {
		t.Error("a stored route converted to a rule flagged itself Legacy; its reason strings would then say \"channel\" for a route the operator named")
	}
	if rt.Cooldown == nil || *rt.Cooldown != 2*time.Minute {
		t.Errorf("cooldown = %v, want 2m", rt.Cooldown)
	}
	if !equalStrings(rt.Channels, []string{"pager"}) || !equalStrings(rt.Targets(), []string{"pager"}) {
		t.Errorf("targets = %v, want [pager]", rt.Targets())
	}

	// An unparseable cooldown fails the conversion rather than producing
	// a rule with the wrong quiet period.
	if _, err := (RouteRecord{Name: "r", Cooldown: "nope", Channels: []string{"c"}}).Route(); err == nil {
		t.Error("Route() accepted an unparseable cooldown")
	}
}

func TestRouteRecordValidate(t *testing.T) {
	valid := func() RouteRecord {
		return RouteRecord{Name: "ops", Enabled: true, Channels: []string{"telegram"}}
	}
	if err := valid().Validate(); err != nil {
		t.Fatalf("the minimal valid route was rejected: %v", err)
	}

	for _, tc := range []struct {
		name string
		rec  RouteRecord
		want string
	}{
		{
			name: "no name",
			rec:  RouteRecord{Enabled: true, Channels: []string{"c"}},
			want: "every route needs a name",
		},
		{
			name: "padded name",
			rec:  RouteRecord{Name: "ops ", Enabled: true, Channels: []string{"c"}},
			want: "leading or trailing whitespace",
		},
		{
			name: "unknown minSeverity",
			rec:  RouteRecord{Name: "r", MinSeverity: "catastrophic", Channels: []string{"c"}},
			want: "unknown minSeverity",
		},
		{
			name: "unknown maxSeverity",
			rec:  RouteRecord{Name: "r", MaxSeverity: "meh", Channels: []string{"c"}},
			want: "unknown maxSeverity",
		},
		{
			name: "inverted range",
			rec:  RouteRecord{Name: "r", MinSeverity: channel.SeverityError, MaxSeverity: channel.SeverityWarning, Channels: []string{"c"}},
			want: "can never match any event",
		},
		{
			name: "empty source entry",
			rec:  RouteRecord{Name: "r", Sources: []string{""}, Channels: []string{"c"}},
			want: "empty entry in sources",
		},
		{
			name: "empty kind entry",
			rec:  RouteRecord{Name: "r", Kinds: []string{""}, Channels: []string{"c"}},
			want: "empty entry in kinds",
		},
		{
			name: "empty label key",
			rec:  RouteRecord{Name: "r", Labels: map[string]string{"": "x"}, Channels: []string{"c"}},
			want: "empty label key",
		},
		{
			name: "no channels",
			rec:  RouteRecord{Name: "r"},
			want: "needs at least one channel",
		},
		{
			name: "empty channel entry",
			rec:  RouteRecord{Name: "r", Channels: []string{""}},
			want: "empty entry in channels",
		},
		{
			name: "duplicate channel",
			rec:  RouteRecord{Name: "r", Channels: []string{"c", "c"}},
			want: `lists channel "c" twice`,
		},
		{
			name: "bad cooldown",
			rec:  RouteRecord{Name: "r", Channels: []string{"c"}, Cooldown: "soon"},
			want: "invalid cooldown",
		},
		{
			name: "reserved suffix",
			rec:  RouteRecord{Name: "ops-legacy", Channels: []string{"c"}},
			want: "reserved",
		},
	} {
		err := tc.rec.Validate()
		if err == nil {
			t.Errorf("%s: accepted, want rejected", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %q, want it to mention %q", tc.name, err, tc.want)
		}
	}

	// Equal min and max is a single-severity route, which is legitimate.
	eq := valid()
	eq.MinSeverity, eq.MaxSeverity = channel.SeverityError, channel.SeverityError
	if err := eq.Validate(); err != nil {
		t.Errorf("a single-severity route (min == max) was rejected: %v", err)
	}
}

func TestValidateRouteTableCrossRuleInvariants(t *testing.T) {
	known := map[string]struct{}{"telegram": {}}

	dup := []RouteRecord{
		{Name: "ops", Enabled: true, Channels: []string{"telegram"}},
		{Name: "ops", Enabled: true, Channels: []string{"telegram"}},
	}
	err := ValidateRouteTable(dup, RoutingDefaults{}, known)
	if err == nil || !strings.Contains(err.Error(), "duplicate route name") {
		t.Errorf("duplicate names: err = %v, want a duplicate-name rejection — the name identifies which rule fired", err)
	}

	dangling := []RouteRecord{{Name: "ops", Enabled: true, Channels: []string{"nope"}}}
	err = ValidateRouteTable(dangling, RoutingDefaults{}, known)
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("dangling channel: err = %v, want a rejection — such a route matches, enqueues and fails every delivery permanently, so the operator sees config and no messages", err)
	}

	// nil knownChannels skips the reference check (the plugin validates
	// before the channel set exists).
	if err := ValidateRouteTable(dangling, RoutingDefaults{}, nil); err != nil {
		t.Errorf("nil knownChannels must skip the reference check: %v", err)
	}

	if err := ValidateRouteTable([]RouteRecord{{Name: "ops", Enabled: true, Channels: []string{"telegram"}}}, RoutingDefaults{Channel: "telegram"}, known); err != nil {
		t.Errorf("a valid table was rejected: %v", err)
	}
}

func TestValidateDefaults(t *testing.T) {
	known := map[string]struct{}{"telegram": {}}

	if err := ValidateDefaults(RoutingDefaults{}, known); err != nil {
		t.Errorf("empty defaults (the state of every pre-P1 stack) were rejected: %v", err)
	}
	if err := ValidateDefaults(RoutingDefaults{Channel: "telegram"}, known); err != nil {
		t.Errorf("a named existing channel was rejected: %v", err)
	}

	// A floor with no channel is what an operator writes when they
	// BELIEVE they configured a fallback.
	err := ValidateDefaults(RoutingDefaults{MinSeverity: channel.SeverityInfo}, known)
	if err == nil || !strings.Contains(err.Error(), "no fallback channel exists") {
		t.Errorf("minSeverity without a channel: err = %v, want a rejection", err)
	}

	err = ValidateDefaults(RoutingDefaults{Channel: "telegram", MinSeverity: "loud"}, known)
	if err == nil || !strings.Contains(err.Error(), "not one of") {
		t.Errorf("unknown minSeverity: err = %v, want a rejection", err)
	}

	err = ValidateDefaults(RoutingDefaults{Channel: "gone"}, known)
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("dangling default channel: err = %v, want a rejection", err)
	}
}

func TestLegacyRouteName(t *testing.T) {
	if got := LegacyRouteName("ops"); got != "ops-legacy" {
		t.Errorf("LegacyRouteName = %q, want %q — the SPA and the delivery log label synthesised rules by this name", got, "ops-legacy")
	}
	// And the validator must reserve exactly what this produces, or a
	// stored rule could collide with a synthesised one.
	if err := (RouteRecord{Name: LegacyRouteName("ops"), Channels: []string{"c"}}).Validate(); err == nil {
		t.Error("the name LegacyRouteName produces is accepted as a stored route name; two different gates would then share one name")
	}
}
