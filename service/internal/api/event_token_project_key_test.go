// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

func tkRefresh(t *testing.T, token string) string {
	t.Helper()
	p := EventTokenPolicy{SigningKey: []byte(tkMaster)}
	code, body := tkDo(KeyedJWTMiddleware(tkKeys(true))(p.Refresh()), token)
	if code != http.StatusOK {
		t.Fatalf("refresh: %d %s", code, body)
	}
	var resp EventTokenRefreshResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.Token
}

// A refreshed project-key event token keeps its tenant and project and is
// signed with the project's key, so it works once legacy keys are refused.
func TestEventTokenRefresh_SignsWithProjectKey(t *testing.T) {
	tok := tkRefresh(t, tkMint(t, tkProjectKey("project-a"), OpEvent, "app--staging", "project-a"))
	code, c := tkServe(tkKeys(false), tok)
	if code != http.StatusOK || c.Tenant != "app--staging" || c.Project != "project-a" {
		t.Errorf("refreshed token with legacy off: %d claims %+v, want 200 for app--staging in project-a", code, c)
	}
	if _, err := jwt.Parse(tok, func(*jwt.Token) (any, error) { return []byte(tkMaster), nil }); err == nil {
		t.Error("refreshed token verifies against the master key")
	}
}

// A legacy event token is refreshed as a legacy token: its project claim is
// unauthenticated, so it must not come back signed with that project's key.
func TestEventTokenRefresh_LegacyStaysLegacy(t *testing.T) {
	tok := tkRefresh(t, tkMint(t, []byte(tkMaster), OpEvent, "app--staging", "project-a"))
	if code, _ := tkServe(tkKeys(false), tok); code != http.StatusUnauthorized {
		t.Errorf("refreshed legacy token with legacy off got %d, want 401", code)
	}
	code, c := tkServe(tkKeys(true), tok)
	if code != http.StatusOK || !c.legacy || c.Tenant != "app--staging" {
		t.Errorf("refreshed legacy token with legacy on: %d claims %+v, want 200 marked legacy", code, c)
	}
}
