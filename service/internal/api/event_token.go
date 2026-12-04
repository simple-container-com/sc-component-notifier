// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// DefaultEventTokenTTL bounds a publisher's event token. Every deploy of
// the publisher re-mints it, and a running publisher can renew it before
// expiry through POST /api/v1/events/token, so the bound only bites a
// token that was copied out of a publisher and kept.
const DefaultEventTokenTTL = 180 * 24 * time.Hour

// EventTokenPolicy governs op:"event" tokens beyond signature validity.
//
// MinIssuedAt is the rotation lever that does not need a signingKey
// rotation: event tokens issued before it are refused everywhere,
// including the refresh route, so a leaked token cannot renew itself
// past the cut-off. Publishers recover on their next deploy.
type EventTokenPolicy struct {
	SigningKey  []byte
	TTL         time.Duration
	MinIssuedAt time.Time
	Now         func() time.Time
}

func (p EventTokenPolicy) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p EventTokenPolicy) ttl() time.Duration {
	if p.TTL > 0 {
		return p.TTL
	}
	return DefaultEventTokenTTL
}

// revoked reports whether an event token falls before the cut-off. A
// token without iat cannot prove it is newer, so it is revoked too.
func (p EventTokenPolicy) revoked(c *Claims) bool {
	if p.MinIssuedAt.IsZero() {
		return false
	}
	return c.IssuedAt == nil || c.IssuedAt.Time.Before(p.MinIssuedAt)
}

// Admit refuses revoked event tokens with 401. Other ops pass through;
// the route's own op check still applies.
func (p EventTokenPolicy) Admit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c := ClaimsFromContext(r.Context()); c != nil && c.Op == OpEvent && p.revoked(c) {
			writeErr(w, http.StatusUnauthorized, "event token revoked: issued before the rotation cut-off; redeploy the publisher")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// MintEventToken signs an op:"event" token for tenant valid for ttl,
// carrying project as its project claim when set.
func MintEventToken(key []byte, tenant, project string, ttl time.Duration, now time.Time) (string, time.Time, error) {
	if ttl <= 0 {
		return "", time.Time{}, errors.New("event token ttl must be positive")
	}
	now = now.UTC()
	exp := now.Add(ttl)
	claims := jwt.MapClaims{
		"op":     OpEvent,
		"tenant": tenant,
		"iat":    now.Unix(),
		"nbf":    now.Unix(),
		"exp":    exp.Unix(),
	}
	if project != "" {
		claims["project"] = project
	}
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(key)
	return s, exp, err
}

// EventTokenRefreshResponse is the body of POST /api/v1/events/token.
type EventTokenRefreshResponse struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// Refresh exchanges a valid, unrevoked event token for a fresh one for
// the SAME tenant and project, signed with that project's derived key
// (SigningKey is the master). Tenant and project come from the presented
// token only, so a publisher cannot widen its scope. A token accepted as
// legacy (master-signed) is refreshed as one: its project claim is
// unauthenticated, so it never yields a project-key token. Legacy tokens
// without exp are accepted here, which is their migration path to bounded
// tokens.
func (p EventTokenPolicy) Refresh() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c := ClaimsFromContext(r.Context())
		if c == nil || c.Op != OpEvent {
			writeErr(w, http.StatusForbidden, "token op must be 'event'")
			return
		}
		if c.Tenant == "" {
			writeErr(w, http.StatusForbidden, "token carries no tenant claim")
			return
		}
		if p.revoked(c) {
			writeErr(w, http.StatusUnauthorized, "event token revoked: issued before the rotation cut-off; redeploy the publisher")
			return
		}
		key := projectSigningKey(p.SigningKey, c.Project)
		if c.legacy {
			key = p.SigningKey
		}
		tok, exp, err := MintEventToken(key, c.Tenant, c.Project, p.ttl(), p.now())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "could not mint token")
			return
		}
		writeJSON(w, http.StatusOK, EventTokenRefreshResponse{Token: tok, ExpiresAt: exp})
	}
}
