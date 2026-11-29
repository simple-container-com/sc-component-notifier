// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"

	"github.com/simple-container-com/sc-component-notifier/service/internal/tenant"
)

func tokenFor(t *testing.T, op, tenantName string) string {
	t.Helper()
	now := time.Now()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"op": op, "tenant": tenantName, "iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
	}).SignedString([]byte(testKey))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func tenantsRouter(store tenant.Store) http.Handler {
	r := chi.NewRouter()
	r.Group(func(r chi.Router) {
		r.Use(JWTMiddleware([]byte(testKey)))
		r.Post("/api/v1/tenants/register", TenantsRegister(store))
		r.Get("/api/v1/tenants", TenantsList(store))
		r.Delete("/api/v1/tenants/{stack}", TenantsDeregister(store, nil))
	})
	return r
}

func call(h http.Handler, method, path, token string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestTenantsDeregister_ScopedToTheOwnStack(t *testing.T) {
	store := tenant.NewInMemoryStore()
	h := tenantsRouter(store)
	for _, s := range []string{"mine--staging", "other--staging"} {
		body, _ := json.Marshal(map[string]any{"stackName": s, "version": "v1"})
		if rr := call(h, "POST", "/api/v1/tenants/register", tokenFor(t, "register", s), body); rr.Code != http.StatusOK {
			t.Fatalf("seed %s: %d", s, rr.Code)
		}
	}

	if rr := call(h, "DELETE", "/api/v1/tenants/other--staging", "", nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: %d, want 401", rr.Code)
	}
	for _, op := range []string{"register", "deregister", "event", "scheduler"} {
		if rr := call(h, "DELETE", "/api/v1/tenants/other--staging", tokenFor(t, op, "mine--staging"), nil); rr.Code != http.StatusForbidden {
			t.Fatalf("%s token for another stack: %d, want 403", op, rr.Code)
		}
	}
	if rr := call(h, "DELETE", "/api/v1/tenants/other--staging", tokenFor(t, "event", "other--staging"), nil); rr.Code != http.StatusForbidden {
		t.Fatalf("event token for the own stack: %d, want 403", rr.Code)
	}
	if rec, _, _ := store.Get(context.Background(), "other--staging"); rec.SoftDeleted {
		t.Fatal("a refused deregister marked the tenant")
	}

	if rr := call(h, "DELETE", "/api/v1/tenants/mine--staging", tokenFor(t, "deregister", "mine--staging"), nil); rr.Code != http.StatusOK {
		t.Fatalf("own deregister: %d %s", rr.Code, rr.Body.String())
	}
	if rr := call(h, "DELETE", "/api/v1/tenants/ghost--staging", tokenFor(t, "operator", ""), nil); rr.Code != http.StatusNotFound {
		t.Fatalf("unknown tenant: %d, want 404", rr.Code)
	}

	rr := call(h, "GET", "/api/v1/tenants", tokenFor(t, "operator", ""), nil)
	var list struct {
		Tenants []tenant.Record `json:"tenants"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	for _, r := range list.Tenants {
		switch r.StackName {
		case "mine--staging":
			if !r.SoftDeleted || r.DeregisteredAt == nil {
				t.Fatalf("deregistered tenant not visible as such in the list: %+v", r)
			}
		case "other--staging":
			if r.SoftDeleted || r.DeregisteredAt != nil {
				t.Fatalf("untouched tenant marked: %+v", r)
			}
		}
	}

	body, _ := json.Marshal(map[string]any{"stackName": "mine--staging", "version": "v2", "softDeleted": true, "deregisteredAt": time.Now()})
	if rr := call(h, "POST", "/api/v1/tenants/register", tokenFor(t, "register", "mine--staging"), body); rr.Code != http.StatusOK {
		t.Fatalf("re-register: %d", rr.Code)
	}
	if rec, _, _ := store.Get(context.Background(), "mine--staging"); rec.SoftDeleted || rec.DeregisteredAt != nil {
		t.Fatalf("re-registration must clear the deregistration: %+v", rec)
	}
}
