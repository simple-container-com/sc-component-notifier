// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package notifier

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	. "github.com/onsi/gomega"

	"github.com/simple-container-com/api/pkg/api"
)

// The live consumer path: core sends the component config as component_raw,
// minus the keys Schema declares provision-only.
func componentRawInput(consumerStack string, raw map[string]any) api.ResourceInput {
	return api.ResourceInput{
		Descriptor:   &api.ResourceDescriptor{Type: "sc-notifier", Name: "my-notifier"},
		ComponentRaw: raw,
		StackParams:  &api.StackParams{StackName: consumerStack},
	}
}

func TestProcess_SucceedsWithoutProvisionOnlyFields(t *testing.T) {
	RegisterTestingT(t)

	var mu sync.Mutex
	var bodies, tokens []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		tokens = append(tokens, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")

	stripped := map[string]any{"signingKey": testSigningKey, "ingress": map[string]any{"hostname": host}}
	c := newCollector("app--staging")
	Expect(runProcessWith(t, componentRawInput("app--staging", stripped), c,
		ProcessorConfig{HTTPClient: srv.Client()})).To(Succeed())

	Expect(tokens).To(HaveLen(1), "the consumer was not registered")
	_, err := jwt.Parse(tokens[0], func(*jwt.Token) (any, error) { return []byte(testSigningKey), nil },
		jwt.WithValidMethods([]string{"HS256"}))
	Expect(err).ToNot(HaveOccurred(), "register token not signed with signingKey")
	Expect(claimsOf(t, envVar(t, c.SecretEnvVariables(), "SC_NOTIFY_TOKEN").Value)["tenant"]).To(Equal("app--staging"))

	full := map[string]any{
		"signingKey":       testSigningKey,
		"ingress":          map[string]any{"hostname": host},
		"operatorPassword": "op-pass",
		"schedulerToken":   "sched-token",
		"migrationToken":   "mig-token",
		// Must not be read: a token signed with it would be refused.
		"operatorSigningKey": "operator-signing-key",
		"channels":           []any{map[string]any{"name": "ops", "type": "telegram", "token": "tg-token", "chatId": "1"}},
	}
	Expect(runProcessWith(t, componentRawInput("app--staging", full), newCollector("app--staging"),
		ProcessorConfig{HTTPClient: srv.Client()})).To(Succeed())
	Expect(bodies).To(HaveLen(2))
	_, err = jwt.Parse(tokens[1], func(*jwt.Token) (any, error) { return []byte(testSigningKey), nil },
		jwt.WithValidMethods([]string{"HS256"}))
	Expect(err).ToNot(HaveOccurred(), "register token not signed with signingKey when operatorSigningKey is present")
	Expect(bodies[1]).To(Equal(bodies[0]), "provision-only keys changed what ComputeProcess registers")
}
