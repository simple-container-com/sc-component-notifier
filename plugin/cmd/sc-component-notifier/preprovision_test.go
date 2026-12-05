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
	tpl, _, err := preProvisionTpl(raw, "my-notifier", "staging")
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
	tpl, _, err := preProvisionTpl(map[string]any{"eventTokenTTL": "720h"}, "my-notifier", "staging")
	if err != nil {
		t.Fatal(err)
	}
	if tpl["event-token-ttl"] != "720h0m0s" {
		t.Fatalf("event-token-ttl = %q", tpl["event-token-ttl"])
	}
	tpl, _, err = preProvisionTpl(map[string]any{}, "my-notifier", "staging")
	if err != nil || tpl["event-token-ttl"] != notifier.DefaultEventTokenTTL.String() {
		t.Fatalf("default event-token-ttl = %q err=%v", tpl["event-token-ttl"], err)
	}
	if _, _, err := preProvisionTpl(map[string]any{"eventTokenTTL": "forever"}, "my-notifier", "staging"); err == nil {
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
	tpl, _, err := preProvisionTpl(raw, "my-notifier", "staging")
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
