// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package events

import (
	"fmt"
	"strings"
	"time"

	"github.com/simple-container-com/sc-component-notifier/service/internal/channel"
)

// RouteRecord is one stored routing rule.
//
// Hand-mirrored from the api module's RouteConfig (the service must not
// import api), with the two fields that only exist at rest:
//
//   - Managed marks a rule asserted from server.yaml. Managed rules are
//     re-asserted on every boot and refused to SPA writers, exactly as
//     managed channels are, so "which wins" never arises.
//   - CreatedAt/UpdatedAt are the SPA's audit columns.
//
// Cooldown is kept as the DECLARED STRING rather than a parsed
// duration, so a round-trip through the SPA shows the operator what
// they wrote ("90s", not "1m30s") and so one unparseable value cannot
// make the whole document unreadable.
type RouteRecord struct {
	Name        string            `json:"name"`
	Enabled     bool              `json:"enabled"`
	MinSeverity string            `json:"minSeverity,omitempty"`
	MaxSeverity string            `json:"maxSeverity,omitempty"`
	Sources     []string          `json:"sources,omitempty"`
	Kinds       []string          `json:"kinds,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Channels    []string          `json:"channels"`
	Stop        bool              `json:"stop,omitempty"`
	Cooldown    string            `json:"cooldown,omitempty"`

	Managed   bool      `json:"managed"`
	CreatedAt time.Time `json:"createdAt,omitempty"`
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
}

// ResolvedCooldown parses the declared override. Returns nil when the
// rule declares none.
//
// An unparseable value is an error rather than a silent nil: silently
// falling back to the notifier-wide cooldown would mean a route the
// operator wrote to suppress nothing suppressed for fifteen minutes.
func (r RouteRecord) ResolvedCooldown() (*time.Duration, error) {
	if r.Cooldown == "" {
		return nil, nil
	}
	d, err := time.ParseDuration(r.Cooldown)
	if err != nil {
		return nil, fmt.Errorf("route %q has an invalid cooldown %q: %w", r.Name, r.Cooldown, err)
	}
	return &d, nil
}

// Route converts the record into an evaluable rule.
func (r RouteRecord) Route() (Route, error) {
	cooldown, err := r.ResolvedCooldown()
	if err != nil {
		return Route{}, err
	}
	return Route{
		Name:        r.Name,
		Enabled:     r.Enabled,
		MinSeverity: r.MinSeverity,
		MaxSeverity: r.MaxSeverity,
		Sources:     r.Sources,
		Kinds:       r.Kinds,
		Labels:      r.Labels,
		Channels:    r.Channels,
		Stop:        r.Stop,
		Cooldown:    cooldown,
	}, nil
}

// RouteDocument is the whole routing table as one stored object.
//
// One document rather than one object per route, because evaluation
// needs the table IN ORDER and order is the precedence rule: assembling
// it from N independently-written objects would make "which route came
// first" depend on a listing, and a listing has no order the operator
// chose. The table is also tiny and single-writer, so a document is the
// cheaper shape in every dimension.
type RouteDocument struct {
	Routes []RouteRecord `json:"routes"`

	// Version is the optimistic-concurrency stamp. A writer passes the
	// version it read; a mismatch means somebody else wrote in between
	// and the write is refused rather than applied blind. Two operators
	// with the SPA open is the ordinary case, and last-write-wins over
	// a whole table silently discards one of their rules.
	Version int `json:"version"`

	UpdatedAt time.Time `json:"updatedAt,omitempty"`
}

// DefaultsDocument is the fallback-channel configuration at rest.
type DefaultsDocument struct {
	Channel     string `json:"channel,omitempty"`
	MinSeverity string `json:"minSeverity,omitempty"`

	// Managed marks defaults asserted from server.yaml.
	Managed bool `json:"managed"`

	Version   int       `json:"version"`
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
}

// Defaults projects the document onto the evaluator's view.
func (d DefaultsDocument) Defaults() RoutingDefaults {
	return RoutingDefaults{Channel: d.Channel, MinSeverity: d.MinSeverity}
}

// Validate checks one stored rule.
//
// Deliberately the same rule set as api.RouteConfig.Validate, mirrored
// by hand for the same reason the types are. Two copies is a real cost,
// and it is paid on purpose: the plugin must refuse bad config at
// provision time (while an operator is still reading output) and the
// SPA must refuse a bad write at request time (where there is no
// provision to fail). A shared implementation would require the service
// to import api, which drags SC core and the Pulumi SDK into a Lambda.
//
// The messages name the JSON field names the SPA posts, not the YAML
// keys the plugin reads, because this is the error an SPA user sees.
func (r RouteRecord) Validate() error {
	if r.Name == "" {
		return fmt.Errorf("every route needs a name")
	}
	if strings.TrimSpace(r.Name) != r.Name {
		// Leading/trailing space makes two visually identical rules
		// distinct, and the name is the delivery log's identifier.
		return fmt.Errorf("route name %q has leading or trailing whitespace", r.Name)
	}
	min := r.MinSeverity
	if min == "" {
		min = channel.SeverityWarning
	}
	if !channel.KnownSeverity(min) {
		return fmt.Errorf("route %q has unknown minSeverity %q — expected one of info, warning, error, critical", r.Name, r.MinSeverity)
	}
	if r.MaxSeverity != "" {
		if !channel.KnownSeverity(r.MaxSeverity) {
			return fmt.Errorf("route %q has unknown maxSeverity %q — expected one of info, warning, error, critical", r.Name, r.MaxSeverity)
		}
		if channel.SeverityRank(r.MaxSeverity) < channel.SeverityRank(min) {
			return fmt.Errorf("route %q has maxSeverity %q below minSeverity %q, so it can never match any event", r.Name, r.MaxSeverity, min)
		}
	}
	for _, s := range r.Sources {
		if s == "" {
			return fmt.Errorf("route %q has an empty entry in sources", r.Name)
		}
	}
	for _, k := range r.Kinds {
		if k == "" {
			return fmt.Errorf("route %q has an empty entry in kinds", r.Name)
		}
	}
	for k := range r.Labels {
		if k == "" {
			return fmt.Errorf("route %q has an empty label key", r.Name)
		}
	}
	if len(r.Channels) == 0 {
		return fmt.Errorf("route %q needs at least one channel — a route that matches events and names no destination accepts alerts and delivers them nowhere", r.Name)
	}
	seen := make(map[string]struct{}, len(r.Channels))
	for _, c := range r.Channels {
		if c == "" {
			return fmt.Errorf("route %q has an empty entry in channels", r.Name)
		}
		if _, dup := seen[c]; dup {
			return fmt.Errorf("route %q lists channel %q twice", r.Name, c)
		}
		seen[c] = struct{}{}
	}
	if _, err := r.ResolvedCooldown(); err != nil {
		return err
	}
	// The legacy suffix is reserved: a stored rule called "ops-legacy"
	// would collide with the rule synthesised from the "ops" channel's
	// own filters, and the delivery log would show two different gates
	// under one name.
	if strings.HasSuffix(r.Name, LegacyRouteSuffix) {
		return fmt.Errorf("route name %q ends in %q, which is reserved for the rules synthesised from a channel's own filters", r.Name, LegacyRouteSuffix)
	}
	return nil
}

// LegacyRouteSuffix names a rule synthesised from one channel's own
// filters. Operator-visible: it is how the SPA labels a rule nobody
// wrote and how a delivery log distinguishes it from a declared route.
const LegacyRouteSuffix = "-legacy"

// LegacyRouteName is the synthesised rule's name.
func LegacyRouteName(channelName string) string { return channelName + LegacyRouteSuffix }

// ValidateRouteTable checks a whole table: each rule, plus the two
// cross-rule invariants (unique names, no dangling channel reference).
//
// knownChannels nil skips the reference check.
func ValidateRouteTable(routes []RouteRecord, defaults RoutingDefaults, knownChannels map[string]struct{}) error {
	seen := make(map[string]struct{}, len(routes))
	for _, r := range routes {
		if err := r.Validate(); err != nil {
			return err
		}
		if _, dup := seen[r.Name]; dup {
			return fmt.Errorf("duplicate route name %q — names identify which rule fired and must be unique", r.Name)
		}
		seen[r.Name] = struct{}{}
		if knownChannels == nil {
			continue
		}
		for _, c := range r.Channels {
			if _, ok := knownChannels[c]; !ok {
				// A route to a channel that does not exist evaluates
				// fine, matches events, enqueues deliveries, and fails
				// every one permanently — so the operator sees
				// configuration, a green save, and no messages.
				return fmt.Errorf("route %q routes to channel %q, which does not exist", r.Name, c)
			}
		}
	}
	if err := ValidateDefaults(defaults, knownChannels); err != nil {
		return err
	}
	return nil
}

// ValidateDefaults checks the fallback config.
func ValidateDefaults(d RoutingDefaults, knownChannels map[string]struct{}) error {
	if !channel.KnownSeverity(d.ResolvedMinSeverity()) {
		return fmt.Errorf("minSeverity %q is not one of info, warning, error, critical", d.MinSeverity)
	}
	if d.Channel == "" {
		// A floor with no channel is what an operator writes when they
		// believe they configured a fallback. Accepting it would mean a
		// green save and no fallback.
		if d.MinSeverity != "" {
			return fmt.Errorf("minSeverity is set but channel is empty, so no fallback channel exists — name the channel, or clear both")
		}
		return nil
	}
	if knownChannels != nil {
		if _, ok := knownChannels[d.Channel]; !ok {
			return fmt.Errorf("default channel %q does not exist", d.Channel)
		}
	}
	return nil
}
