// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package registry

import (
	"context"
	"fmt"

	"github.com/simple-container-com/sc-component-notifier/service/internal/events"
)

// ManagedRoute is one declaratively-configured routing rule.
//
// Mirrors api.RouteConfig by hand for the same reason Managed mirrors
// api.ChannelConfig: the service module must not import .../api. Field
// names are identical so the two are greppable together, and the JSON
// names on events.RouteRecord are the actual wire contract between
// them.
type ManagedRoute struct {
	Name        string
	Enabled     bool
	MinSeverity string
	MaxSeverity string
	Sources     []string
	Kinds       []string
	Labels      map[string]string
	Channels    []string
	Stop        bool
	Cooldown    string
}

// LegacyRouteName is events.LegacyRouteName, re-exported so callers in
// this package read naturally. The name lives in events because the
// VALIDATOR there has to reserve the suffix.
func LegacyRouteName(channelName string) string { return events.LegacyRouteName(channelName) }

// SeedRouting reconciles the stored routing table against the
// declaration, on exactly the terms Seed uses for channels.
//
// Managed rules are re-asserted in declaration order and placed FIRST;
// SPA-created rules follow in their stored order. Order is precedence,
// so this is a real decision: server.yaml is the operator's
// authoritative statement, and a SPA rule with `stop: true` must not be
// able to shadow a declared one.
//
// A managed rule that is no longer declared is dropped, for the same
// reason an undeclared managed channel is deleted — a rule removed from
// the config that kept routing would be unexplainable from the config.
func (r *Registry) SeedRouting(ctx context.Context) error {
	now := r.now().UTC()

	doc, err := r.store.GetRoutes(ctx)
	if err != nil {
		return fmt.Errorf("read routing table: %w", err)
	}

	previous := make(map[string]events.RouteRecord, len(doc.Routes))
	spa := make([]events.RouteRecord, 0, len(doc.Routes))
	for _, rec := range doc.Routes {
		previous[rec.Name] = rec
		if !rec.Managed {
			spa = append(spa, rec)
		}
	}

	next := make([]events.RouteRecord, 0, len(r.managedRoutes)+len(spa))
	for _, m := range r.managedRoutes {
		if prev, ok := previous[m.Name]; ok && !prev.Managed {
			// Same collision Seed resolves for channels, resolved the
			// same way and just as loudly: the declaration wins, and
			// the operator is told their SPA rule was replaced rather
			// than left to discover it from a delivery log.
			r.log.Errorf("route %q is declared in server.yaml and also exists as a UI-created route; "+
				"the declaration wins and the UI route is replaced", m.Name)
		}
		rec := events.RouteRecord{
			Name:        m.Name,
			Enabled:     m.Enabled,
			MinSeverity: m.MinSeverity,
			MaxSeverity: m.MaxSeverity,
			Sources:     m.Sources,
			Kinds:       m.Kinds,
			Labels:      m.Labels,
			Channels:    m.Channels,
			Stop:        m.Stop,
			Cooldown:    m.Cooldown,
			Managed:     true,
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if prev, ok := previous[m.Name]; ok && !prev.CreatedAt.IsZero() {
			rec.CreatedAt = prev.CreatedAt
		}
		next = append(next, rec)
	}
	declared := make(map[string]struct{}, len(r.managedRoutes))
	for _, m := range r.managedRoutes {
		declared[m.Name] = struct{}{}
	}
	for _, rec := range spa {
		if _, taken := declared[rec.Name]; taken {
			continue
		}
		next = append(next, rec)
	}

	if routingUnchanged(doc.Routes, next) {
		// Nothing to write. This is the ordinary boot, and skipping the
		// put is what keeps a replica with no write lease from logging
		// a warning on every cold start — and keeps the version stamp
		// from advancing under an operator who has the SPA open.
		return r.seedDefaults(ctx)
	}

	doc.Routes = next
	doc.UpdatedAt = now
	// Unconditional: the declaration is the source of truth and has no
	// read-modify-write to lose. A version check here would make a boot
	// fail because an operator saved a route a moment earlier.
	if _, err := r.store.PutRoutes(ctx, doc, -1); err != nil {
		if r.tolerateSeedWriteFailure("routing table", err) {
			return r.seedDefaults(ctx)
		}
		return fmt.Errorf("seed routing table: %w", err)
	}
	r.log.Infof("routing table seeded: %d managed route(s), %d UI-created route(s)", len(r.managedRoutes), len(next)-len(r.managedRoutes))
	return r.seedDefaults(ctx)
}

func (r *Registry) seedDefaults(ctx context.Context) error {
	doc, err := r.store.GetDefaults(ctx)
	if err != nil {
		return fmt.Errorf("read routing defaults: %w", err)
	}

	if r.managedDefaults == nil {
		// Not declared. A previously-managed block is cleared, for the
		// same reason an undeclared managed channel is deleted; an
		// SPA-set one is left alone.
		if !doc.Managed || (doc.Channel == "" && doc.MinSeverity == "") {
			return nil
		}
		cleared := &events.DefaultsDocument{Version: doc.Version, UpdatedAt: r.now().UTC()}
		if _, err := r.store.PutDefaults(ctx, cleared, -1); err != nil {
			if r.tolerateSeedWriteFailure("routing defaults", err) {
				return nil
			}
			return fmt.Errorf("clear routing defaults: %w", err)
		}
		r.log.Infof("routing defaults were managed but are no longer declared in server.yaml; cleared")
		return nil
	}

	if doc.Managed && doc.Channel == r.managedDefaults.Channel && doc.MinSeverity == r.managedDefaults.MinSeverity {
		return nil
	}
	if !doc.Managed && (doc.Channel != "" || doc.MinSeverity != "") {
		r.log.Errorf("routing defaults are declared in server.yaml and also set in the UI; " +
			"the declaration wins and the UI setting is replaced")
	}
	next := &events.DefaultsDocument{
		Channel:     r.managedDefaults.Channel,
		MinSeverity: r.managedDefaults.MinSeverity,
		Managed:     true,
		Version:     doc.Version,
		UpdatedAt:   r.now().UTC(),
	}
	if _, err := r.store.PutDefaults(ctx, next, -1); err != nil {
		if r.tolerateSeedWriteFailure("routing defaults", err) {
			return nil
		}
		return fmt.Errorf("seed routing defaults: %w", err)
	}
	r.log.Infof("routing defaults seeded: fallback channel %q at or above %q",
		next.Channel, events.RoutingDefaults{Channel: next.Channel, MinSeverity: next.MinSeverity}.ResolvedMinSeverity())
	return nil
}

func routingUnchanged(a, b []events.RouteRecord) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		// CreatedAt/UpdatedAt are excluded: comparing them would make
		// every boot a change and defeat the whole point of the check.
		x, y := a[i], b[i]
		x.CreatedAt, x.UpdatedAt = y.CreatedAt, y.UpdatedAt
		if !routeRecordEqual(x, y) {
			return false
		}
	}
	return true
}

func routeRecordEqual(a, b events.RouteRecord) bool {
	if a.Name != b.Name || a.Enabled != b.Enabled || a.MinSeverity != b.MinSeverity ||
		a.MaxSeverity != b.MaxSeverity || a.Stop != b.Stop || a.Cooldown != b.Cooldown ||
		a.Managed != b.Managed {
		return false
	}
	return stringsEqual(a.Sources, b.Sources) && stringsEqual(a.Kinds, b.Kinds) &&
		stringsEqual(a.Channels, b.Channels) && labelsEqual(a.Labels, b.Labels)
}

func stringsEqual(a, b []string) bool {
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

func labelsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || v != w {
			return false
		}
	}
	return true
}

// Routing returns the complete evaluation table: stored routes in
// precedence order, then one synthesised rule per enabled channel, then
// the fallback.
//
// The synthesised rules are derived HERE, per call, rather than
// materialised into the stored document at seed time. The design doc
// describes seed-time synthesis; deriving them instead is the same
// observable contract — same `<channel>-legacy` names, same gates, same
// SPA visibility via the routing API — with one failure mode removed:
// a channel created, edited or disabled in the SPA after boot can never
// disagree with a stored copy of its own filters. The stored document
// stays purely what an operator wrote.
//
// They come LAST, which is the back-compat rule stated positively: a
// first route added to an existing notifier must not silently stop the
// channels that notifier already had. An operator who does want routes
// to take over writes `stop: true`.
func (r *Registry) Routing(ctx context.Context) (events.Routing, error) {
	doc, err := r.store.GetRoutes(ctx)
	if err != nil {
		return events.Routing{}, fmt.Errorf("read routing table: %w", err)
	}
	defaults, err := r.store.GetDefaults(ctx)
	if err != nil {
		return events.Routing{}, fmt.Errorf("read routing defaults: %w", err)
	}
	legacy, err := r.Routes(ctx)
	if err != nil {
		return events.Routing{}, err
	}

	table := events.Routing{
		Routes:   make([]events.Route, 0, len(doc.Routes)+len(legacy)),
		Defaults: defaults.Defaults(),
	}
	for _, rec := range doc.Routes {
		rt, err := rec.Route()
		if err != nil {
			// A single unparseable cooldown must not take the whole
			// table down with it: the other rules are what the operator
			// is relying on. The rule is DROPPED rather than evaluated
			// with the notifier-wide default, because an override the
			// operator wrote and we silently ignored is the quieter,
			// worse failure. The plugin refuses this at provision time,
			// so reaching here means a SPA write or a hand-edited
			// store.
			r.log.Errorf("route %q is not evaluable and is skipped: %v", rec.Name, err)
			continue
		}
		table.Routes = append(table.Routes, rt)
	}
	for _, rt := range legacy {
		// Named for identity, flagged as legacy so the reason strings
		// keep saying "channel" — see events.Route.Legacy.
		rt.Name = LegacyRouteName(rt.Channel)
		rt.Legacy = true
		table.Routes = append(table.Routes, rt)
	}
	return table, nil
}
