// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package notifier

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSplitChannelSecretsMovesLiteralCredentialsOut(t *testing.T) {
	in := `[{"name":"tg","type":"telegram","token":"123:bot-secret","chatId":"42"},{"name":"hook","type":"webhook","url":"https://x","token":"hmac-key"},{"name":"arn","type":"telegram","token":"arn:aws:secretsmanager:eu-central-1:1:secret:t","chatId":"1"},{"name":"plain","type":"webhook","url":"https://y"}]`

	redacted, secrets, err := SplitChannelSecrets(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"bot-secret", "hmac-key"} {
		if strings.Contains(redacted, leaked) {
			t.Fatalf("credential %q still in NOTIFIER_CHANNELS: %s", leaked, redacted)
		}
	}
	if !strings.Contains(redacted, "arn:aws:secretsmanager:") || !strings.Contains(redacted, `"chatId":"42"`) {
		t.Fatalf("non-secret fields must survive: %s", redacted)
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(secrets), &got); err != nil {
		t.Fatal(err)
	}
	if got["tg"] != "123:bot-secret" || got["hook"] != "hmac-key" || len(got) != 2 {
		t.Fatalf("secrets = %v", got)
	}
}

func TestSplitChannelSecretsEmpty(t *testing.T) {
	redacted, secrets, err := SplitChannelSecrets("")
	if err != nil || redacted != "" || secrets != "{}" {
		t.Fatalf("got %q %q %v", redacted, secrets, err)
	}
	if _, _, err := SplitChannelSecrets("{not json"); err == nil {
		t.Fatal("malformed input must fail the provision")
	}
}
