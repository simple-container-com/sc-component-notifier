// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package registry

import (
	"context"
	"testing"
	"time"

	"github.com/simple-container-com/sc-component-notifier/service/internal/channel"
	"github.com/simple-container-com/sc-component-notifier/service/internal/events"
	"github.com/simple-container-com/sc-component-notifier/service/internal/storage"
)

// newRoutingFixture is newFixture with the routing declaration attached.
// Separate because managed channels are variadic in the channel fixture
// and routes need to be declared alongside them.
func newRoutingFixture(t *testing.T, routes []ManagedRoute, defaults *events.RoutingDefaults, managed ...Managed) *fixture {
	t.Helper()
	objects := storage.NewInMemoryStore()
	store := events.NewBlobStore(objects, "")
	log := &capturingLog{}
	return &fixture{
		t:       t,
		objects: objects,
		store:   store,
		log:     log,
		reg: New(Config{
			Store:           store,
			Sealer:          testSealer(t),
			Managed:         managed,
			ManagedRoutes:   routes,
			ManagedDefaults: defaults,
			Log:             log,
			Now:             func() time.Time { return time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC) },
		}),
	}
}

func routeNames(recs []events.RouteRecord) []string {
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.Name)
	}
	return out
}

func tableRuleNames(table events.Routing) []string {
	out := make([]string, 0, len(table.Routes))
	for _, r := range table.Routes {
		out = append(out, r.RuleName())
	}
	return out
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// A notifier with no routes declared and none stored must produce a
// table that is exactly today's behaviour: one rule per channel, no
// fallback. This is the registry half of the P1 definition of done.
func TestRoutingWithNothingConfiguredIsChannelsOnly(t *testing.T) {
	f := newRoutingFixture(t, nil, nil, telegramManaged("ops"))
	ctx := context.Background()

	if err := f.reg.Seed(ctx); err != nil {
		t.Fatalf("Seed: %v", err)
	}
	if err := f.reg.SeedRouting(ctx); err != nil {
		t.Fatalf("SeedRouting: %v", err)
	}

	doc, err := f.store.GetRoutes(ctx)
	if err != nil {
		t.Fatalf("GetRoutes: %v", err)
	}
	if len(doc.Routes) != 0 {
		t.Fatalf("stored routes = %v, want none — nothing was declared", routeNames(doc.Routes))
	}
	if doc.Version != 0 {
		t.Errorf("version = %d, want 0 — seeding an empty declaration over an empty table must not write at all", doc.Version)
	}

	table, err := f.reg.Routing(ctx)
	if err != nil {
		t.Fatalf("Routing: %v", err)
	}
	if len(table.Routes) != 1 {
		t.Fatalf("table = %v, want exactly the one channel-derived rule", tableRuleNames(table))
	}
	rt := table.Routes[0]
	if rt.Channel != "ops" || !rt.Legacy || rt.Name != LegacyRouteName("ops") {
		t.Errorf("rule = %+v, want the 'ops' channel flagged Legacy and named %q", rt, LegacyRouteName("ops"))
	}
	if table.Defaults.Configured() {
		t.Error("a fallback channel appeared with nothing declared; the catch-all must be opt-in")
	}
	// And its explanations must still say "channel".
	if _, reason := rt.Matches(testRoutingEvent(channel.SeverityInfo)); reason != `severity "info" below channel minimum "warning"` {
		t.Errorf("reason = %q, want the pre-routes wording", reason)
	}
}

// Declaration order is precedence, and managed rules go first:
// server.yaml is the operator's authoritative statement, so an SPA rule
// with `stop: true` must not be able to shadow a declared one.
func TestSeedRoutingPutsManagedRulesFirst(t *testing.T) {
	declared := []ManagedRoute{
		{Name: "pager", Enabled: true, Channels: []string{"ops"}},
		{Name: "chat", Enabled: true, Channels: []string{"ops"}},
	}
	f := newRoutingFixture(t, declared, nil, telegramManaged("ops"))
	ctx := context.Background()

	// An SPA rule already in the store, written before the declaration
	// existed.
	spa := &events.RouteDocument{Routes: []events.RouteRecord{
		{Name: "ui-rule", Enabled: true, Channels: []string{"ops"}},
	}}
	if ok, err := f.store.PutRoutes(ctx, spa, -1); err != nil || !ok {
		t.Fatalf("seed the SPA rule: (%v, %v)", ok, err)
	}

	if err := f.reg.Seed(ctx); err != nil {
		t.Fatalf("Seed: %v", err)
	}
	if err := f.reg.SeedRouting(ctx); err != nil {
		t.Fatalf("SeedRouting: %v", err)
	}

	doc, err := f.store.GetRoutes(ctx)
	if err != nil {
		t.Fatalf("GetRoutes: %v", err)
	}
	if got := routeNames(doc.Routes); !sameStrings(got, []string{"pager", "chat", "ui-rule"}) {
		t.Fatalf("stored order = %v, want the two declared rules in declaration order then the UI rule — order IS precedence", got)
	}
	if !doc.Routes[0].Managed || !doc.Routes[1].Managed || doc.Routes[2].Managed {
		t.Errorf("managed flags = %v/%v/%v, want true/true/false", doc.Routes[0].Managed, doc.Routes[1].Managed, doc.Routes[2].Managed)
	}

	// The evaluation table appends the channel-derived rules last.
	table, err := f.reg.Routing(ctx)
	if err != nil {
		t.Fatalf("Routing: %v", err)
	}
	if got := tableRuleNames(table); !sameStrings(got, []string{"pager", "chat", "ui-rule", LegacyRouteName("ops")}) {
		t.Fatalf("table order = %v, want the channel-derived rule LAST — a first route must not silently stop the channels the notifier already had", got)
	}
}

// Same collision Seed resolves for channels, resolved the same way and
// just as loudly.
func TestSeedRoutingLogsManagedOverSPACollision(t *testing.T) {
	f := newRoutingFixture(t,
		[]ManagedRoute{{Name: "ops-route", Enabled: true, Channels: []string{"ops"}}},
		nil, telegramManaged("ops"))
	ctx := context.Background()

	spa := &events.RouteDocument{Routes: []events.RouteRecord{
		{Name: "ops-route", Enabled: true, Channels: []string{"ops"}, MinSeverity: channel.SeverityCritical},
	}}
	if ok, err := f.store.PutRoutes(ctx, spa, -1); err != nil || !ok {
		t.Fatalf("seed the SPA rule: (%v, %v)", ok, err)
	}
	if err := f.reg.Seed(ctx); err != nil {
		t.Fatalf("Seed: %v", err)
	}
	if err := f.reg.SeedRouting(ctx); err != nil {
		t.Fatalf("SeedRouting: %v", err)
	}

	if !f.log.contains(f.log.errors, "declared in server.yaml and also exists as a UI-created route") {
		t.Errorf("errors = %v, want the collision logged — the operator must be told their UI rule was replaced, not left to discover it from a delivery log", f.log.errors)
	}

	doc, err := f.store.GetRoutes(ctx)
	if err != nil {
		t.Fatalf("GetRoutes: %v", err)
	}
	if len(doc.Routes) != 1 {
		t.Fatalf("stored routes = %v, want one — the two must not coexist under one name", routeNames(doc.Routes))
	}
	if !doc.Routes[0].Managed || doc.Routes[0].MinSeverity != "" {
		t.Errorf("stored rule = %+v, want the DECLARATION (managed, no minSeverity), not the UI version", doc.Routes[0])
	}
}

// A managed rule removed from the config must stop routing, for the same
// reason an undeclared managed channel is deleted: a rule that kept
// firing would be unexplainable from the config.
func TestSeedRoutingDropsUndeclaredManagedRules(t *testing.T) {
	ctx := context.Background()
	f := newRoutingFixture(t, nil, nil, telegramManaged("ops"))

	stored := &events.RouteDocument{Routes: []events.RouteRecord{
		{Name: "was-declared", Enabled: true, Channels: []string{"ops"}, Managed: true},
		{Name: "ui-rule", Enabled: true, Channels: []string{"ops"}},
	}}
	if ok, err := f.store.PutRoutes(ctx, stored, -1); err != nil || !ok {
		t.Fatalf("seed: (%v, %v)", ok, err)
	}
	if err := f.reg.Seed(ctx); err != nil {
		t.Fatalf("Seed: %v", err)
	}
	if err := f.reg.SeedRouting(ctx); err != nil {
		t.Fatalf("SeedRouting: %v", err)
	}

	doc, err := f.store.GetRoutes(ctx)
	if err != nil {
		t.Fatalf("GetRoutes: %v", err)
	}
	if got := routeNames(doc.Routes); !sameStrings(got, []string{"ui-rule"}) {
		t.Fatalf("stored routes = %v, want only the UI rule — the no-longer-declared managed rule must go", got)
	}
}

// CreatedAt is preserved across re-seeds, so the SPA's audit column does
// not reset on every deploy.
func TestSeedRoutingPreservesCreatedAt(t *testing.T) {
	ctx := context.Background()
	declared := []ManagedRoute{{Name: "pager", Enabled: true, Channels: []string{"ops"}}}
	f := newRoutingFixture(t, declared, nil, telegramManaged("ops"))

	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	stored := &events.RouteDocument{Routes: []events.RouteRecord{
		{
			Name: "pager", Enabled: true, Channels: []string{"ops"}, Managed: true, CreatedAt: created,
			// Differs from the declaration, so the seed must rewrite it.
			MinSeverity: channel.SeverityCritical,
		},
	}}
	if ok, err := f.store.PutRoutes(ctx, stored, -1); err != nil || !ok {
		t.Fatalf("seed: (%v, %v)", ok, err)
	}
	if err := f.reg.SeedRouting(ctx); err != nil {
		t.Fatalf("SeedRouting: %v", err)
	}

	doc, err := f.store.GetRoutes(ctx)
	if err != nil {
		t.Fatalf("GetRoutes: %v", err)
	}
	if !doc.Routes[0].CreatedAt.Equal(created) {
		t.Errorf("createdAt = %v, want the original %v — the audit column must not reset on every deploy", doc.Routes[0].CreatedAt, created)
	}
	if doc.Routes[0].MinSeverity != "" {
		t.Errorf("minSeverity = %q, want the declaration's empty value to have been re-asserted", doc.Routes[0].MinSeverity)
	}
}

// An unchanged boot must not write. This is what keeps a replica with no
// write lease quiet and keeps the version stamp from advancing under an
// operator who has the SPA open.
func TestSeedRoutingSkipsTheWriteWhenUnchanged(t *testing.T) {
	ctx := context.Background()
	declared := []ManagedRoute{{Name: "pager", Enabled: true, Channels: []string{"ops"}, Cooldown: "90s"}}
	f := newRoutingFixture(t, declared, nil, telegramManaged("ops"))

	if err := f.reg.SeedRouting(ctx); err != nil {
		t.Fatalf("first SeedRouting: %v", err)
	}
	first, err := f.store.GetRoutes(ctx)
	if err != nil {
		t.Fatalf("GetRoutes: %v", err)
	}
	if first.Version != 1 {
		t.Fatalf("version after the first seed = %d, want 1", first.Version)
	}

	// Three more cold boots with the same declaration.
	for i := 0; i < 3; i++ {
		if err := f.reg.SeedRouting(ctx); err != nil {
			t.Fatalf("re-seed %d: %v", i, err)
		}
	}
	again, err := f.store.GetRoutes(ctx)
	if err != nil {
		t.Fatalf("GetRoutes: %v", err)
	}
	if again.Version != 1 {
		t.Errorf("version after three identical re-seeds = %d, want 1 — an unchanged boot must not write, or an operator with the SPA open gets a spurious conflict on every deploy", again.Version)
	}
}

func TestSeedDefaults(t *testing.T) {
	ctx := context.Background()
	f := newRoutingFixture(t, nil,
		&events.RoutingDefaults{Channel: "ops", MinSeverity: channel.SeverityError},
		telegramManaged("ops"))

	if err := f.reg.Seed(ctx); err != nil {
		t.Fatalf("Seed: %v", err)
	}
	if err := f.reg.SeedRouting(ctx); err != nil {
		t.Fatalf("SeedRouting: %v", err)
	}

	doc, err := f.store.GetDefaults(ctx)
	if err != nil {
		t.Fatalf("GetDefaults: %v", err)
	}
	if doc.Channel != "ops" || doc.MinSeverity != channel.SeverityError || !doc.Managed {
		t.Fatalf("defaults = %+v, want the declared managed fallback", doc)
	}
	// The effective floor is logged, because an operator who omits
	// minSeverity needs to know it is `error` and not `warning`.
	if !f.log.contains(f.log.infos, "routing defaults seeded") {
		t.Errorf("infos = %v, want the effective floor logged", f.log.infos)
	}

	table, err := f.reg.Routing(ctx)
	if err != nil {
		t.Fatalf("Routing: %v", err)
	}
	if !table.Defaults.Configured() || table.Defaults.Channel != "ops" {
		t.Errorf("table defaults = %+v, want the stored fallback to reach the evaluator", table.Defaults)
	}

	// Idempotent.
	before := doc.Version
	if err := f.reg.SeedRouting(ctx); err != nil {
		t.Fatalf("re-seed: %v", err)
	}
	after, err := f.store.GetDefaults(ctx)
	if err != nil {
		t.Fatalf("GetDefaults: %v", err)
	}
	if after.Version != before {
		t.Errorf("version moved from %d to %d on an identical re-seed", before, after.Version)
	}
}

func TestSeedDefaultsClearsAPreviouslyManagedBlock(t *testing.T) {
	ctx := context.Background()
	// Nothing declared now.
	f := newRoutingFixture(t, nil, nil, telegramManaged("ops"))

	if ok, err := f.store.PutDefaults(ctx, &events.DefaultsDocument{Channel: "ops", Managed: true}, -1); err != nil || !ok {
		t.Fatalf("seed the managed defaults: (%v, %v)", ok, err)
	}
	if err := f.reg.SeedRouting(ctx); err != nil {
		t.Fatalf("SeedRouting: %v", err)
	}

	doc, err := f.store.GetDefaults(ctx)
	if err != nil {
		t.Fatalf("GetDefaults: %v", err)
	}
	if doc.Channel != "" || doc.Managed {
		t.Fatalf("defaults = %+v, want cleared — a fallback removed from the config that kept catching events would be unexplainable from the config", doc)
	}
	if !f.log.contains(f.log.infos, "no longer declared") {
		t.Errorf("infos = %v, want the clear logged", f.log.infos)
	}
}

// An SPA-set fallback is the operator's own, and an empty declaration is
// not a statement about it.
func TestSeedDefaultsLeavesAnSPASetFallbackAlone(t *testing.T) {
	ctx := context.Background()
	f := newRoutingFixture(t, nil, nil, telegramManaged("ops"))

	if ok, err := f.store.PutDefaults(ctx, &events.DefaultsDocument{Channel: "ops"}, -1); err != nil || !ok {
		t.Fatalf("seed the SPA defaults: (%v, %v)", ok, err)
	}
	if err := f.reg.SeedRouting(ctx); err != nil {
		t.Fatalf("SeedRouting: %v", err)
	}

	doc, err := f.store.GetDefaults(ctx)
	if err != nil {
		t.Fatalf("GetDefaults: %v", err)
	}
	if doc.Channel != "ops" {
		t.Fatalf("defaults = %+v, want the UI-set fallback untouched", doc)
	}
}

func TestSeedDefaultsLogsAnSPACollision(t *testing.T) {
	ctx := context.Background()
	f := newRoutingFixture(t, nil, &events.RoutingDefaults{Channel: "ops"}, telegramManaged("ops"))

	if ok, err := f.store.PutDefaults(ctx, &events.DefaultsDocument{Channel: "other"}, -1); err != nil || !ok {
		t.Fatalf("seed the SPA defaults: (%v, %v)", ok, err)
	}
	if err := f.reg.SeedRouting(ctx); err != nil {
		t.Fatalf("SeedRouting: %v", err)
	}

	if !f.log.contains(f.log.errors, "declared in server.yaml and also set in the UI") {
		t.Errorf("errors = %v, want the collision logged", f.log.errors)
	}
	doc, err := f.store.GetDefaults(ctx)
	if err != nil {
		t.Fatalf("GetDefaults: %v", err)
	}
	if doc.Channel != "ops" || !doc.Managed {
		t.Errorf("defaults = %+v, want the declaration to have won", doc)
	}
}

// One unparseable cooldown must not take the whole table down with it —
// the other rules are what the operator is relying on. The rule is
// DROPPED rather than evaluated with the notifier-wide default, because
// an override the operator wrote and we silently ignored is the quieter,
// worse failure.
func TestRoutingDropsAnUnevaluableRuleLoudly(t *testing.T) {
	ctx := context.Background()
	f := newRoutingFixture(t, nil, nil, telegramManaged("ops"))

	// Only reachable via a hand-edited store or a SPA write that bypassed
	// validation; the plugin refuses this at provision time.
	stored := &events.RouteDocument{Routes: []events.RouteRecord{
		{Name: "broken", Enabled: true, Channels: []string{"ops"}, Cooldown: "15 minutes"},
		{Name: "fine", Enabled: true, Channels: []string{"ops"}},
	}}
	if ok, err := f.store.PutRoutes(ctx, stored, -1); err != nil || !ok {
		t.Fatalf("seed: (%v, %v)", ok, err)
	}
	if err := f.reg.Seed(ctx); err != nil {
		t.Fatalf("Seed: %v", err)
	}

	table, err := f.reg.Routing(ctx)
	if err != nil {
		t.Fatalf("Routing must not fail because ONE rule is unevaluable: %v", err)
	}
	if got := tableRuleNames(table); !sameStrings(got, []string{"fine", LegacyRouteName("ops")}) {
		t.Fatalf("table = %v, want the broken rule dropped and the rest intact", got)
	}
	if !f.log.contains(f.log.errors, `route "broken" is not evaluable`) {
		t.Errorf("errors = %v, want the dropped rule logged — a silent drop is exactly the failure mode P1 exists to end", f.log.errors)
	}
}

// A channel disabled in the SPA after boot must be reflected on the next
// evaluation. This is why the channel-derived rules are DERIVED per call
// rather than materialised into the stored document at seed time.
func TestRoutingReflectsAChannelChangedAfterBoot(t *testing.T) {
	ctx := context.Background()
	f := newRoutingFixture(t, nil, nil, telegramManaged("ops"))

	if err := f.reg.Seed(ctx); err != nil {
		t.Fatalf("Seed: %v", err)
	}
	if err := f.reg.SeedRouting(ctx); err != nil {
		t.Fatalf("SeedRouting: %v", err)
	}
	table, err := f.reg.Routing(ctx)
	if err != nil {
		t.Fatalf("Routing: %v", err)
	}
	if len(table.Routes) != 1 || !table.Routes[0].Enabled {
		t.Fatalf("table = %+v, want one enabled channel-derived rule", table.Routes)
	}

	// Disable the channel the way the SPA does, with no re-seed.
	rec, err := f.store.GetChannel(ctx, "ops")
	if err != nil {
		t.Fatalf("GetChannel: %v", err)
	}
	rec.Enabled = false
	if err := f.store.PutChannel(ctx, rec); err != nil {
		t.Fatalf("PutChannel: %v", err)
	}

	table, err = f.reg.Routing(ctx)
	if err != nil {
		t.Fatalf("Routing: %v", err)
	}
	if len(table.Routes) != 1 || table.Routes[0].Enabled {
		t.Fatalf("table = %+v, want the rule to have followed the channel's disable with no re-seed — a stored copy of a channel's own filters can disagree with the channel", table.Routes)
	}
}

// Every declared route must survive the config-tier validator, so a
// declaration the plugin accepted cannot produce a table the service
// refuses.
func TestSeededManagedRoutesValidate(t *testing.T) {
	ctx := context.Background()
	declared := []ManagedRoute{
		{Name: "pager", Enabled: true, Channels: []string{"ops"}, MinSeverity: channel.SeverityCritical, Stop: true},
		{
			Name: "chat", Enabled: true, Channels: []string{"ops"}, MaxSeverity: channel.SeverityError, Cooldown: "2m",
			Labels: map[string]string{"env": "prod"},
		},
	}
	f := newRoutingFixture(t, declared, &events.RoutingDefaults{Channel: "ops"}, telegramManaged("ops"))

	if err := f.reg.Seed(ctx); err != nil {
		t.Fatalf("Seed: %v", err)
	}
	if err := f.reg.SeedRouting(ctx); err != nil {
		t.Fatalf("SeedRouting: %v", err)
	}

	doc, err := f.store.GetRoutes(ctx)
	if err != nil {
		t.Fatalf("GetRoutes: %v", err)
	}
	defaults, err := f.store.GetDefaults(ctx)
	if err != nil {
		t.Fatalf("GetDefaults: %v", err)
	}
	known := map[string]struct{}{"ops": {}}
	if err := events.ValidateRouteTable(doc.Routes, defaults.Defaults(), known); err != nil {
		t.Fatalf("the seeded table fails the validator the SPA writes go through: %v", err)
	}
}

// A replica with no write lease must not fail its boot over a seed it is
// not responsible for. Same condition as the 2026-11-24 crash loop that
// Seed already guards, reached through the routing seed instead.
func TestSeedRoutingToleratesANonWritableReplica(t *testing.T) {
	ctx := context.Background()
	log := &capturingLog{}
	reg := New(Config{
		Store:           events.NewBlobStore(notWritableStore{storage.NewInMemoryStore()}, ""),
		Sealer:          testSealer(t),
		ManagedRoutes:   []ManagedRoute{{Name: "pager", Enabled: true, Channels: []string{"ops"}}},
		ManagedDefaults: &events.RoutingDefaults{Channel: "ops"},
		Log:             log,
		Now:             func() time.Time { return time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC) },
	})

	if err := reg.SeedRouting(ctx); err != nil {
		t.Fatalf("SeedRouting on a replica with no write lease returned an error: %v — the boot must continue, because the writer replica owns the seed", err)
	}
	if !log.contains(log.warns, "routing table") {
		t.Errorf("warns = %v, want the tolerated write failure warned about (neither routine nor an error)", log.warns)
	}
	// And the defaults seed must be reached too, not short-circuited by
	// the tolerated table failure.
	if !log.contains(log.warns, "routing defaults") {
		t.Errorf("warns = %v, want the defaults seed to have been attempted as well", log.warns)
	}
	if len(log.errors) != 0 {
		t.Errorf("errors = %v, want none — a lease refusal is not an error condition", log.errors)
	}
}

func testRoutingEvent(severity string) *events.Event {
	return &events.Event{
		ID: "evt-1", Source: "my-backup", Kind: events.KindBackupFailed,
		Subject: "forge-conductor", Severity: severity, Title: "backup failed",
	}
}
