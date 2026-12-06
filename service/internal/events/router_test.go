// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package events

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/simple-container-com/sc-component-notifier/service/internal/channel"
)

// legacyRoute builds the rule the registry synthesises from one
// channel's own filters: named for identity, flagged so its reason
// strings stay the pre-routes wording.
func legacyRoute(name string) Route {
	return Route{Channel: name, Enabled: true, Name: LegacyRouteName(name), Legacy: true}
}

func targetChannels(eval RoutingEvaluation) []string {
	out := make([]string, 0, len(eval.Targets))
	for _, t := range eval.Targets {
		out = append(out, t.Channel)
	}
	return out
}

func equalStrings(a, b []string) bool {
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

// THE P1 definition of done. With no routes and no defaults configured,
// a Route built the pre-routes way must behave exactly as it did: same
// match verdicts, same reason strings, byte for byte.
//
// The reason strings are asserted literally rather than with
// ContainSubstring, because they are rendered in the SPA and quoted in
// publisher logs — rewording one is an observable change, and this test
// is where that gets noticed.
func TestPreRoutesBehaviourIsUnchanged(t *testing.T) {
	channelOnly := Route{Channel: "ops", Enabled: true}

	for _, tc := range []struct {
		name   string
		route  Route
		ev     *Event
		want   bool
		reason string
	}{
		{
			name:   "disabled channel",
			route:  Route{Channel: "ops"},
			ev:     testEvent("e", channel.SeverityError),
			reason: "channel disabled",
		},
		{
			name:   "info below the default floor",
			route:  channelOnly,
			ev:     testEvent("e", channel.SeverityInfo),
			reason: `severity "info" below channel minimum "warning"`,
		},
		{
			name:   "source not allowed",
			route:  Route{Channel: "ops", Enabled: true, Sources: []string{"other"}},
			ev:     testEvent("e", channel.SeverityError),
			reason: `source "my-backup" not in channel allowlist`,
		},
		{
			name:   "kind not allowed",
			route:  Route{Channel: "ops", Enabled: true, Kinds: []string{KindRestoreFailed}},
			ev:     testEvent("e", channel.SeverityError),
			reason: `kind "backup.failed" not in channel allowlist`,
		},
		{
			name:  "error passes",
			route: channelOnly,
			ev:    testEvent("e", channel.SeverityError),
			want:  true,
		},
	} {
		got, reason := tc.route.Matches(tc.ev)
		if got != tc.want {
			t.Errorf("%s: Matches()=%v, want %v", tc.name, got, tc.want)
		}
		if reason != tc.reason {
			t.Errorf("%s: reason = %q, want %q (these strings reach the SPA and publisher logs; rewording one is an observable change)", tc.name, reason, tc.reason)
		}
	}

	// A legacy-synthesised rule must produce the SAME strings — it is
	// the same configuration, just named.
	_, reason := legacyRoute("ops").Matches(testEvent("e", channel.SeverityInfo))
	if reason != `severity "info" below channel minimum "warning"` {
		t.Errorf("a legacy-synthesised rule reworded its reason to %q; the operator configured a CHANNEL filter and must keep reading about a channel", reason)
	}
}

// An empty table delivers nothing and says nothing — not a panic, and
// not a fallback nobody configured.
func TestEmptyTableDeliversNothing(t *testing.T) {
	eval := EvaluateRouting(testEvent("e", channel.SeverityCritical), Routing{})
	if len(eval.Targets) != 0 || eval.Matched || eval.UsedDefault {
		t.Fatalf("empty table: %+v, want no targets and no match", eval)
	}
}

func TestRouteFanOut(t *testing.T) {
	table := Routing{Routes: []Route{
		{Name: "all-hands", Enabled: true, Channels: []string{"telegram", "webhook"}},
	}}
	eval := EvaluateRouting(testEvent("e", channel.SeverityError), table)
	if got := targetChannels(eval); !equalStrings(got, []string{"telegram", "webhook"}) {
		t.Fatalf("targets = %v, want both channels — one event reaching N channels is the reason routes exist", got)
	}
	for _, tgt := range eval.Targets {
		if tgt.Rule != "all-hands" {
			t.Errorf("target %q attributed to rule %q, want the route that matched", tgt.Channel, tgt.Rule)
		}
	}
}

// Two routes naming the same channel must produce ONE delivery, or the
// duplicate-alert incident returns by a new path.
func TestOverlappingRoutesDeliverOncePerChannel(t *testing.T) {
	table := Routing{Routes: []Route{
		{Name: "by-source", Enabled: true, Channels: []string{"ops"}, Sources: []string{"my-backup"}},
		{Name: "by-kind", Enabled: true, Channels: []string{"ops"}, Kinds: []string{KindBackupFailed}},
	}}
	eval := EvaluateRouting(testEvent("e", channel.SeverityError), table)
	if got := targetChannels(eval); !equalStrings(got, []string{"ops"}) {
		t.Fatalf("targets = %v, want exactly one 'ops' — two routes sharing a channel must not double-deliver", got)
	}
	if eval.Targets[0].Rule != "by-source" {
		t.Errorf("rule = %q, want the FIRST matching route to own the target", eval.Targets[0].Rule)
	}
}

// Precedence is declaration order, and `stop` is what makes routes able
// to replace per-channel filters.
func TestStopEndsEvaluation(t *testing.T) {
	table := Routing{Routes: []Route{
		{Name: "pager-only", Enabled: true, Channels: []string{"pager"}, MinSeverity: channel.SeverityCritical, Stop: true},
		{Name: "everything-else", Enabled: true, Channels: []string{"noisy"}},
		legacyRoute("ops"),
	}}

	// A critical hits the stop route and goes NOWHERE else — including
	// not to the channel-derived legacy rule.
	eval := EvaluateRouting(testEvent("e", channel.SeverityCritical), table)
	if got := targetChannels(eval); !equalStrings(got, []string{"pager"}) {
		t.Fatalf("critical targets = %v, want only 'pager' — `stop: true` must end evaluation, including before the legacy rules", got)
	}

	// An error falls through to the later routes, which is the same
	// table doing the additive thing one severity down.
	eval = EvaluateRouting(testEvent("e", channel.SeverityError), table)
	if got := targetChannels(eval); !equalStrings(got, []string{"noisy", "ops"}) {
		t.Fatalf("error targets = %v, want 'noisy' and 'ops' — a non-matching stop route must not end evaluation", got)
	}
}

// Routes are ADDITIVE by default: adding the first route to an existing
// notifier must not silently stop the channels it already had. That is
// the back-compat rule that makes P1 safe to deploy.
func TestRoutesAreAdditiveToLegacyFilters(t *testing.T) {
	table := Routing{Routes: []Route{
		{Name: "new-route", Enabled: true, Channels: []string{"pager"}},
		legacyRoute("ops"),
	}}
	eval := EvaluateRouting(testEvent("e", channel.SeverityError), table)
	if got := targetChannels(eval); !equalStrings(got, []string{"pager", "ops"}) {
		t.Fatalf("targets = %v, want both — an operator's first route must not switch off the channels they already had", got)
	}
}

func TestSeverityCeiling(t *testing.T) {
	route := Route{
		Name: "chat", Enabled: true, Channels: []string{"chat"},
		MinSeverity: channel.SeverityWarning, MaxSeverity: channel.SeverityError,
	}
	for _, tc := range []struct {
		severity string
		want     bool
	}{
		{channel.SeverityInfo, false},
		{channel.SeverityWarning, true},
		{channel.SeverityError, true},
		{channel.SeverityCritical, false},
		// Unknown fails closed at BOTH ends: it ranks 0, which is below
		// any floor.
		{"catastrophic", false},
	} {
		got, reason := route.Matches(testEvent("e", tc.severity))
		if got != tc.want {
			t.Errorf("severity %q: Matches()=%v (%q), want %v", tc.severity, got, reason, tc.want)
		}
		if !got && reason == "" {
			t.Errorf("severity %q: rejected with an empty reason", tc.severity)
		}
	}

	_, reason := route.Matches(testEvent("e", channel.SeverityCritical))
	if want := `severity "critical" above route "chat" maximum "error"`; reason != want {
		t.Errorf("reason = %q, want %q", reason, want)
	}
}

func TestLabelMatching(t *testing.T) {
	route := Route{
		Name: "prod-only", Enabled: true, Channels: []string{"ops"},
		Labels: map[string]string{"env": "prod"},
	}

	ev := testEvent("e", channel.SeverityError)
	ev.Labels = map[string]string{"env": "prod", "region": "eu"}
	if ok, reason := route.Matches(ev); !ok {
		t.Fatalf("matching labels rejected: %q", reason)
	}

	ev.Labels = map[string]string{"env": "staging"}
	ok, reason := route.Matches(ev)
	if ok {
		t.Fatal("env=staging passed a route requiring env=prod")
	}
	if want := `label "env" is "staging", route "prod-only" requires "prod"`; reason != want {
		t.Errorf("reason = %q, want %q", reason, want)
	}

	ev.Labels = nil
	ok, reason = route.Matches(ev)
	if ok {
		t.Fatal("an event with no labels passed a route requiring one")
	}
	if want := `label "env" required by route "prod-only" is absent from the event`; reason != want {
		t.Errorf("reason = %q, want %q", reason, want)
	}
}

// Two failing label gates must produce the SAME reason every time, or
// the SPA's explanation flaps between refreshes.
func TestLabelReasonIsDeterministic(t *testing.T) {
	route := Route{
		Name: "r", Enabled: true, Channels: []string{"ops"},
		Labels: map[string]string{"zeta": "1", "alpha": "2", "mid": "3"},
	}
	ev := testEvent("e", channel.SeverityError)

	_, first := route.Matches(ev)
	for i := 0; i < 50; i++ {
		if _, again := route.Matches(ev); again != first {
			t.Fatalf("reason flapped between %q and %q — a map range would do this, and the SPA would show a different explanation on every refresh", first, again)
		}
	}
	if !strings.Contains(first, `"alpha"`) {
		t.Errorf("reason = %q, want the alphabetically-first label (sorted iteration), got something else", first)
	}
}

// The fallback fires ONLY when nothing matched. This is the
// forge-notifier scar: an event no subscription covered was dropped and
// the send path reported success.
func TestDefaultChannelOnlyWhenNothingMatched(t *testing.T) {
	table := Routing{
		Routes:   []Route{{Name: "db", Enabled: true, Channels: []string{"ops"}, Sources: []string{"prod-db"}}},
		Defaults: RoutingDefaults{Channel: "catch-all"},
	}

	// Source does not match the one route → fallback (error >= the
	// fallback's default floor of error).
	eval := EvaluateRouting(testEvent("e", channel.SeverityError), table)
	if got := targetChannels(eval); !equalStrings(got, []string{"catch-all"}) {
		t.Fatalf("unmatched event targets = %v, want the default channel", got)
	}
	if !eval.UsedDefault || eval.Matched {
		t.Errorf("eval = {matched:%v usedDefault:%v}, want matched=false usedDefault=true", eval.Matched, eval.UsedDefault)
	}
	if eval.Targets[0].Rule != "default" {
		t.Errorf("rule = %q, want %q", eval.Targets[0].Rule, "default")
	}

	// A matching event must NOT also go to the fallback.
	ev := testEvent("e", channel.SeverityError)
	ev.Source = "prod-db"
	eval = EvaluateRouting(ev, table)
	if got := targetChannels(eval); !equalStrings(got, []string{"ops"}) {
		t.Fatalf("matched event targets = %v, want only the route's channel — the fallback is for events NOTHING matched", got)
	}
	if eval.UsedDefault {
		t.Error("usedDefault on an event a route matched")
	}
}

// The fallback's floor is `error`, not `warning`: the catch-all is the
// storm-prone destination.
func TestDefaultChannelHasItsOwnFloor(t *testing.T) {
	table := Routing{Defaults: RoutingDefaults{Channel: "catch-all"}}

	eval := EvaluateRouting(testEvent("e", channel.SeverityWarning), table)
	if len(eval.Targets) != 0 {
		// The two severities are written out rather than interpolated from
		// the constants: this assertion exists to catch a change to
		// DefaultFallbackMinSeverity, and a message built from the thing
		// under test reads "defaults to warning, not warning" in exactly
		// the run where it matters. Caught by the mutation harness.
		t.Fatalf("a warning reached the default channel; its floor is %q, not the per-channel %q (DefaultFallbackMinSeverity = %q)",
			channel.SeverityError, channel.SeverityWarning, DefaultFallbackMinSeverity)
	}
	if len(eval.Decisions) != 1 {
		t.Fatalf("decisions = %v, want one line explaining the drop — a silent drop here IS the forge-notifier scar", eval.Decisions)
	}
	want := `no route matched and severity "warning" is below the default channel minimum "error"`
	if eval.Decisions[0].Reason != want {
		t.Errorf("reason = %q, want %q", eval.Decisions[0].Reason, want)
	}

	// And an operator who wants everything can say so.
	table.Defaults.MinSeverity = channel.SeverityInfo
	eval = EvaluateRouting(testEvent("e", channel.SeverityInfo), table)
	if got := targetChannels(eval); !equalStrings(got, []string{"catch-all"}) {
		t.Fatalf("targets = %v, want the default channel once its floor is lowered to info", got)
	}
}

// A disabled route is skipped entirely — it must not match, and it must
// not claim a channel a later route would have delivered to.
func TestDisabledRouteDoesNotClaimChannels(t *testing.T) {
	table := Routing{Routes: []Route{
		{Name: "off", Channels: []string{"ops"}, Stop: true},
		{Name: "on", Enabled: true, Channels: []string{"ops"}},
	}}
	eval := EvaluateRouting(testEvent("e", channel.SeverityError), table)
	if got := targetChannels(eval); !equalStrings(got, []string{"ops"}) {
		t.Fatalf("targets = %v, want 'ops' from the enabled route — a disabled route must not stop evaluation either", got)
	}
	if eval.Targets[0].Rule != "on" {
		t.Errorf("rule = %q, want %q", eval.Targets[0].Rule, "on")
	}
}

// A declining fan-out route explains itself for EVERY channel it would
// have reached, so the SPA can answer "why did this not arrive here".
func TestDecliningFanOutRouteExplainsEveryChannel(t *testing.T) {
	table := Routing{Routes: []Route{
		{Name: "crit", Channels: []string{"a", "b"}, MinSeverity: channel.SeverityCritical, Enabled: true},
	}}
	eval := EvaluateRouting(testEvent("e", channel.SeverityWarning), table)
	if len(eval.Decisions) != 2 {
		t.Fatalf("decisions = %v, want one per target channel", eval.Decisions)
	}
	got := []string{eval.Decisions[0].Channel, eval.Decisions[1].Channel}
	sort.Strings(got)
	if !equalStrings(got, []string{"a", "b"}) {
		t.Errorf("explained channels = %v, want both", got)
	}
}

func TestRouteCooldownOverrideFirstMatchWins(t *testing.T) {
	ninety := 90 * time.Second
	five := 5 * time.Minute
	table := Routing{Routes: []Route{
		{Name: "first", Enabled: true, Channels: []string{"a"}, Cooldown: &ninety},
		{Name: "second", Enabled: true, Channels: []string{"b"}, Cooldown: &five},
	}}
	eval := EvaluateRouting(testEvent("e", channel.SeverityError), table)
	if eval.Cooldown == nil || *eval.Cooldown != ninety {
		t.Fatalf("cooldown = %v, want the first matching route's override (declaration order is the operator's own precedence)", eval.Cooldown)
	}

	// A route with no override leaves the notifier-wide value in force.
	eval = EvaluateRouting(testEvent("e", channel.SeverityError), Routing{
		Routes: []Route{{Name: "plain", Enabled: true, Channels: []string{"a"}}},
	})
	if eval.Cooldown != nil {
		t.Errorf("cooldown = %v, want nil so the notifier-wide value applies", eval.Cooldown)
	}
}

// The override must actually reach the store's suppression window, not
// merely be reported in the evaluation.
func TestRouteCooldownOverrideIsApplied(t *testing.T) {
	ctx := context.Background()
	st := newTestStore()
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)

	zero := time.Duration(0)
	table := Routing{Routes: []Route{
		{Name: "no-quiet", Enabled: true, Channels: []string{"ops"}, Cooldown: &zero},
	}}
	// A 15-minute notifier-wide cooldown that the route turns off.
	router := NewRouter(st, 15*time.Minute)

	for i, id := range []string{"evt-a", "evt-b"} {
		decisions, err := router.RouteTable(ctx, testEvent(id, channel.SeverityError), table, now.Add(time.Duration(i)*time.Second))
		if err != nil {
			t.Fatalf("RouteTable(%s): %v", id, err)
		}
		if len(decisions) != 1 || !decisions[0].Delivered {
			t.Fatalf("%s: decisions = %+v, want one delivered — `cooldown: 0` on the route must override the notifier-wide quiet period", id, decisions)
		}
	}
}

// RouteTable must write one Delivery row per target channel, and
// attribute each decision to the rule responsible.
func TestRouteTableEnqueuesPerChannel(t *testing.T) {
	ctx := context.Background()
	st := newTestStore()
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)

	table := Routing{Routes: []Route{
		{Name: "fan", Enabled: true, Channels: []string{"telegram", "webhook"}},
	}}
	decisions, err := NewRouter(st, -1).RouteTable(ctx, testEvent("evt-1", channel.SeverityError), table, now)
	if err != nil {
		t.Fatalf("RouteTable: %v", err)
	}
	if len(decisions) != 2 {
		t.Fatalf("decisions = %+v, want one per channel", decisions)
	}
	for _, d := range decisions {
		if !d.Delivered || d.Rule != "fan" {
			t.Errorf("decision %+v, want delivered and attributed to 'fan'", d)
		}
	}

	due, err := st.ListDue(ctx, now, 0)
	if err != nil {
		t.Fatalf("ListDue: %v", err)
	}
	if len(due) != 2 {
		t.Fatalf("queued %d rows, want 2", len(due))
	}
}

// Route() is the pre-routes entry point and must stay exactly
// equivalent to RouteTable with no defaults — every existing caller and
// fixture goes through it.
func TestRouteIsRouteTableWithoutDefaults(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	routes := []Route{{Channel: "ops", Enabled: true}}

	a, err := NewRouter(newTestStore(), -1).Route(ctx, testEvent("e", channel.SeverityError), routes, now)
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	b, err := NewRouter(newTestStore(), -1).RouteTable(ctx, testEvent("e", channel.SeverityError), Routing{Routes: routes}, now)
	if err != nil {
		t.Fatalf("RouteTable: %v", err)
	}
	if len(a) != len(b) {
		t.Fatalf("Route gave %d decisions, RouteTable gave %d", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Errorf("decision %d: Route gave %+v, RouteTable gave %+v", i, a[i], b[i])
		}
	}
}

func TestRouteTargetsAndRuleName(t *testing.T) {
	// A channel-derived rule's single target is its Channel.
	if got := (Route{Channel: "ops"}).Targets(); !equalStrings(got, []string{"ops"}) {
		t.Errorf("Targets() = %v, want [ops]", got)
	}
	// Channels wins when both are set, so a named route never
	// accidentally delivers to a stale Channel value.
	if got := (Route{Channel: "ops", Channels: []string{"a", "b"}}).Targets(); !equalStrings(got, []string{"a", "b"}) {
		t.Errorf("Targets() = %v, want [a b]", got)
	}
	if got := (Route{}).Targets(); len(got) != 0 {
		t.Errorf("Targets() = %v, want empty", got)
	}
	// An unnamed rule borrows the channel's name, so a decision line is
	// never blank.
	if got := (Route{Channel: "ops"}).RuleName(); got != "ops" {
		t.Errorf("RuleName() = %q, want %q", got, "ops")
	}
	if got := (Route{Channel: "ops", Name: "db"}).RuleName(); got != "db" {
		t.Errorf("RuleName() = %q, want %q", got, "db")
	}
}
