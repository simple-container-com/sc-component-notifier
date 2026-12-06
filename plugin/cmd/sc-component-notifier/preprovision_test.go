// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/simple-container-com/api/pkg/api/logger"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	scPlugin "github.com/simple-container-com/api/pkg/plugin"

	notifier "github.com/simple-container-com/sc-component-notifier/plugin/internal"
)

func TestEncryptionKeysReachOnlySecretEnv(t *testing.T) {
	allowed, secretEnv := notifierSchema(t)
	const previousEnv = "SERVICE_PREVIOUS_ENCRYPTION_KEYS"
	if !allowed["encryptionKey"] || !allowed["previousEncryptionKeys"] ||
		secretEnv["encryptionKey"] != "SERVICE_ENCRYPTION_KEY" {
		t.Fatal("encryption key fields must be writable and the current key must bind as a secret")
	}
	previous := []string{"first-old-key-with-at-least-32-bytes", "second-old-key-with-at-least-32-bytes"}
	raw := map[string]any{"encryptionKey": "current-key-with-at-least-32-bytes", "previousEncryptionKeys": previous}
	tpl, _, _, err := preProvisionTpl(raw, "my-notifier", "staging")
	if err != nil {
		t.Fatal(err)
	}
	defaults := pApi.InterpolateDefaults(decodeDefaults(t), pApi.DefaultsContext{Name: "my-notifier"})
	collector := pApi.NewComputeContextCollector(context.Background(), logger.New(), "infra", "staging")
	collector.AddResourceTplExtension("my-notifier", tpl)
	if err := collector.ResolvePlaceholders(&defaults); err != nil {
		t.Fatal(err)
	}
	secrets := defaults["secrets"].(map[string]any)
	encoded, ok := secrets[previousEnv].(string)
	var got []string
	if !ok || json.Unmarshal([]byte(encoded), &got) != nil || !slices.Equal(got, previous) {
		t.Fatal("previous key list did not reach service secret env")
	}
	env := defaults["env"].(map[string]any)
	for _, name := range []string{"SERVICE_ENCRYPTION_KEY", previousEnv} {
		if _, leaked := env[name]; leaked {
			t.Fatal("an encryption key was sent as plain env")
		}
	}
}

func TestPreProvisionTpl_ForwardsAndValidatesEventTokenTTL(t *testing.T) {
	tpl, _, _, err := preProvisionTpl(map[string]any{"eventTokenTTL": "720h"}, "my-notifier", "staging")
	if err != nil {
		t.Fatal(err)
	}
	if tpl["event-token-ttl"] != "720h0m0s" {
		t.Fatalf("event-token-ttl = %q", tpl["event-token-ttl"])
	}
	tpl, _, _, err = preProvisionTpl(map[string]any{}, "my-notifier", "staging")
	if err != nil || tpl["event-token-ttl"] != notifier.DefaultEventTokenTTL.String() {
		t.Fatalf("default event-token-ttl = %q err=%v", tpl["event-token-ttl"], err)
	}
	if _, _, _, err := preProvisionTpl(map[string]any{"eventTokenTTL": "forever"}, "my-notifier", "staging"); err == nil {
		t.Fatal("an invalid eventTokenTTL must fail the component provision, not the first publisher deploy")
	}
}

func TestComponentDefaults_EventTokenTTLReachesTheService(t *testing.T) {
	env := resolveDefaults(t)["env"].(map[string]any)
	if env["NOTIFIER_EVENT_TOKEN_TTL"] != "720h0m0s" {
		t.Fatalf("NOTIFIER_EVENT_TOKEN_TTL = %#v", env["NOTIFIER_EVENT_TOKEN_TTL"])
	}
}

func TestPreProvisionTpl_SplitsChannelCredentials(t *testing.T) {
	raw := map[string]any{"channels": []any{map[string]any{
		"name": "tg", "type": "telegram", "token": "bot-secret", "chatId": "42",
	}}}
	tpl, _, _, err := preProvisionTpl(raw, "my-notifier", "staging")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(tpl["channels-json"], "bot-secret") {
		t.Fatalf("channels-json carries the credential: %s", tpl["channels-json"])
	}
	var secrets map[string]string
	if err := json.Unmarshal([]byte(tpl["channel-secrets-json"]), &secrets); err != nil || secrets["tg"] != "bot-secret" {
		t.Fatalf("channel-secrets-json = %s err=%v", tpl["channel-secrets-json"], err)
	}
}

func TestLogChannelSummaries_DoesNotClaimLiteralsTravelInPlainEnv(t *testing.T) {
	pub := scPlugin.NewPublisher(0)
	logChannelSummaries(pub, "my-notifier", []notifier.ChannelSummary{{Name: "tg", Type: "telegram", CredentialForm: "literal"}})
	batch, _ := pub.Drain()
	for _, ev := range batch {
		if strings.Contains(ev.GetMessage(), "function env") || strings.Contains(ev.GetMessage(), "function's environment") {
			t.Fatalf("stale plain-env claim: %s", ev.GetMessage())
		}
	}
	if !strings.Contains(credentialDesc("literal"), "NOTIFIER_CHANNEL_SECRETS") {
		t.Fatalf("credentialDesc(literal) = %q", credentialDesc("literal"))
	}
}

// TestRoutingKeysAreOperatorWritable is the allow-list half, and it is
// load-bearing beyond this component: ComponentAllowedOverrides is
// dual-used by SC core as the allowed-top-level-keys list, so a missing
// key does not ignore `routes:` — it rejects the WHOLE stack at parse
// time (pkg/api/component_validation.go:132).
func TestRoutingKeysAreOperatorWritable(t *testing.T) {
	allowed, secretEnv := notifierSchema(t)
	for _, key := range []string{"routes", "defaults"} {
		if !allowed[key] {
			t.Fatalf("`%s` is not in ComponentAllowedOverrides, so a stack declaring it fails to parse entirely", key)
		}
		// A route names channels and match criteria. Binding either block
		// as a secret env would be a claim that it carries a credential,
		// and the next person would look for one.
		if _, bound := secretEnv[key]; bound {
			t.Fatalf("`%s` must not bind as a secret env — it carries no credential", key)
		}
	}
}

// TestRoutingEnvReachesTheServiceAsPlainEnv closes the loop the
// placeholder forms leave open: a tpl key named in componentDefaultsJSON
// but never SET by PreProvision resolves to the literal string
// "${resource:<name>.routes-json}", which the service would then try to
// parse as JSON and exit 2 on. Only the real pipeline catches that, so
// this test runs it.
func TestRoutingEnvReachesTheServiceAsPlainEnv(t *testing.T) {
	raw := map[string]any{
		"channels": []any{map[string]any{"name": "ops", "type": "telegram", "token": "t", "chatId": "1"}},
		"routes":   []any{map[string]any{"name": "pager", "channels": []any{"ops"}, "stop": true}},
		"defaults": map[string]any{"channel": "ops"},
	}
	tpl, _, routeSummaries, err := preProvisionTpl(raw, "my-notifier", "staging")
	if err != nil {
		t.Fatal(err)
	}
	if len(routeSummaries) != 1 || routeSummaries[0].Name != "pager" {
		t.Fatalf("route summaries = %+v", routeSummaries)
	}

	defaults := pApi.InterpolateDefaults(decodeDefaults(t), pApi.DefaultsContext{
		Name: "my-notifier", Env: "staging", Stack: "infra",
	})
	collector := pApi.NewComputeContextCollector(context.Background(), logger.New(), "infra", "staging")
	collector.AddResourceTplExtension("my-notifier", tpl)
	if err := collector.ResolvePlaceholders(&defaults); err != nil {
		t.Fatal(err)
	}
	env := defaults["env"].(map[string]any)
	for name, want := range map[string]string{
		// `match` renders as `{}` for a route with no gate — `omitempty`
		// does not apply to a struct — and the service decodes that into
		// an empty RouteMatch and applies its own default floor.
		"NOTIFIER_ROUTES":   `[{"name":"pager","match":{},"channels":["ops"],"stop":true}]`,
		"NOTIFIER_DEFAULTS": `{"channel":"ops"}`,
	} {
		got, ok := env[name].(string)
		if !ok {
			t.Fatalf("%s = %#v, want a string", name, env[name])
		}
		if strings.Contains(got, "${resource:") || strings.Contains(got, "$$sc:") {
			t.Fatalf("%s did not resolve: %q — the tpl key PreProvision sets and the one the defaults reference disagree", name, got)
		}
		if got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	// Plain env, deliberately: see TestRoutingKeysAreOperatorWritable.
	secrets := defaults["secrets"].(map[string]any)
	for _, name := range []string{"NOTIFIER_ROUTES", "NOTIFIER_DEFAULTS"} {
		if _, bound := secrets[name]; bound {
			t.Fatalf("%s bound as a secret env", name)
		}
	}
}

// TestNoRoutingDeclaredRendersEmptyEnv is the slice's DoD at the wire:
// a stack that declares neither block must hand the service two EMPTY
// strings, which its loaders read as "nothing declared" and which leave
// the behaviour byte-identical to the pre-routes service. An unresolved
// placeholder or a rendered "{}" would both change it — the second by
// CLEARING a fallback an operator set in the SPA.
func TestNoRoutingDeclaredRendersEmptyEnv(t *testing.T) {
	tpl, _, routeSummaries, err := preProvisionTpl(map[string]any{}, "my-notifier", "staging")
	if err != nil {
		t.Fatal(err)
	}
	if len(routeSummaries) != 0 {
		t.Fatalf("route summaries = %+v", routeSummaries)
	}
	if tpl["routes-json"] != "" || tpl["defaults-json"] != "" {
		t.Fatalf("routes-json=%q defaults-json=%q, want both empty", tpl["routes-json"], tpl["defaults-json"])
	}
	// The keys must still be PRESENT: an absent tpl key resolves to the
	// literal "${resource:my-notifier.routes-json}", which the service
	// would then fail to parse as JSON and exit 2 on at boot.
	for _, key := range []string{"routes-json", "defaults-json"} {
		if _, set := tpl[key]; !set {
			t.Fatalf("tpl key %q is absent, so the placeholder in componentDefaultsJSON will reach the service unresolved", key)
		}
	}

	defaults := pApi.InterpolateDefaults(decodeDefaults(t), pApi.DefaultsContext{
		Name: "my-notifier", Env: "staging", Stack: "infra",
	})
	collector := pApi.NewComputeContextCollector(context.Background(), logger.New(), "infra", "staging")
	collector.AddResourceTplExtension("my-notifier", tpl)
	if err := collector.ResolvePlaceholders(&defaults); err != nil {
		t.Fatal(err)
	}
	env := defaults["env"].(map[string]any)
	for _, name := range []string{"NOTIFIER_ROUTES", "NOTIFIER_DEFAULTS"} {
		if env[name] != "" {
			t.Fatalf("%s = %#v, want an empty string", name, env[name])
		}
	}
}

// TestPreProvisionTpl_RefusesABadRoute keeps the failure at provision
// time. The alternative is a green deploy whose routing table the service
// rejects at boot, which surfaces as a 502 from the Function URL with the
// reason only in CloudWatch.
func TestPreProvisionTpl_RefusesABadRoute(t *testing.T) {
	for name, raw := range map[string]map[string]any{
		"dangling channel": {
			"channels": []any{map[string]any{"name": "ops", "type": "telegram", "token": "t", "chatId": "1"}},
			"routes":   []any{map[string]any{"name": "pager", "channels": []any{"onclal"}}},
		},
		"no channels at all": {
			"routes": []any{map[string]any{"name": "pager", "channels": []any{"ops"}}},
		},
		"unnamed route": {
			"routes": []any{map[string]any{"channels": []any{"ops"}}},
		},
		"dangling fallback": {
			"channels": []any{map[string]any{"name": "ops", "type": "telegram", "token": "t", "chatId": "1"}},
			"defaults": map[string]any{"channel": "opss"},
		},
	} {
		_, _, _, err := preProvisionTpl(raw, "my-notifier", "staging")
		if err == nil {
			t.Fatalf("%s was accepted", name)
		}
		if !strings.Contains(err.Error(), "`routes`/`defaults`") {
			t.Errorf("%s: err = %q must name the block the operator has to fix", name, err)
		}
	}
}

func TestLogRouteSummaries_DistinguishesAbsentFromCleared(t *testing.T) {
	// Absent and empty are different instructions to the service — the
	// second CLEARS a fallback the operator may have set in the SPA — so
	// they must not share a log line.
	for name, tc := range map[string]struct {
		defaultsJSON string
		want         string
	}{
		"absent":   {"", "is left as it is"},
		"cleared":  {"{}", "CLEARED"},
		"declared": {`{"channel":"ops"}`, `{"channel":"ops"}`},
	} {
		pub := scPlugin.NewPublisher(0)
		logRouteSummaries(pub, "my-notifier", nil, tc.defaultsJSON)
		batch, _ := pub.Drain()
		var joined string
		for _, ev := range batch {
			joined += ev.GetMessage() + "\n"
		}
		if !strings.Contains(joined, tc.want) {
			t.Errorf("%s: log = %q, want it to mention %q", name, joined, tc.want)
		}
		if !strings.Contains(joined, "declares no `routes:`") {
			t.Errorf("%s: an empty table must say so explicitly: %q", name, joined)
		}
	}

	// A DISABLED route is still config an operator wrote and is visible in
	// the SPA. Logging it silently as if it were enabled is how "why did
	// my rule not fire" becomes an hour of reading.
	pub := scPlugin.NewPublisher(0)
	logRouteSummaries(pub, "my-notifier", []notifier.RouteSummary{
		{Name: "pager", Enabled: true, MinSeverity: "error", Channels: []string{"ops"}, Stop: true, Cooldown: "0"},
		{Name: "chat", Enabled: false, MinSeverity: "warning", Channels: []string{"ops"}},
	}, "")
	batch, _ := pub.Drain()
	var joined string
	for _, ev := range batch {
		joined += ev.GetMessage() + "\n"
	}
	for _, want := range []string{`route "pager" (enabled)`, `route "chat" (DISABLED)`, "(stop)", "(cooldown 0)", "→ ops"} {
		if !strings.Contains(joined, want) {
			t.Errorf("log must mention %q: %q", want, joined)
		}
	}
	if strings.Contains(joined, "declares no `routes:`") {
		t.Errorf("a non-empty table must not claim there are no routes: %q", joined)
	}
}
