// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package notifier

import (
	"context"
	"net"
	"net/http"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	scPlugin "github.com/simple-container-com/api/pkg/plugin"
	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
)

const masterKey = "a-master-signing-key-that-is-not-the-project-key"

type fakeCore struct {
	scpluginv1.UnimplementedSCCoreServer
	secrets map[string]string
	refs    []string
}

func (f *fakeCore) ResolveSecret(_ context.Context, req *scpluginv1.ResolveSecretRequest) (*scpluginv1.ResolveSecretResponse, error) {
	f.refs = append(f.refs, req.GetSecretRef())
	v, ok := f.secrets[req.GetSecretRef()]
	if !ok {
		return nil, status.Error(codes.NotFound, "no such secret")
	}
	return &scpluginv1.ResolveSecretResponse{Value: v}, nil
}

// startCore serves impl on loopback and returns its address.
func startCore(t *testing.T, impl scpluginv1.SCCoreServer) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer()
	scpluginv1.RegisterSCCoreServer(s, impl)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	return lis.Addr().String()
}

func deregWithCore(t *testing.T, addr string) []deregCall {
	t.Helper()
	srv, calls := deregServer(t, http.StatusOK, 0)
	req := destroyReq(false, usedResource("my-comp", srv.URL, map[string]any{"signingKey": masterKey}))
	req.Header.SccoreAddress = addr
	if err := PreDestroy(t.Context(), scPlugin.NewPublisher(0), req); err != nil {
		t.Fatal(err)
	}
	return calls()
}

func TestTenantSigningKey_UsesProjectKeyWhenCoreHasIt(t *testing.T) {
	core := &fakeCore{secrets: map[string]string{"my-comp-project-key--app": deregKey}}
	got := deregWithCore(t, startCore(t, core))
	if len(got) != 1 {
		t.Fatalf("calls = %+v, want one DELETE verified with the project key", got)
	}
	if len(core.refs) != 1 || core.refs[0] != "my-comp-project-key--app" {
		t.Errorf("resolved refs = %v, want [my-comp-project-key--app]", core.refs)
	}
}

func TestTenantSigningKey_FallsBackToSigningKey(t *testing.T) {
	for name, impl := range map[string]scpluginv1.SCCoreServer{
		"not found":     &fakeCore{secrets: map[string]string{}},
		"older core":    scpluginv1.UnimplementedSCCoreServer{},
		"other project": &fakeCore{secrets: map[string]string{"my-comp-project-key--other": deregKey}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := deregWithCore(t, startCore(t, impl)); len(got) != 0 {
				t.Errorf("a token the server verified with the project key was minted without it: %+v", got)
			}
		})
	}
}

func TestTenantSigningKey_NoResolverOrProject(t *testing.T) {
	resolve := func(context.Context, string) (string, bool, error) { return "project-key", true, nil }
	if k, pp, err := TenantSigningKey(t.Context(), nil, "c", "app", masterKey); k != masterKey || pp || err != nil {
		t.Errorf("nil resolver: key=%q perProject=%v err=%v, want signingKey", k, pp, err)
	}
	if k, pp, err := TenantSigningKey(t.Context(), resolve, "c", "", masterKey); k != masterKey || pp || err != nil {
		t.Errorf("empty project: key=%q perProject=%v err=%v, want signingKey", k, pp, err)
	}
	if k, pp, err := TenantSigningKey(t.Context(), resolve, "c", "app", masterKey); k != "project-key" || !pp || err != nil {
		t.Errorf("resolved: key=%q perProject=%v err=%v, want the project key", k, pp, err)
	}
	if NewSecretResolver(&scpluginv1.RequestHeader{}) != nil {
		t.Error("no sccore_address must give a nil resolver")
	}
}

func TestProcess_SignsConsumerTokensWithProjectKey(t *testing.T) {
	RegisterTestingT(t)
	const projectKey = "the-project-key-for-app-0123456789abcdef"
	resolve := func(_ context.Context, ref string) (string, bool, error) {
		if ref == "my-notifier-project-key--app" {
			return projectKey, true, nil
		}
		return "", false, nil
	}
	c := newCollector("app--staging")
	cfg := ProcessorConfig{Project: "app", ResolveSecret: resolve}
	if err := runProcessWith(t, consumerInput("app--staging", "notify.example.com"), c, cfg); err != nil {
		t.Fatal(err)
	}
	tok := envVar(t, c.SecretEnvVariables(), "SC_NOTIFY_TOKEN").Value
	if _, err := jwt.Parse(tok, func(*jwt.Token) (any, error) { return []byte(projectKey), nil }); err != nil {
		t.Errorf("event token does not verify with the project key: %v", err)
	}
	if _, err := jwt.Parse(tok, func(*jwt.Token) (any, error) { return []byte(testSigningKey), nil }); err == nil {
		t.Error("event token still verifies with signingKey")
	}
}

// Core strips signingKey from a consumer's view (provision-only): the project
// key signs, and a project without one fails naming the secret to seal.
func TestProcess_ConsumerWithoutSigningKey(t *testing.T) {
	RegisterTestingT(t)
	const projectKey = "the-project-key-for-app-0123456789abcdef"
	resolve := func(_ context.Context, ref string) (string, bool, error) {
		if ref == "my-notifier-project-key--app" {
			return projectKey, true, nil
		}
		return "", false, nil
	}
	in := consumerInput("app--staging", "notify.example.com")
	delete(in.Descriptor.Config.Config.(map[string]any), "signingKey")

	c := newCollector("app--staging")
	Expect(runProcessWith(t, in, c, ProcessorConfig{Project: "app", ResolveSecret: resolve})).To(Succeed())
	tok := envVar(t, c.SecretEnvVariables(), "SC_NOTIFY_TOKEN").Value
	_, err := jwt.Parse(tok, func(*jwt.Token) (any, error) { return []byte(projectKey), nil })
	Expect(err).ToNot(HaveOccurred())

	err = runProcessWith(t, in, newCollector("app--staging"), ProcessorConfig{Project: "other", ResolveSecret: resolve})
	Expect(err).To(MatchError(ContainSubstring(`"my-notifier-project-key--other"`)))
}
