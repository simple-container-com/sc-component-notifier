// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package notifier

import (
	"time"

	"github.com/pkg/errors"
)

// RouteConfig declares one routing rule: which events it matches and
// which channels they fan out to.
//
// Routes are the primary routing mechanism, and they exist because the
// per-channel filters on ChannelConfig cannot express the two things an
// operator asks for first:
//
//   - one event reaching SEVERAL channels (a Telegram chat and an
//     incident webhook) without duplicating the filter on each;
//   - a rule that ENDS evaluation, so "page the on-call for critical
//     database events and do not also post them to the noisy channel"
//     is one declaration rather than a filter on every other channel.
//
// Per-channel filters keep working untouched — see the legacy synthesis
// in the service's registry — so adding routes to an existing notifier
// is additive, never a cutover.
type RouteConfig struct {
	// Name identifies the route in the SPA, in the preview output and in
	// the delivery log's reason strings. Unique within a notifier.
	//
	// Required. A route with no name is unreviewable: the one question
	// an operator asks of a routing table is "which rule sent me this",
	// and an anonymous rule cannot answer it.
	Name string `json:"name" yaml:"name"`

	// Enabled defaults to TRUE when omitted, which is why it is a
	// pointer. A declared route that silently did nothing because the
	// operator did not also write `enabled: true` would be the
	// silence failure this component exists to prevent.
	Enabled *bool `json:"enabled,omitempty" yaml:"enabled,omitempty"`

	// Match is the gate. An empty match matches EVERY event at or above
	// DefaultMinSeverity — the same default a channel with no
	// `minSeverity` gets, so the two mechanisms do not disagree.
	Match RouteMatch `json:"match,omitempty" yaml:"match,omitempty"`

	// Channels are the delivery targets. One event → N channels.
	//
	// Required and non-empty: a route with no channels matches events
	// and delivers them nowhere, which is indistinguishable from a
	// broken notifier. Every name must be a channel this notifier
	// knows, and the plugin refuses a dangling reference at provision
	// time rather than at the first alert.
	Channels []string `json:"channels" yaml:"channels"`

	// Stop ends evaluation when this route matches: no later route is
	// considered, and the per-channel legacy filters (which the
	// registry appends after the configured routes) are not reached
	// either.
	//
	// This is the ONLY way to make routes fully replace per-channel
	// filters, and it is deliberately explicit. The alternative —
	// legacy filters switching themselves off as soon as one route
	// exists — would mean an operator's first route silently stopped
	// every channel they already had.
	Stop bool `json:"stop,omitempty" yaml:"stop,omitempty"`

	// Cooldown overrides the notifier-wide quiet period for events this
	// route matches, as a Go duration ("0" disables it).
	//
	// The suppression key is per (source, subject, kind) and is shared
	// by every route, so when two matching routes both declare an
	// override the FIRST one in declaration order wins. That is the
	// operator's own precedence order, which is the only tie-break that
	// does not need a second concept.
	Cooldown string `json:"cooldown,omitempty" yaml:"cooldown,omitempty"`
}

// RouteMatch is a route's gate. Every populated field must pass; an
// empty field is "any".
type RouteMatch struct {
	// MinSeverity is the floor, defaulting to DefaultMinSeverity
	// (`warning`) exactly as a channel's does. `info` is therefore
	// opt-in here too.
	MinSeverity string `json:"minSeverity,omitempty" yaml:"minSeverity,omitempty"`

	// MaxSeverity is an optional ceiling, for the "send warnings to the
	// chat channel and criticals only to the pager" shape. Empty means
	// no ceiling.
	MaxSeverity string `json:"maxSeverity,omitempty" yaml:"maxSeverity,omitempty"`

	// Sources restricts the route to these publishing stacks. Empty
	// means any source.
	Sources []string `json:"sources,omitempty" yaml:"sources,omitempty"`

	// Kinds restricts the route to these event kinds. Empty means any
	// kind.
	Kinds []string `json:"kinds,omitempty" yaml:"kinds,omitempty"`

	// Labels requires every listed key to be present on the event with
	// the listed value. Publisher-supplied labels are otherwise never
	// interpreted by the notifier; this is the one place they are read,
	// and only for equality.
	Labels map[string]string `json:"labels,omitempty" yaml:"labels,omitempty"`
}

// RoutingDefaults names the channel that catches events no route
// matched — the "nothing was subscribed to this, but somebody should
// still see it" case.
//
// This is the direct answer to the forge-notifier scar. There, an event
// that matched no subscription was simply dropped, the send path
// reported success, and the gap was invisible for months. A default
// channel makes the fallback a DECLARED destination instead of a silent
// drop.
//
// It is opt-in rather than on-by-default because the fleet's existing
// notifiers have no such channel, and inventing one would change the
// delivery behaviour of every deployed stack on upgrade.
type RoutingDefaults struct {
	// Channel receives events no route matched. Empty disables the
	// fallback entirely, which is the default and is byte-identical to
	// the pre-routes behaviour.
	Channel string `json:"channel,omitempty" yaml:"channel,omitempty"`

	// MinSeverity floors the fallback, defaulting to
	// DefaultFallbackMinSeverity (`error`) — NOT to `warning`.
	//
	// The default channel is a catch-all, so it is the one most likely
	// to be storm-prone; defaulting it to `error` means an unrouted
	// warning is dropped (and visible as such in the delivery log)
	// rather than paging somebody. An operator who wants everything can
	// write `minSeverity: info`.
	MinSeverity string `json:"minSeverity,omitempty" yaml:"minSeverity,omitempty"`
}

// DefaultFallbackMinSeverity is the floor for the default channel. See
// RoutingDefaults.MinSeverity for why it is stricter than
// DefaultMinSeverity.
const DefaultFallbackMinSeverity = SeverityError

// ResolvedEnabled applies the omitted-means-true rule.
func (r RouteConfig) ResolvedEnabled() bool { return r.Enabled == nil || *r.Enabled }

// ResolvedMinSeverity applies the default.
func (r RouteConfig) ResolvedMinSeverity() string {
	if r.Match.MinSeverity == "" {
		return DefaultMinSeverity
	}
	return r.Match.MinSeverity
}

// ResolvedCooldown parses the override. Returns (0, false) when the
// route declares none.
func (r RouteConfig) ResolvedCooldown() (time.Duration, bool, error) {
	if r.Cooldown == "" {
		return 0, false, nil
	}
	d, err := time.ParseDuration(r.Cooldown)
	if err != nil {
		return 0, false, errors.Errorf("route %q has an invalid `cooldown` %q — expected a Go duration such as \"15m\" or \"0\"", r.Name, r.Cooldown)
	}
	return d, true, nil
}

// Validate checks one route declaration.
//
// Every failure here fails the PROVISION, for the reason
// ChannelsEnvJSON gives: a routing table that cannot be evaluated means
// events are accepted and delivered nowhere, and parse time is the last
// moment an operator is still reading the output.
func (r RouteConfig) Validate() error {
	if r.Name == "" {
		return errors.Errorf("every entry in `routes` needs a `name` (it is how the SPA, the preview and the delivery log identify the rule)")
	}
	if _, ok := SeverityOrder[r.ResolvedMinSeverity()]; !ok {
		return errors.Errorf("route %q has unknown `match.minSeverity` %q — expected one of %s/%s/%s/%s",
			r.Name, r.Match.MinSeverity, SeverityInfo, SeverityWarning, SeverityError, SeverityCritical)
	}
	if r.Match.MaxSeverity != "" {
		if _, ok := SeverityOrder[r.Match.MaxSeverity]; !ok {
			return errors.Errorf("route %q has unknown `match.maxSeverity` %q — expected one of %s/%s/%s/%s",
				r.Name, r.Match.MaxSeverity, SeverityInfo, SeverityWarning, SeverityError, SeverityCritical)
		}
		// An inverted range matches NOTHING, so the route is dead
		// config. Refused rather than accepted, because a rule that
		// cannot fire looks identical in the SPA to one that can.
		if SeverityRank(r.Match.MaxSeverity) < SeverityRank(r.ResolvedMinSeverity()) {
			return errors.Errorf("route %q has `match.maxSeverity: %s` below `match.minSeverity: %s`, so it can never match any event",
				r.Name, r.Match.MaxSeverity, r.ResolvedMinSeverity())
		}
	}
	for _, s := range r.Match.Kinds {
		if s == "" {
			return errors.Errorf("route %q has an empty entry in `match.kinds`", r.Name)
		}
	}
	for _, s := range r.Match.Sources {
		if s == "" {
			return errors.Errorf("route %q has an empty entry in `match.sources`", r.Name)
		}
	}
	for k := range r.Match.Labels {
		if k == "" {
			return errors.Errorf("route %q has an empty key in `match.labels`", r.Name)
		}
	}
	if len(r.Channels) == 0 {
		return errors.Errorf("route %q needs at least one entry in `channels` — a route that matches events and names no destination accepts alerts and delivers them nowhere", r.Name)
	}
	seen := make(map[string]struct{}, len(r.Channels))
	for _, c := range r.Channels {
		if c == "" {
			return errors.Errorf("route %q has an empty entry in `channels`", r.Name)
		}
		if _, dup := seen[c]; dup {
			return errors.Errorf("route %q lists channel %q twice", r.Name, c)
		}
		seen[c] = struct{}{}
	}
	if _, _, err := r.ResolvedCooldown(); err != nil {
		return err
	}
	return nil
}

// ResolvedMinSeverity applies DefaultFallbackMinSeverity.
func (d RoutingDefaults) ResolvedMinSeverity() string {
	if d.MinSeverity == "" {
		return DefaultFallbackMinSeverity
	}
	return d.MinSeverity
}

// Configured reports whether a fallback channel is actually named.
func (d RoutingDefaults) Configured() bool { return d.Channel != "" }

// Validate checks the defaults block.
func (d RoutingDefaults) Validate() error {
	if _, ok := SeverityOrder[d.ResolvedMinSeverity()]; !ok {
		return errors.Errorf("`defaults.minSeverity` is %q, which is not one of %s/%s/%s/%s",
			d.MinSeverity, SeverityInfo, SeverityWarning, SeverityError, SeverityCritical)
	}
	// A severity floor with no channel is the shape an operator writes
	// when they believe they configured a fallback. Refused, because the
	// deploy would otherwise succeed and the fallback would not exist.
	if d.Channel == "" && d.MinSeverity != "" {
		return errors.Errorf("`defaults.minSeverity` is set but `defaults.channel` is empty, so no fallback channel exists — name the channel, or drop the block")
	}
	return nil
}

// ValidateRoutes checks a whole routing table, including the two
// cross-entry rules: names are unique, and every referenced channel
// exists.
//
// knownChannels may be nil, in which case the dangling-reference check
// is skipped — the SPA path calls it that way when it is validating a
// route against a channel set it has already read.
func ValidateRoutes(routes []RouteConfig, defaults RoutingDefaults, knownChannels map[string]struct{}) error {
	seen := make(map[string]struct{}, len(routes))
	for _, r := range routes {
		if err := r.Validate(); err != nil {
			return err
		}
		if _, dup := seen[r.Name]; dup {
			return errors.Errorf("duplicate route name %q in `routes` — names are how the delivery log identifies which rule fired and must be unique", r.Name)
		}
		seen[r.Name] = struct{}{}

		if knownChannels == nil {
			continue
		}
		for _, c := range r.Channels {
			if _, ok := knownChannels[c]; !ok {
				// THE defect this check exists for. A route naming a
				// channel that does not exist evaluates fine, matches
				// events, enqueues deliveries, and every one of them
				// fails permanently against a missing channel — so the
				// operator sees a configured route, a green deploy, and
				// no messages.
				return errors.Errorf("route %q routes to channel %q, which is not declared in `channels` — declare it, or correct the name", r.Name, c)
			}
		}
	}
	if err := defaults.Validate(); err != nil {
		return err
	}
	if defaults.Configured() && knownChannels != nil {
		if _, ok := knownChannels[defaults.Channel]; !ok {
			return errors.Errorf("`defaults.channel` is %q, which is not declared in `channels` — declare it, or correct the name", defaults.Channel)
		}
	}
	return nil
}
