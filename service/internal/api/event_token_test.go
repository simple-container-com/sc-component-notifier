// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	. "github.com/onsi/gomega"
)

func mintClaims(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(testKey))
	Expect(err).ToNot(HaveOccurred())
	return s
}

func eventTokenMux(p EventTokenPolicy) http.Handler {
	mux := http.NewServeMux()
	auth := JWTMiddleware([]byte(testKey))
	mux.Handle("POST /api/v1/events/token", auth(p.Admit(p.Refresh())))
	mux.Handle("POST /api/v1/events", auth(p.Admit(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))))
	return mux
}

func post(h http.Handler, path, header, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, nil)
	req.Header.Set(header, "Bearer "+token)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestEventTokenRefreshKeepsTenantAndBoundsLifetime(t *testing.T) {
	RegisterTestingT(t)
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	p := EventTokenPolicy{SigningKey: []byte(testKey), TTL: 48 * time.Hour, Now: func() time.Time { return now }}

	legacy := mintClaims(t, jwt.MapClaims{"op": "event", "tenant": "pub-a", "iat": now.Add(-400 * 24 * time.Hour).Unix()})
	rr := post(eventTokenMux(p), "/api/v1/events/token", "Authorization", legacy)
	Expect(rr.Code).To(Equal(http.StatusOK), rr.Body.String())

	var resp EventTokenRefreshResponse
	Expect(json.Unmarshal(rr.Body.Bytes(), &resp)).To(Succeed())
	Expect(resp.ExpiresAt).To(Equal(now.Add(48 * time.Hour)))

	claims := &Claims{}
	_, err := jwt.ParseWithClaims(resp.Token, claims, func(*jwt.Token) (any, error) { return tenantSigningKey([]byte(testKey), "pub-a"), nil },
		jwt.WithTimeFunc(func() time.Time { return now }))
	Expect(err).ToNot(HaveOccurred())
	Expect(claims.Op).To(Equal(OpEvent))
	Expect(claims.Tenant).To(Equal("pub-a"))
	Expect(claims.ExpiresAt).ToNot(BeNil())
}

func TestEventTokenRefreshRefusesOtherOps(t *testing.T) {
	RegisterTestingT(t)
	p := EventTokenPolicy{SigningKey: []byte(testKey)}
	for _, op := range []string{"register", "scheduler", "operator", ""} {
		rr := post(eventTokenMux(p), "/api/v1/events/token", "Authorization", mintOpJWT(t, op, "pub-a"))
		Expect(rr.Code).To(Equal(http.StatusForbidden), "op %q could mint an event token", op)
	}
	rr := post(eventTokenMux(p), "/api/v1/events/token", "Authorization", mintOpJWT(t, "event", ""))
	Expect(rr.Code).To(Equal(http.StatusUnauthorized))
}

func TestEventTokenExpiredIsRejected(t *testing.T) {
	RegisterTestingT(t)
	expired := mintClaims(t, jwt.MapClaims{
		"op": "event", "tenant": "pub-a",
		"iat": time.Now().Add(-2 * time.Hour).Unix(), "exp": time.Now().Add(-time.Hour).Unix(),
	})
	p := EventTokenPolicy{SigningKey: []byte(testKey)}
	Expect(post(eventTokenMux(p), "/api/v1/events", "Authorization", expired).Code).To(Equal(http.StatusUnauthorized))
	Expect(post(eventTokenMux(p), "/api/v1/events/token", "Authorization", expired).Code).To(Equal(http.StatusUnauthorized))
}

func TestEventTokenRevocationCutoff(t *testing.T) {
	RegisterTestingT(t)
	cut := time.Now().Add(-time.Hour)
	p := EventTokenPolicy{SigningKey: []byte(testKey), MinIssuedAt: cut}

	old := mintClaims(t, jwt.MapClaims{"op": "event", "tenant": "pub-a", "iat": cut.Add(-time.Minute).Unix()})
	noIat := mintClaims(t, jwt.MapClaims{"op": "event", "tenant": "pub-a"})
	fresh := mintOpJWT(t, "event", "pub-a")

	for _, tok := range []string{old, noIat} {
		Expect(post(eventTokenMux(p), "/api/v1/events", "Authorization", tok).Code).To(Equal(http.StatusUnauthorized))
		Expect(post(eventTokenMux(p), "/api/v1/events/token", "Authorization", tok).Code).To(Equal(http.StatusUnauthorized))
	}
	Expect(post(eventTokenMux(p), "/api/v1/events", "Authorization", fresh).Code).To(Equal(http.StatusAccepted))
	Expect(post(eventTokenMux(p), "/api/v1/events/token", "Authorization", fresh).Code).To(Equal(http.StatusOK))

	// Revocation applies to event tokens only; a scheduler token minted
	// before the cut-off is not an event credential.
	sched := mintClaims(t, jwt.MapClaims{"op": "scheduler", "iat": cut.Add(-time.Minute).Unix()})
	Expect(post(eventTokenMux(p), "/api/v1/events", "Authorization", sched).Code).To(Equal(http.StatusAccepted))
}

func TestAppAuthHeader(t *testing.T) {
	RegisterTestingT(t)
	p := EventTokenPolicy{SigningKey: []byte(testKey)}
	valid := mintOpJWT(t, "event", "pub-a")
	oidc := "eyJhbGciOiJSUzI1NiIsImtpZCI6ImsxIn0.eyJhdWQiOiJodHRwczovL3gucnVuLmFwcCJ9.c2ln"

	send := func(xsc, authz string) int {
		req := httptest.NewRequest("POST", "/api/v1/events", nil)
		if xsc != "" {
			req.Header.Set(AppAuthHeader, xsc)
		}
		if authz != "" {
			req.Header.Set("Authorization", authz)
		}
		rr := httptest.NewRecorder()
		eventTokenMux(p).ServeHTTP(rr, req)
		return rr.Code
	}

	Expect(send("Bearer "+valid, "")).To(Equal(http.StatusAccepted))
	Expect(send("Bearer "+valid, "Bearer "+oidc)).To(Equal(http.StatusAccepted), "OIDC in Authorization must not interfere")
	Expect(send("", "Bearer "+valid)).To(Equal(http.StatusAccepted), "Authorization still works without X-SC")
	Expect(send("Bearer garbage", "Bearer "+valid)).To(Equal(http.StatusUnauthorized), "invalid X-SC must not fall back")
	Expect(send(valid, "Bearer "+valid)).To(Equal(http.StatusUnauthorized), "X-SC without Bearer must not fall back")
	Expect(send("", "Bearer "+oidc)).To(Equal(http.StatusUnauthorized), "an OIDC token is never an app JWT")
}

func TestMintEventTokenRefusesNonPositiveTTL(t *testing.T) {
	for _, ttl := range []time.Duration{0, -time.Hour} {
		if tok, _, err := MintEventToken([]byte("k"), "t", ttl, time.Now()); err == nil {
			t.Fatalf("ttl %s minted an already-expired token %q", ttl, tok)
		}
	}
}
