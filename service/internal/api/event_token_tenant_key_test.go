// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

// A refreshed event token is signed with the tenant's derived key, so it
// keeps working once master-signed tenant tokens are refused.
func TestEventTokenRefresh_SignsWithTenantKey(t *testing.T) {
	p := EventTokenPolicy{SigningKey: []byte(tkMaster)}
	h := KeyedJWTMiddleware(tkKeys(true))(p.Refresh())
	for _, key := range [][]byte{[]byte(tkMaster), tenantSigningKey([]byte(tkMaster), "tenant-a")} {
		code, body := tkDo(h, tkMint(t, key, OpEvent, "tenant-a"))
		if code != http.StatusOK {
			t.Fatalf("refresh: %d %s", code, body)
		}
		var resp EventTokenRefreshResponse
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatal(err)
		}
		if c, _ := tkServe(tkKeys(false), resp.Token); c != http.StatusOK {
			t.Errorf("refreshed token refused with legacy off: %d", c)
		}
		if _, err := jwt.Parse(resp.Token, func(*jwt.Token) (any, error) { return []byte(tkMaster), nil }); err == nil {
			t.Error("refreshed token verifies against the master key")
		}
	}
}
