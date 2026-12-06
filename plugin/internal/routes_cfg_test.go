// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package notifier

import (
	"encoding/json"
	"testing"

	. "github.com/onsi/gomega"
)

// rawRouting builds the shape the plugin bus actually delivers — a
// map[string]any decoded from JSON — for the same reason rawChannels
// does: a fixture handed over as []RouteConfig would pass while the real
// path failed.
func rawRouting(t *testing.T, jsonish string) map[string]any {
	t.Helper()
	var out map[string]any
	Expect(json.Unmarshal([]byte(jsonish), &out)).To(Succeed())
	return out
}

func TestNoRoutesIsTheUnchangedBehaviour(t *testing.T) {
	RegisterTestingT(t)

	// The slice's DoD, at the plugin tier. With neither block declared,
	// both env values must be EMPTY — not "[]" and not "{}" — because the
	// service reads an empty NOTIFIER_DEFAULTS as "say nothing about the
	// fallback" and "{}" as "clear it". A plugin that rendered "{}" here
	// would wipe an operator's SPA fallback on the next deploy of a stack
	// that never mentioned `defaults`.
	for _, raw := range []map[string]any{
		{},
		{"routes": nil, "defaults": nil},
		{"routes": []any{}},
	} {
		routes, defaults, summaries, err := RoutingEnvJSON(raw, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(routes).To(BeEmpty(), "an absent routes block must not render an env value")
		Expect(defaults).To(BeEmpty(), "an absent defaults block must not render an env value")
		Expect(summaries).To(BeEmpty())
	}
}

func TestRoutesRenderWithFieldNamesTheServiceReads(t *testing.T) {
	RegisterTestingT(t)

	raw := rawRouting(t, `{"routes":[
		{"name":"pager","match":{"minSeverity":"error","maxSeverity":"critical",
		 "sources":["my-backup"],"kinds":["backup.failed"],"labels":{"env":"prod"}},
		 "channels":["ops","oncall"],"stop":true,"cooldown":"90s"},
		{"name":"chat","enabled":false,"channels":["ops"]}
	]}`)

	routesJSON, _, summaries, err := RoutingEnvJSON(raw, map[string]struct{}{
		"ops": {}, "oncall": {},
	})
	Expect(err).ToNot(HaveOccurred())

	// The service parses NOTIFIER_ROUTES with its OWN struct
	// (managedRouteJSON in service/cmd/notifier/main.go), which cannot
	// import this module. The JSON keys ARE the contract between them, so
	// the assertion is on the decoded keys rather than on a struct.
	var decoded []map[string]any
	Expect(json.Unmarshal([]byte(routesJSON), &decoded)).To(Succeed())
	Expect(decoded).To(HaveLen(2))

	Expect(decoded[0]).To(HaveKeyWithValue("name", "pager"))
	Expect(decoded[0]).To(HaveKeyWithValue("channels", []any{"ops", "oncall"}))
	Expect(decoded[0]).To(HaveKeyWithValue("stop", true))
	Expect(decoded[0]).To(HaveKeyWithValue("cooldown", "90s"))
	match, ok := decoded[0]["match"].(map[string]any)
	Expect(ok).To(BeTrue(), "match must render as a nested object")
	Expect(match).To(HaveKeyWithValue("minSeverity", "error"))
	Expect(match).To(HaveKeyWithValue("maxSeverity", "critical"))
	Expect(match).To(HaveKeyWithValue("sources", []any{"my-backup"}))
	Expect(match).To(HaveKeyWithValue("kinds", []any{"backup.failed"}))
	Expect(match).To(HaveKeyWithValue("labels", map[string]any{"env": "prod"}))

	// `enabled: false` must SURVIVE. It is a pointer precisely so the
	// service can tell an omitted key (meaning true) from an explicit
	// false, and `omitempty` on a *bool tests nilness — so a false value
	// is still emitted. A plain bool here would drop the key and silently
	// re-enable a route the operator turned off.
	Expect(decoded[1]).To(HaveKeyWithValue("enabled", false))
	Expect(decoded[0]).ToNot(HaveKey("enabled"), "an omitted enabled must stay omitted")

	// Summaries resolve the defaults for the log line only; the rendered
	// JSON above carries minSeverity verbatim.
	Expect(summaries).To(HaveLen(2))
	Expect(summaries[0].Name).To(Equal("pager"))
	Expect(summaries[0].Enabled).To(BeTrue())
	Expect(summaries[0].MinSeverity).To(Equal("error"))
	Expect(summaries[0].MaxSeverity).To(Equal("critical"))
	Expect(summaries[0].Labels).To(Equal([]string{"env=prod"}))
	Expect(summaries[0].Stop).To(BeTrue())
	Expect(summaries[0].Cooldown).To(Equal("90s"))
	Expect(summaries[1].Name).To(Equal("chat"))
	Expect(summaries[1].Enabled).To(BeFalse())
	Expect(summaries[1].MinSeverity).To(Equal("warning"), "an unset floor resolves to the channel default")
	Expect(summaries[1].MaxSeverity).To(BeEmpty())
}

func TestRouteMinSeverityIsPassedThroughVerbatim(t *testing.T) {
	RegisterTestingT(t)

	// Resolving the default HERE would put the rule in two places. The
	// service applies DefaultMinSeverity itself, and the day the two
	// copies disagree is the day a route starts matching `info`.
	raw := rawRouting(t, `{"routes":[{"name":"r","channels":["ops"]}]}`)
	routesJSON, _, _, err := RoutingEnvJSON(raw, nil)
	Expect(err).ToNot(HaveOccurred())

	var decoded []map[string]any
	Expect(json.Unmarshal([]byte(routesJSON), &decoded)).To(Succeed())
	// `match` itself renders as `{}` — `omitempty` does not apply to a
	// struct — which is harmless: the service decodes it into an empty
	// RouteMatch and applies its own default. What must NOT appear is a
	// resolved floor.
	match, ok := decoded[0]["match"].(map[string]any)
	Expect(ok).To(BeTrue())
	Expect(match).To(BeEmpty(), "an empty match must not render a resolved floor")
}

func TestDefaultsRenderAbsentDeclaredAndCleared(t *testing.T) {
	RegisterTestingT(t)

	for name, tc := range map[string]struct {
		body string
		want string
	}{
		// Three distinct instructions to the service, which must stay
		// three distinct env values.
		"absent":   {`{}`, ""},
		"cleared":  {`{"defaults":{}}`, "{}"},
		"declared": {`{"defaults":{"channel":"ops","minSeverity":"warning"}}`, `{"channel":"ops","minSeverity":"warning"}`},
		"channel only, floor left to the service default": {
			`{"defaults":{"channel":"ops"}}`, `{"channel":"ops"}`,
		},
	} {
		_, defaultsJSON, _, err := RoutingEnvJSON(rawRouting(t, tc.body), map[string]struct{}{"ops": {}})
		Expect(err).ToNot(HaveOccurred(), name)
		Expect(defaultsJSON).To(Equal(tc.want), name)
	}
}

func TestRoutingRejects(t *testing.T) {
	RegisterTestingT(t)

	known := map[string]struct{}{"ops": {}, "oncall": {}}
	for name, tc := range map[string]struct {
		body string
		want string
	}{
		"not a list":        {`{"routes":{"name":"r"}}`, "must be a list"},
		"unnamed route":     {`{"routes":[{"channels":["ops"]}]}`, "needs a `name`"},
		"duplicate names":   {`{"routes":[{"name":"a","channels":["ops"]},{"name":"a","channels":["oncall"]}]}`, "duplicate route name"},
		"no channels":       {`{"routes":[{"name":"a"}]}`, "at least one entry in `channels`"},
		"empty channel":     {`{"routes":[{"name":"a","channels":[""]}]}`, "empty entry in `channels`"},
		"channel twice":     {`{"routes":[{"name":"a","channels":["ops","ops"]}]}`, "lists channel \"ops\" twice"},
		"unknown severity":  {`{"routes":[{"name":"a","channels":["ops"],"match":{"minSeverity":"loud"}}]}`, "match.minSeverity"},
		"unknown ceiling":   {`{"routes":[{"name":"a","channels":["ops"],"match":{"maxSeverity":"loud"}}]}`, "match.maxSeverity"},
		"inverted range":    {`{"routes":[{"name":"a","channels":["ops"],"match":{"minSeverity":"critical","maxSeverity":"info"}}]}`, "can never match"},
		"bad cooldown":      {`{"routes":[{"name":"a","channels":["ops"],"cooldown":"15 minutes"}]}`, "invalid `cooldown`"},
		"empty kind":        {`{"routes":[{"name":"a","channels":["ops"],"match":{"kinds":[""]}}]}`, "empty entry in `match.kinds`"},
		"empty source":      {`{"routes":[{"name":"a","channels":["ops"],"match":{"sources":[""]}}]}`, "empty entry in `match.sources`"},
		"empty label key":   {`{"routes":[{"name":"a","channels":["ops"],"match":{"labels":{"":"x"}}}]}`, "empty key in `match.labels`"},
		"defaults not obj":  {`{"defaults":["ops"]}`, "must be an object"},
		"defaults severity": {`{"defaults":{"channel":"ops","minSeverity":"loud"}}`, "`defaults.minSeverity`"},
		"floor no channel":  {`{"defaults":{"minSeverity":"error"}}`, "no fallback channel exists"},
	} {
		_, _, _, err := RoutingEnvJSON(rawRouting(t, tc.body), known)
		Expect(err).To(HaveOccurred(), name)
		Expect(err.Error()).To(ContainSubstring(tc.want), name)
	}
}

func TestRouteToAnUndeclaredChannelFailsTheDeploy(t *testing.T) {
	RegisterTestingT(t)

	// THE check this file exists for. A route naming a channel that does
	// not exist validates, matches events, enqueues deliveries, and fails
	// every one permanently — so the operator sees a configured route, a
	// green deploy, and no messages. Same class as the forge-notifier
	// scar, reached by a typo rather than by a missing subscription.
	raw := rawRouting(t, `{
		"channels":[{"name":"ops","type":"telegram","token":"1:a","chatId":"-1"}],
		"routes":[{"name":"pager","channels":["ops","onclal"]}]
	}`)
	_, _, _, err := RoutingEnvJSON(raw, DeclaredChannelNames(raw))
	Expect(err).To(HaveOccurred())
	Expect(err.Error()).To(ContainSubstring(`route "pager" routes to channel "onclal"`))
	Expect(err.Error()).To(ContainSubstring("declare it, or correct the name"))

	// Same for the fallback: a default channel that does not exist is a
	// fallback that catches nothing.
	raw = rawRouting(t, `{
		"channels":[{"name":"ops","type":"telegram","token":"1:a","chatId":"-1"}],
		"defaults":{"channel":"opss"}
	}`)
	_, _, _, err = RoutingEnvJSON(raw, DeclaredChannelNames(raw))
	Expect(err).To(HaveOccurred())
	Expect(err.Error()).To(ContainSubstring("`defaults.channel` is \"opss\""))
}

func TestNilKnownChannelsSkipsTheReferenceCheck(t *testing.T) {
	RegisterTestingT(t)

	// A nil set means "do not check", which is how the boot-time loader in
	// the service calls the equivalent: the channel set is not readable
	// that early, and the plugin already made this check at provision
	// time. An EMPTY (non-nil) set means "no channels exist", which must
	// still reject.
	raw := rawRouting(t, `{"routes":[{"name":"pager","channels":["nowhere"]}]}`)
	_, _, _, err := RoutingEnvJSON(raw, nil)
	Expect(err).ToNot(HaveOccurred())

	_, _, _, err = RoutingEnvJSON(raw, map[string]struct{}{})
	Expect(err).To(HaveOccurred())
	Expect(err.Error()).To(ContainSubstring("which is not declared in `channels`"))
}

func TestRouteWithAnUnresolvedPlaceholderFailsTheDeploy(t *testing.T) {
	RegisterTestingT(t)

	// A route carries no credential, so this is not about leaking one. It
	// is about a channel NAME or match value that is still a placeholder:
	// the route validates, matches, enqueues, and fails every delivery
	// against a channel literally called `$$sc:${resource:...}`. The
	// observatory component shipped exactly this shape in a schedule
	// header and answered 401 twice before anyone looked.
	for name, body := range map[string]string{
		"channel name": `{"routes":[{"name":"r","channels":["$$sc:${resource:x.channel}"]}]}`,
		"source":       `{"routes":[{"name":"r","channels":["ops"],"match":{"sources":["${resource:x.name}"]}}]}`,
		"kind":         `{"routes":[{"name":"r","channels":["ops"],"match":{"kinds":["${secret:x}"]}}]}`,
		"label value":  `{"routes":[{"name":"r","channels":["ops"],"match":{"labels":{"env":"${auth:x}"}}}]}`,
		"label key":    `{"routes":[{"name":"r","channels":["ops"],"match":{"labels":{"${secret:k}":"prod"}}}]}`,
		"cooldown":     `{"routes":[{"name":"r","channels":["ops"],"cooldown":"${resource:x.cooldown}"}]}`,
	} {
		_, _, _, err := RoutingEnvJSON(rawRouting(t, body), nil)
		Expect(err).To(HaveOccurred(), name)
		Expect(err.Error()).To(ContainSubstring("unresolved placeholder"), name)
	}
}

func TestUnresolvedCheckRunsOnEveryRoute(t *testing.T) {
	RegisterTestingT(t)

	// A loop that returned after the first route would let the second
	// one through — the shape that makes a per-item check pass its own
	// single-item test and fail in production.
	raw := rawRouting(t, `{"routes":[
		{"name":"fine","channels":["ops"]},
		{"name":"broken","channels":["$$sc:${resource:x}"]}
	]}`)
	_, _, _, err := RoutingEnvJSON(raw, nil)
	Expect(err).To(HaveOccurred())
	Expect(err.Error()).To(ContainSubstring(`route "broken"`))
}

func TestDeclaredChannelNames(t *testing.T) {
	RegisterTestingT(t)

	raw := rawRouting(t, `{"channels":[
		{"name":"ops","type":"telegram","token":"1:a","chatId":"-1"},
		{"name":"ims","type":"webhook","url":"https://x.example.com"}
	]}`)
	Expect(DeclaredChannelNames(raw)).To(Equal(map[string]struct{}{"ops": {}, "ims": {}}))

	// Forgiving about shape on purpose: a malformed `channels:` block is
	// ChannelsEnvJSON's error to report, and returning nil here would turn
	// one clear message about channels into a confusing one about a route
	// that references a channel the operator can plainly see.
	for _, body := range []string{`{}`, `{"channels":null}`, `{"channels":"ops"}`, `{"channels":[{}]}`} {
		Expect(DeclaredChannelNames(rawRouting(t, body))).To(BeEmpty(), body)
	}
}

func TestRoutingEnvJSONIsStableAcrossCalls(t *testing.T) {
	RegisterTestingT(t)

	// Pulumi diffs the rendered env value. A label map iterated in map
	// order would make two deploys of identical config produce different
	// NOTIFIER_ROUTES strings, which is a service replacement per deploy
	// — and a redeploy that looks like a change nobody made.
	raw := rawRouting(t, `{"routes":[{"name":"r","channels":["ops"],
		"match":{"labels":{"env":"prod","region":"eu","tier":"1"}}}]}`)
	first, firstDefaults, firstSummaries, err := RoutingEnvJSON(raw, nil)
	Expect(err).ToNot(HaveOccurred())
	for i := 0; i < 50; i++ {
		got, gotDefaults, gotSummaries, err := RoutingEnvJSON(raw, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(got).To(Equal(first), "NOTIFIER_ROUTES must not flap between renders")
		Expect(gotDefaults).To(Equal(firstDefaults))
		Expect(gotSummaries[0].Labels).To(Equal(firstSummaries[0].Labels), "the log line must not flap either")
	}
	Expect(firstSummaries[0].Labels).To(Equal([]string{"env=prod", "region=eu", "tier=1"}))
}

func TestRoutesCarryNoCredentials(t *testing.T) {
	RegisterTestingT(t)

	// NOTIFIER_ROUTES binds as PLAIN env, unlike NOTIFIER_CHANNELS whose
	// credentials are split into a secret env. That is safe only because a
	// route has no credential-bearing field — this test is the guard that
	// notices if one is ever added.
	raw := rawRouting(t, `{"routes":[{"name":"r","channels":["ops"],
		"match":{"minSeverity":"error"},"token":"1:abc","url":"https://x","chatId":"-1"}]}`)
	routesJSON, _, _, err := RoutingEnvJSON(raw, nil)
	Expect(err).ToNot(HaveOccurred())
	for _, leaked := range []string{"1:abc", "https://x", "-1"} {
		Expect(routesJSON).ToNot(ContainSubstring(leaked),
			"a credential-shaped key on a route must not reach plain env: %s", routesJSON)
	}
}
