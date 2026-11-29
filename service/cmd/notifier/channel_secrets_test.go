// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"strings"
	"testing"
	"time"
)

func TestMergeChannelSecrets(t *testing.T) {
	decoded := []managedChannelJSON{{Name: "tg", Type: "telegram"}, {Name: "arn", Token: "arn:aws:secretsmanager:x"}, {Name: "plain"}}
	if err := mergeChannelSecrets(decoded, `{"tg":"bot-token"}`); err != nil {
		t.Fatal(err)
	}
	if decoded[0].Token != "bot-token" || decoded[1].Token != "arn:aws:secretsmanager:x" || decoded[2].Token != "" {
		t.Fatalf("got %+v", decoded)
	}

	for name, tc := range map[string]struct {
		decoded []managedChannelJSON
		secrets string
		want    string
	}{
		"undeclared channel":     {[]managedChannelJSON{{Name: "tg"}}, `{"other":"x"}`, "does not declare"},
		"both inline and secret": {[]managedChannelJSON{{Name: "tg", Token: "inline"}}, `{"tg":"x"}`, "both"},
		"not an object":          {[]managedChannelJSON{{Name: "tg"}}, `["x"]`, "JSON object"},
	} {
		if err := mergeChannelSecrets(tc.decoded, tc.secrets); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v", name, err)
		}
	}

	untouched := []managedChannelJSON{{Name: "tg", Token: "inline"}}
	if err := mergeChannelSecrets(untouched, ""); err != nil || untouched[0].Token != "inline" {
		t.Fatalf("absent env must keep legacy inline tokens: %+v %v", untouched, err)
	}
}

func TestEventTokenPolicyFromEnv(t *testing.T) {
	p, err := eventTokenPolicyFromEnv([]byte("k"), envMap(map[string]string{
		"NOTIFIER_EVENT_TOKEN_TTL": "720h", "NOTIFIER_EVENT_TOKENS_ISSUED_AFTER": "2026-11-01T00:00:00Z",
	}))
	if err != nil || p.TTL != 720*time.Hour || !p.MinIssuedAt.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("got %+v %v", p, err)
	}
	for _, env := range []map[string]string{
		{"NOTIFIER_EVENT_TOKEN_TTL": "0"},
		{"NOTIFIER_EVENT_TOKEN_TTL": "soon"},
		{"NOTIFIER_EVENT_TOKENS_ISSUED_AFTER": "yesterday"},
	} {
		if _, err := eventTokenPolicyFromEnv([]byte("k"), envMap(env)); err == nil {
			t.Errorf("%v must be rejected", env)
		}
	}
}
