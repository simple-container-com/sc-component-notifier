// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/simple-container-com/sc-component-notifier/service/internal/tenant"
)

// TenantsDeregister returns the handler for DELETE /api/v1/tenants/{stack}.
//
// Soft: the row stays, marked softDeleted with deregisteredAt, so the SPA
// can still show that the publisher existed. An operator may retire any
// tenant; a publisher only itself, with a register or deregister token
// whose tenant claim is exactly the path's stack. Event tokens are not
// accepted: they are long-lived and sit in the publisher's environment.
// A publisher's deregister keeps (or first sets) the tenant's project
// binding; an operator's removes it, which is how a tenant is unbound.
func TenantsDeregister(store tenant.Store, now func() time.Time) http.HandlerFunc {
	if now == nil {
		now = time.Now
	}
	return func(w http.ResponseWriter, r *http.Request) {
		stack := chi.URLParam(r, "stack")
		if stack == "" {
			writeErr(w, http.StatusBadRequest, "stack path param required")
			return
		}
		claims := ClaimsFromContext(r.Context())
		if !mayDeregister(claims, stack) {
			writeErr(w, http.StatusForbidden, "token must be an operator token, or a register/deregister token for this stack")
			return
		}
		rec, found, err := store.Get(r.Context(), stack)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "lookup failed")
			return
		}
		if !found {
			writeErr(w, http.StatusNotFound, "tenant not registered")
			return
		}
		if claims.Op == OpOperator {
			rec.Project = ""
		} else {
			if !tenantProjectAllowed(w, claims, rec.Project) {
				return
			}
			if rec.Project == "" {
				rec.Project = claims.bindProject()
			}
		}
		at := now().UTC()
		rec.SoftDeleted = true
		rec.DeregisteredAt = &at
		if err := store.Upsert(r.Context(), rec); err != nil {
			slog.Error("tenant deregister failed", "stackName", stack, "err", err)
			writeErr(w, http.StatusInternalServerError, "deregister failed")
			return
		}
		slog.Info("tenant deregistered", "stackName", stack, "by", claims.Op)
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "stackName": stack, "deregisteredAt": at})
	}
}

func mayDeregister(claims *Claims, stack string) bool {
	if claims == nil {
		return false
	}
	if claims.Op == OpOperator {
		return true
	}
	return (claims.Op == OpRegister || claims.Op == OpDeregister) && claims.Tenant != "" && claims.Tenant == stack
}
