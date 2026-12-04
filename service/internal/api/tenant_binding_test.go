// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/simple-container-com/sc-component-notifier/service/internal/events"
	"github.com/simple-container-com/sc-component-notifier/service/internal/storage"
	"github.com/simple-container-com/sc-component-notifier/service/internal/tenant"
)

const bdStack = "app--staging"

type bdFixture struct {
	store *tenant.InMemoryStore
	h     http.Handler
	seq   int
}

func newBD(legacy bool) *bdFixture {
	store := tenant.NewInMemoryStore()
	evs := events.NewBlobStore(storage.NewInMemoryStore(), "")
	r := chi.NewRouter()
	r.Use(KeyedJWTMiddleware(tkKeys(legacy)))
	r.Post("/api/v1/tenants/register", TenantsRegister(store))
	r.Delete("/api/v1/tenants/{stack}", TenantsDeregister(store, nil))
	r.Post("/api/v1/events", EventsIngest(evs, events.NewRouter(evs, -1), oneChannel(), store, nil))
	return &bdFixture{store: store, h: r}
}

func (f *bdFixture) do(method, path, token string, body any) int {
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec.Code
}

func (f *bdFixture) register(token string) int {
	return f.do("POST", "/api/v1/tenants/register", token, map[string]any{"stackName": bdStack, "version": "v1", "project": "forged"})
}

func (f *bdFixture) deregister(token string) int {
	return f.do("DELETE", "/api/v1/tenants/"+bdStack, token, nil)
}

func (f *bdFixture) event(token string) int {
	f.seq++
	ev := validEvent()
	ev["id"] = fmt.Sprintf("bd-%d", f.seq)
	return f.do("POST", "/api/v1/events", token, ev)
}

func (f *bdFixture) bound(t *testing.T) (string, bool) {
	t.Helper()
	rec, found, err := f.store.Get(context.Background(), bdStack)
	if err != nil || !found {
		t.Fatalf("record for %s: found=%v err=%v", bdStack, found, err)
	}
	return rec.Project, rec.SoftDeleted
}

func bdTok(t *testing.T, op, project string) string {
	return tkMint(t, tkProjectKey(project), op, bdStack, project)
}

func TestBinding_FirstRegisterBinds(t *testing.T) {
	f := newBD(false)
	if code := f.register(bdTok(t, OpRegister, "project-a")); code != http.StatusOK {
		t.Fatalf("first register got %d, want 200", code)
	}
	if p, _ := f.bound(t); p != "project-a" {
		t.Errorf("bound project = %q, want project-a (the body's project is ignored)", p)
	}
}

func TestBinding_FirstEventBinds(t *testing.T) {
	f := newBD(false)
	if code := f.event(bdTok(t, OpEvent, "project-a")); code != http.StatusAccepted {
		t.Fatalf("first event got %d, want 202", code)
	}
	if p, _ := f.bound(t); p != "project-a" {
		t.Errorf("lazily registered tenant bound to %q, want project-a", p)
	}
}

func TestBinding_FirstDeregisterBinds(t *testing.T) {
	f := newBD(true)
	if code := f.register(tkMint(t, []byte(tkMaster), OpRegister, bdStack, "")); code != http.StatusOK {
		t.Fatalf("legacy register got %d, want 200", code)
	}
	if code := f.deregister(bdTok(t, OpDeregister, "project-a")); code != http.StatusOK {
		t.Fatalf("deregister got %d, want 200", code)
	}
	if p, gone := f.bound(t); p != "project-a" || !gone {
		t.Errorf("after deregister bound=%q soft-deleted=%v, want project-a and soft-deleted", p, gone)
	}
}

func TestBinding_OtherProjectRejected(t *testing.T) {
	logs := tkLogs(t)
	f := newBD(true)
	if code := f.register(bdTok(t, OpRegister, "project-a")); code != http.StatusOK {
		t.Fatalf("project-a register got %d, want 200", code)
	}
	for name, call := range map[string]func() int{
		"register":   func() int { return f.register(bdTok(t, OpRegister, "project-b")) },
		"event":      func() int { return f.event(bdTok(t, OpEvent, "project-b")) },
		"deregister": func() int { return f.deregister(bdTok(t, OpDeregister, "project-b")) },
	} {
		logs.Reset()
		if code := call(); code != http.StatusForbidden {
			t.Errorf("%s with a valid project-b token for a project-a tenant got %d, want 403", name, code)
		}
		if l := logs.String(); !strings.Contains(l, "tenant="+bdStack) || !strings.Contains(l, "bound_project=project-a") || !strings.Contains(l, "token_project=project-b") {
			t.Errorf("%s: rejection logged %q, want tenant, bound and token project", name, l)
		}
		if p, gone := f.bound(t); p != "project-a" || gone {
			t.Errorf("%s: after rejection bound=%q soft-deleted=%v, want project-a and live", name, p, gone)
		}
	}
	// Control: the bound project still passes.
	if code := f.event(bdTok(t, OpEvent, "project-a")); code != http.StatusAccepted {
		t.Errorf("project-a event after rejections got %d, want 202", code)
	}
}

func TestBinding_LegacyDoesNotBind(t *testing.T) {
	f := newBD(true)
	if code := f.event(tkMint(t, []byte(tkMaster), OpEvent, bdStack, "project-a")); code != http.StatusAccepted {
		t.Fatalf("legacy event got %d, want 202", code)
	}
	if code := f.register(tkMint(t, []byte(tkMaster), OpRegister, bdStack, "project-a")); code != http.StatusOK {
		t.Fatalf("legacy register got %d, want 200", code)
	}
	if p, _ := f.bound(t); p != "" {
		t.Errorf("legacy event and register bound the tenant to %q, want no binding", p)
	}
	if code := f.register(bdTok(t, OpRegister, "project-b")); code != http.StatusOK {
		t.Fatalf("project-b register after legacy ones got %d, want 200", code)
	}
	// A legacy token is not held to the binding and does not move it.
	if code := f.register(tkMint(t, []byte(tkMaster), OpRegister, bdStack, "project-a")); code != http.StatusOK {
		t.Errorf("legacy register on a bound tenant got %d, want 200", code)
	}
	if code := f.event(tkMint(t, []byte(tkMaster), OpEvent, bdStack, "project-a")); code != http.StatusAccepted {
		t.Errorf("legacy event on a bound tenant got %d, want 202", code)
	}
	if p, _ := f.bound(t); p != "project-b" {
		t.Errorf("legacy calls moved the binding to %q, want project-b", p)
	}
}

func TestBinding_SoftDeleteKeepsBinding(t *testing.T) {
	f := newBD(false)
	if code := f.register(bdTok(t, OpRegister, "project-a")); code != http.StatusOK {
		t.Fatalf("register got %d, want 200", code)
	}
	if code := f.deregister(bdTok(t, OpDeregister, "project-a")); code != http.StatusOK {
		t.Fatalf("deregister got %d, want 200", code)
	}
	if p, gone := f.bound(t); p != "project-a" || !gone {
		t.Fatalf("after deregister bound=%q soft-deleted=%v, want project-a and soft-deleted", p, gone)
	}
	if code := f.event(bdTok(t, OpEvent, "project-b")); code != http.StatusForbidden {
		t.Errorf("project-b event reviving the tenant got %d, want 403", code)
	}
	if code := f.register(bdTok(t, OpRegister, "project-b")); code != http.StatusForbidden {
		t.Errorf("project-b register reviving the tenant got %d, want 403", code)
	}
	if code := f.register(bdTok(t, OpRegister, "project-a")); code != http.StatusOK {
		t.Errorf("project-a revive got %d, want 200", code)
	}
	if p, gone := f.bound(t); p != "project-a" || gone {
		t.Errorf("after revive bound=%q soft-deleted=%v, want project-a and live", p, gone)
	}
}

func TestBinding_OperatorDeregisterUnbinds(t *testing.T) {
	f := newBD(false)
	if code := f.register(bdTok(t, OpRegister, "project-a")); code != http.StatusOK {
		t.Fatalf("register got %d, want 200", code)
	}
	op := tkMint(t, []byte(tkMaster), OpOperator, "", "")
	if code := f.deregister(op); code != http.StatusOK {
		t.Fatalf("operator deregister got %d, want 200", code)
	}
	if p, _ := f.bound(t); p != "" {
		t.Fatalf("after operator deregister bound=%q, want no binding", p)
	}
	if code := f.register(bdTok(t, OpRegister, "project-b")); code != http.StatusOK {
		t.Fatalf("project-b register after operator deregister got %d, want 200", code)
	}
	if p, _ := f.bound(t); p != "project-b" {
		t.Errorf("bound project = %q, want project-b", p)
	}
}

// A project-key event whose binding cannot be read is refused rather than
// accepted unchecked.
func TestBinding_EventLookupFailureFailsClosed(t *testing.T) {
	evs := events.NewBlobStore(storage.NewInMemoryStore(), "")
	broken := &failingTenants{failGet: true}
	h := KeyedJWTMiddleware(tkKeys(true))(EventsIngest(evs, events.NewRouter(evs, -1), oneChannel(), broken, nil))
	post := func(token string) int {
		b, _ := json.Marshal(validEvent())
		req := httptest.NewRequest("POST", "/api/v1/events", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := post(bdTok(t, OpEvent, "project-a")); code != http.StatusInternalServerError {
		t.Errorf("project-key event with an unreadable tenant store got %d, want 500", code)
	}
	if code := post(tkMint(t, []byte(tkMaster), OpEvent, bdStack, "")); code != http.StatusAccepted {
		t.Errorf("legacy event with an unreadable tenant store got %d, want 202", code)
	}
}
