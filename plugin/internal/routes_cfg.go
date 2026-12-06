// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package notifier

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/pkg/errors"

	notifierApi "github.com/simple-container-com/sc-component-notifier/api"
)

// RouteSummary is the loggable view of one managed route: enough for an
// operator reading the deploy log to see which rule will fire and where
// it sends. There is nothing to redact — a route names channels, and the
// channels own the credentials.
type RouteSummary struct {
	Name        string
	Enabled     bool
	MinSeverity string
	// MaxSeverity is "" when the route has no ceiling.
	MaxSeverity string
	Sources     []string
	Kinds       []string
	Labels      []string
	Channels    []string
	Stop        bool
	// Cooldown is the declared override verbatim, or "" for none.
	Cooldown string
}

// RoutingEnvJSON renders the operator's declarative `routes:` and
// `defaults:` blocks into the NOTIFIER_ROUTES and NOTIFIER_DEFAULTS
// values the service parses at boot (service/cmd/notifier/main.go
// loadManagedRoutes / loadRoutingDefaults).
//
// Returns ("", "", nil, nil) when neither block is declared. That is the
// DoD state for this slice: no routes and no defaults means the service
// behaves byte-identically to the way it did before routing existed,
// with each channel's own filters deciding.
//
// The two blocks are rendered TOGETHER because they are validated
// together: `defaults.minSeverity` with no `defaults.channel` is only
// detectable as a mistake when both are in hand, and a route's `stop`
// semantics decide whether the fallback is ever reached.
//
// Validation is the api module's ValidateRoutes, reused rather than
// re-stated, so the rules an operator reads in the typed config are the
// rules enforced at deploy time. Every failure fails the PROVISION, for
// the reason ChannelsEnvJSON gives: a route that cannot deliver means
// events are accepted and dropped, and parse time is the last moment an
// operator is still reading the output.
//
// declaredChannels is the channel-name set from the same config, used
// for the dangling-reference check. Pass nil to skip it.
func RoutingEnvJSON(raw map[string]any, declaredChannels map[string]struct{}) (routesJSON, defaultsJSON string, summaries []RouteSummary, err error) {
	routes, err := decodeRoutes(raw)
	if err != nil {
		return "", "", nil, err
	}
	defaults, declared, err := decodeDefaults(raw)
	if err != nil {
		return "", "", nil, err
	}

	// Placeholder rejection runs BEFORE ValidateRoutes, because it is the
	// more specific diagnosis and the generic one otherwise wins: an
	// unsubstituted `cooldown: "${resource:x.cooldown}"` fails
	// RouteConfig.Validate's duration parse first, and "expected a Go
	// duration such as 15m" sends the operator looking for a typo in a
	// value they never wrote by hand.
	for _, r := range routes {
		if err := rejectUnresolvedRoute(r); err != nil {
			return "", "", nil, err
		}
	}
	if err := notifierApi.ValidateRoutes(routes, defaults, declaredChannels); err != nil {
		return "", "", nil, err
	}
	for _, r := range routes {
		summaries = append(summaries, routeSummary(r))
	}

	// MinSeverity is passed through VERBATIM on both blocks, not resolved
	// to its default here. The service applies DefaultMinSeverity (routes)
	// and DefaultFallbackMinSeverity (defaults) when the field is blank,
	// and two copies of those rules is how they drift — the summaries
	// above resolve them only for the log line.
	if len(routes) > 0 {
		encoded, mErr := json.Marshal(routes)
		if mErr != nil {
			return "", "", nil, errors.Wrap(mErr, "encode NOTIFIER_ROUTES")
		}
		routesJSON = string(encoded)
	}
	// An absent `defaults:` block renders as "" and a DECLARED-but-empty
	// one as "{}". The service reads the difference: absent leaves a
	// SPA-set fallback alone, empty clears it. Collapsing them here would
	// silently delete an operator's SPA fallback on the next deploy of a
	// stack that never mentioned `defaults`.
	if declared {
		encoded, mErr := json.Marshal(defaults)
		if mErr != nil {
			return "", "", nil, errors.Wrap(mErr, "encode NOTIFIER_DEFAULTS")
		}
		defaultsJSON = string(encoded)
	}
	return routesJSON, defaultsJSON, summaries, nil
}

// decodeRoutes round-trips the `routes` block through JSON into the typed
// struct rather than reaching into the []any by hand, for the reason
// ChannelsEnvJSON gives: the field names then live in ONE place, the api
// module's struct tags, which are also what the service reads.
func decodeRoutes(raw map[string]any) ([]notifierApi.RouteConfig, error) {
	declared, ok := raw["routes"]
	if !ok || declared == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(declared)
	if err != nil {
		return nil, errors.Wrap(err, "re-encode the `routes` block")
	}
	var routes []notifierApi.RouteConfig
	if err := json.Unmarshal(encoded, &routes); err != nil {
		return nil, errors.Wrap(err, "`routes` must be a list of routing rules")
	}
	return routes, nil
}

// decodeDefaults reports whether the block was DECLARED alongside its
// value, because an operator who writes `defaults: {}` is clearing the
// fallback and one who omits the key entirely is saying nothing about it.
func decodeDefaults(raw map[string]any) (notifierApi.RoutingDefaults, bool, error) {
	declared, ok := raw["defaults"]
	if !ok || declared == nil {
		return notifierApi.RoutingDefaults{}, false, nil
	}
	encoded, err := json.Marshal(declared)
	if err != nil {
		return notifierApi.RoutingDefaults{}, false, errors.Wrap(err, "re-encode the `defaults` block")
	}
	var defaults notifierApi.RoutingDefaults
	if err := json.Unmarshal(encoded, &defaults); err != nil {
		return notifierApi.RoutingDefaults{}, false, errors.Wrap(err, "`defaults` must be an object with `channel` and `minSeverity`")
	}
	return defaults, true, nil
}

// rejectUnresolvedRoute fails a route whose channel names or match values
// still carry an SC placeholder. See unresolvedMarkers.
//
// There is no credential in a route, so this is not about leaking one —
// it is about a route that references `${resource:...}` as a CHANNEL
// NAME. That route validates (the name is non-empty), matches events,
// enqueues deliveries against a channel called `$$sc:${resource:...}`,
// and fails every one permanently. Same silent-configured-and-dead shape
// the channel check exists for.
func rejectUnresolvedRoute(r notifierApi.RouteConfig) error {
	fields := []struct{ key, value string }{
		{"match.minSeverity", r.Match.MinSeverity},
		{"match.maxSeverity", r.Match.MaxSeverity},
		{"cooldown", r.Cooldown},
	}
	for _, c := range r.Channels {
		fields = append(fields, struct{ key, value string }{"channels", c})
	}
	for _, s := range r.Match.Sources {
		fields = append(fields, struct{ key, value string }{"match.sources", s})
	}
	for _, k := range r.Match.Kinds {
		fields = append(fields, struct{ key, value string }{"match.kinds", k})
	}
	for k, v := range r.Match.Labels {
		fields = append(fields,
			struct{ key, value string }{"match.labels key", k},
			struct{ key, value string }{"match.labels[" + k + "]", v},
		)
	}
	for _, f := range fields {
		for _, marker := range unresolvedMarkers {
			if strings.Contains(f.value, marker) {
				return errors.Errorf(
					"route %q has an unresolved placeholder in `%s`: the value still contains %q, so SC did not substitute it before dispatch. "+
						"A route names channels and match criteria, all of which are plain strings — remove the reference",
					r.Name, f.key, marker,
				)
			}
		}
	}
	return nil
}

func routeSummary(r notifierApi.RouteConfig) RouteSummary {
	labels := make([]string, 0, len(r.Match.Labels))
	for k, v := range r.Match.Labels {
		labels = append(labels, k+"="+v)
	}
	// Sorted, because a map iteration order would make the deploy log
	// differ between two deploys of identical config — which is exactly
	// the noise that teaches operators to stop reading it.
	sort.Strings(labels)
	return RouteSummary{
		Name:        r.Name,
		Enabled:     r.ResolvedEnabled(),
		MinSeverity: r.ResolvedMinSeverity(),
		MaxSeverity: r.Match.MaxSeverity,
		Sources:     r.Match.Sources,
		Kinds:       r.Match.Kinds,
		Labels:      labels,
		Channels:    r.Channels,
		Stop:        r.Stop,
		Cooldown:    r.Cooldown,
	}
}

// DeclaredChannelNames is the channel-name set from the operator's
// `channels:` block, for RoutingEnvJSON's dangling-reference check.
//
// Deliberately forgiving about shape: a malformed `channels:` block is
// ChannelsEnvJSON's error to report, and returning nil here would turn
// one clear message about channels into a confusing one about routes.
func DeclaredChannelNames(raw map[string]any) map[string]struct{} {
	declared, ok := raw["channels"]
	if !ok || declared == nil {
		return map[string]struct{}{}
	}
	encoded, err := json.Marshal(declared)
	if err != nil {
		return map[string]struct{}{}
	}
	var channels []notifierApi.ChannelConfig
	if err := json.Unmarshal(encoded, &channels); err != nil {
		return map[string]struct{}{}
	}
	names := make(map[string]struct{}, len(channels))
	for _, ch := range channels {
		if ch.Name != "" {
			names[ch.Name] = struct{}{}
		}
	}
	return names
}
