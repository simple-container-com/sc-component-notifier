// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package events

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/simple-container-com/sc-component-notifier/service/internal/channel"
)

// Route is one routing rule: a gate, and the channels events that pass
// it are delivered to.
//
// Built from either a managed RouteConfig, an SPA-created route record,
// or synthesised from one channel's own filters (see the registry), so
// the gate logic has exactly one implementation regardless of origin.
//
// Every field added for P1 is ADDITIVE and zero-valued-means-today:
// an empty Name reads as a channel-derived rule, an empty Channels
// falls back to the single Channel, a zero Stop keeps evaluation going
// and a nil Cooldown defers to the notifier-wide quiet period. A Route
// built the pre-routes way therefore behaves exactly as it did.
type Route struct {
	// Channel is the single delivery target of a channel-derived rule.
	// Named routes use Channels instead; see Targets.
	Channel     string
	MinSeverity string
	Sources     []string
	Kinds       []string
	Enabled     bool

	// Name identifies the rule in decisions, previews and the delivery
	// log. Empty for a route derived directly from one channel, which
	// is why the reason strings fall back to the word "channel".
	Name string

	// Legacy marks a rule synthesised from one channel's own filters.
	//
	// It is separate from Name on purpose. Such a rule needs a stable
	// IDENTITY for the SPA and the delivery log ("<channel>-legacy"),
	// but its reason strings must keep saying "channel", because that
	// is what the operator configured and what the pre-routes notifier
	// said — byte for byte. Overloading Name would have coupled the two
	// and changed every existing explanation.
	Legacy bool

	// MaxSeverity is an optional ceiling. Empty means no ceiling.
	MaxSeverity string

	// Labels requires each key to be present on the event with this
	// exact value. The only place publisher-supplied labels are read.
	Labels map[string]string

	// Channels is the fan-out target set. When empty, Channel is the
	// sole target.
	Channels []string

	// Stop ends evaluation when this route matches: later routes —
	// including the channel-derived legacy rules the registry appends
	// last — are not considered.
	Stop bool

	// Cooldown overrides the notifier-wide quiet period for events this
	// route matches. Nil means no override; a non-nil zero means "no
	// quiet period", which is a different statement.
	Cooldown *time.Duration
}

// Targets returns the channels this route delivers to.
func (r Route) Targets() []string {
	if len(r.Channels) > 0 {
		return r.Channels
	}
	if r.Channel == "" {
		return nil
	}
	return []string{r.Channel}
}

// RuleName is how the route identifies itself in a decision. A
// channel-derived route has no name of its own, so it borrows the
// channel's — a decision line with a blank rule is unreadable.
func (r Route) RuleName() string {
	if r.Name != "" {
		return r.Name
	}
	return r.Channel
}

// describe names the thing that rejected an event, so the reason
// strings read correctly for both origins — "channel" for a
// channel-derived rule (unchanged, byte for byte, from the pre-routes
// wording the SPA already renders) and `route "x"` for a declared one.
func (r Route) describe() string {
	if r.Name != "" && !r.Legacy {
		return fmt.Sprintf("route %q", r.Name)
	}
	return "channel"
}

// Matches reports whether ev should be delivered to this route, and why
// not when it should not.
//
// The reason string is returned rather than logged because "it was not
// delivered and here is which gate stopped it" is the single most
// useful thing the SPA can show. A boolean here would mean every
// non-delivery looked identical to a broken notifier.
func (r Route) Matches(ev *Event) (bool, string) {
	if !r.Enabled {
		return false, r.describe() + " disabled"
	}

	min := r.MinSeverity
	if min == "" {
		min = channel.SeverityWarning
	}
	// Both ranks come from the same map, so an unknown severity on
	// EITHER side ranks 0 and fails the comparison — closed, not open.
	if channel.SeverityRank(ev.Severity) < channel.SeverityRank(min) {
		return false, fmt.Sprintf("severity %q below %s minimum %q", ev.Severity, r.describe(), min)
	}
	// The ceiling is checked with the SAME rank lookup, so an unknown
	// MaxSeverity ranks 0 and rejects everything. Fail-closed is wrong
	// for a ceiling in the abstract, but a route with a typo'd
	// maxSeverity is a misconfiguration the plugin already refuses at
	// provision time; a route that silently widened to "no ceiling"
	// would deliver criticals to a channel the operator fenced off.
	if r.MaxSeverity != "" && channel.SeverityRank(ev.Severity) > channel.SeverityRank(r.MaxSeverity) {
		return false, fmt.Sprintf("severity %q above %s maximum %q", ev.Severity, r.describe(), r.MaxSeverity)
	}
	if len(r.Sources) > 0 && !contains(r.Sources, ev.Source) {
		return false, fmt.Sprintf("source %q not in %s allowlist", ev.Source, r.describe())
	}
	if len(r.Kinds) > 0 && !contains(r.Kinds, ev.Kind) {
		return false, fmt.Sprintf("kind %q not in %s allowlist", ev.Kind, r.describe())
	}
	// Iterated in sorted key order so the reason string for an event
	// failing two label gates is stable. A map range here would make
	// the SPA's explanation flap between refreshes.
	for _, k := range sortedKeys(r.Labels) {
		want := r.Labels[k]
		got, ok := ev.Labels[k]
		if !ok {
			return false, fmt.Sprintf("label %q required by %s is absent from the event", k, r.describe())
		}
		if got != want {
			return false, fmt.Sprintf("label %q is %q, %s requires %q", k, got, r.describe(), want)
		}
	}
	return true, ""
}

func contains(haystack []string, needle string) bool {
	for _, h := range haystack {
		if h == needle {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// RoutingDefaults names the channel that catches events no route
// matched. Hand-mirrored from the api module's RoutingDefaults — the
// service must not import api (it would drag in SC core and the Pulumi
// SDK), and the JSON field names below are the wire contract between
// the two, which is what keeps them from drifting silently.
type RoutingDefaults struct {
	Channel     string `json:"channel,omitempty"`
	MinSeverity string `json:"minSeverity,omitempty"`
}

// DefaultChannelMinSeverity is the floor a channel (or a route) with no
// declared minSeverity gets: `warning`, so `info` is opt-in. Named here
// so the handlers can render the EFFECTIVE value rather than the empty
// literal — showing "" in the SPA is how an operator concludes `info`
// is delivered when it is not.
const DefaultChannelMinSeverity = channel.SeverityWarning

// DefaultFallbackMinSeverity floors the default channel at `error`, not
// at `warning`: the catch-all is the storm-prone destination, so an
// unrouted warning is dropped (visibly, in the delivery log) rather
// than paged. Mirrors api.DefaultFallbackMinSeverity.
const DefaultFallbackMinSeverity = channel.SeverityError

// ResolvedMinSeverity applies the fallback floor.
func (d RoutingDefaults) ResolvedMinSeverity() string {
	if d.MinSeverity == "" {
		return DefaultFallbackMinSeverity
	}
	return d.MinSeverity
}

// Configured reports whether a fallback channel is actually named.
func (d RoutingDefaults) Configured() bool { return d.Channel != "" }

// Routing is the complete table: ordered rules plus the optional
// fallback. Order IS precedence, and the registry's ordering decision
// (managed, then SPA-created, then channel-derived legacy) is
// documented there.
type Routing struct {
	Routes   []Route
	Defaults RoutingDefaults
}

// RouteDecision records what happened to one (event, channel) pair.
type RouteDecision struct {
	Channel   string
	Delivered bool   // a Delivery row was enqueued
	Reason    string // why not, when Delivered is false

	// Rule names the route responsible for this line — which rule
	// delivered it, or which rule rejected it. Empty only for a
	// channel-derived rule on an unnamed channel.
	Rule string `json:"rule,omitempty"`
}

// Router turns an accepted event into delivery rows.
type Router struct {
	store    Store
	cooldown time.Duration
}

// NewRouter builds a router. A zero cooldown uses DefaultCooldown; pass
// a negative value to disable suppression entirely (tests do).
func NewRouter(store Store, cooldown time.Duration) *Router {
	if cooldown == 0 {
		cooldown = DefaultCooldown
	}
	return &Router{store: store, cooldown: cooldown}
}

// Route fans ev out across routes with no fallback channel.
//
// This is the pre-routes entry point, kept because it IS the P1
// definition of done: with nothing configured, routing must behave
// byte-identically to the version that had no concept of a routing
// table. Every existing caller and fixture goes through here unchanged.
func (r *Router) Route(ctx context.Context, ev *Event, routes []Route, now time.Time) ([]RouteDecision, error) {
	return r.RouteTable(ctx, ev, Routing{Routes: routes}, now)
}

// RouteTable evaluates the full table — ordered rules, stop semantics
// and the default-channel fallback — and writes one Delivery row per
// distinct target channel.
//
// The cooldown is checked ONCE for the event, not per channel: the
// suppression question is "has this source/subject/kind already been
// reported recently", and asking it per channel would let a flapping
// service through once for every configured channel.
func (r *Router) RouteTable(ctx context.Context, ev *Event, table Routing, now time.Time) ([]RouteDecision, error) {
	eval := EvaluateRouting(ev, table)

	decisions := make([]RouteDecision, 0, len(eval.Decisions)+len(eval.Targets))
	decisions = append(decisions, eval.Decisions...)
	if len(eval.Targets) == 0 {
		return decisions, nil
	}

	cooldown := r.cooldown
	if eval.Cooldown != nil {
		cooldown = *eval.Cooldown
	}
	if cooldown > 0 {
		key := CooldownKey(ev.Source, ev.Subject, ev.Kind)
		active, err := r.store.CooldownActive(ctx, key, cooldown, now)
		if err != nil {
			return nil, fmt.Errorf("cooldown check: %w", err)
		}
		if active {
			for _, t := range eval.Targets {
				decisions = append(decisions, RouteDecision{
					Channel: t.Channel,
					Rule:    t.Rule,
					Reason:  fmt.Sprintf("suppressed: %s already reported within %s", key, cooldown),
				})
			}
			return decisions, nil
		}
	}

	for _, t := range eval.Targets {
		d := &Delivery{
			ID:        DeliveryID(ev.ID, t.Channel),
			EventID:   ev.ID,
			Channel:   t.Channel,
			Event:     *ev,
			CreatedAt: now,
		}
		if err := r.store.PutDelivery(ctx, d); err != nil {
			return nil, fmt.Errorf("enqueue delivery for channel %q: %w", t.Channel, err)
		}
		decisions = append(decisions, RouteDecision{Channel: t.Channel, Rule: t.Rule, Delivered: true})
	}
	return decisions, nil
}

// RouteTarget is one channel an event is bound for, and the rule that
// put it there.
type RouteTarget struct {
	Channel string `json:"channel"`
	Rule    string `json:"rule"`
}

// RoutingEvaluation is the pure, side-effect-free result of running a
// table against an event: where it would go, why the other rules
// declined, and which cooldown applies.
//
// Separated from RouteTable so the routing-preview API can answer "what
// would happen to this event" without a store, without writing a
// delivery row and without starting a cooldown. A preview that shared
// the delivery path would be the worst kind of diagnostic: one that
// changes the thing it measures.
type RoutingEvaluation struct {
	Targets   []RouteTarget   `json:"targets"`
	Decisions []RouteDecision `json:"declined,omitempty"`

	// Matched reports whether any route matched, as distinct from
	// whether anything will be delivered — the fallback fires on the
	// former, and conflating them would make a matched-but-suppressed
	// event ALSO go to the default channel.
	Matched bool `json:"matched"`

	// UsedDefault reports that the fallback channel supplied the only
	// target.
	UsedDefault bool `json:"usedDefault,omitempty"`

	// Cooldown is the winning per-route override, or nil for the
	// notifier-wide value.
	Cooldown *time.Duration `json:"-"`
}

// EvaluateRouting runs the table against ev without touching the store.
func EvaluateRouting(ev *Event, table Routing) RoutingEvaluation {
	eval := RoutingEvaluation{
		Targets:   make([]RouteTarget, 0, len(table.Routes)),
		Decisions: make([]RouteDecision, 0, len(table.Routes)),
	}
	// Deduped so an event matched by two routes that share a channel
	// still produces ONE delivery row for it. The alternative is the
	// duplicate-alert failure the whole store layer is built to avoid.
	claimed := make(map[string]struct{}, len(table.Routes))

	// The gates run before any cooldown so a fully-filtered event never
	// starts a quiet period. Otherwise an `info` event nothing is
	// subscribed to would silence the `error` that follows it 30
	// seconds later.
	for _, rt := range table.Routes {
		ok, reason := rt.Matches(ev)
		if !ok {
			// One line per target, so a fan-out route that declined
			// explains itself for every channel it would have reached.
			// With a single target this is identical to the pre-routes
			// output.
			for _, c := range rt.Targets() {
				eval.Decisions = append(eval.Decisions, RouteDecision{Channel: c, Rule: rt.RuleName(), Reason: reason})
			}
			continue
		}
		eval.Matched = true
		if rt.Cooldown != nil && eval.Cooldown == nil {
			// First matching override wins. That is the operator's own
			// declaration order, which is the only tie-break that does
			// not need a second concept.
			eval.Cooldown = rt.Cooldown
		}
		for _, c := range rt.Targets() {
			if _, dup := claimed[c]; dup {
				continue
			}
			claimed[c] = struct{}{}
			eval.Targets = append(eval.Targets, RouteTarget{Channel: c, Rule: rt.RuleName()})
		}
		if rt.Stop {
			break
		}
	}

	// The fallback fires only when NOTHING matched. This is the direct
	// answer to the forge-notifier scar, where an event no subscription
	// covered was dropped and the send path reported success.
	if !eval.Matched && table.Defaults.Configured() {
		min := table.Defaults.ResolvedMinSeverity()
		rule := "default"
		if channel.SeverityRank(ev.Severity) < channel.SeverityRank(min) {
			eval.Decisions = append(eval.Decisions, RouteDecision{
				Channel: table.Defaults.Channel,
				Rule:    rule,
				Reason:  fmt.Sprintf("no route matched and severity %q is below the default channel minimum %q", ev.Severity, min),
			})
		} else {
			eval.UsedDefault = true
			eval.Targets = append(eval.Targets, RouteTarget{Channel: table.Defaults.Channel, Rule: rule})
		}
	}
	return eval
}
