// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package ui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

// testDist is a stand-in for the embedded dist/, with the shapes that
// matter: the shell, a hashed asset, a nested asset directory, and an
// extension-less real file (see TestSPARealFileWithoutAnExtension).
func testDist() fstest.MapFS {
	return fstest.MapFS{
		"index.html":              {Data: []byte("<!doctype html><div id=root></div>")},
		"assets/index-abc123.js":  {Data: []byte("console.log('bundle')")},
		"assets/index-abc123.css": {Data: []byte(".a{}")},
		"favicon.svg":             {Data: []byte("<svg/>")},
		"_headers":                {Data: []byte("/*\n  X-Frame-Options: DENY")},
	}
}

func get(t *testing.T, h http.Handler, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(method, target, nil))
	return rr
}

func TestSPAServesRealFilesAsThemselves(t *testing.T) {
	h := Handler(testDist())

	for _, tc := range []struct {
		path string
		want string
	}{
		{"/assets/index-abc123.js", "console.log('bundle')"},
		{"/assets/index-abc123.css", ".a{}"},
		{"/favicon.svg", "<svg/>"},
		// The root is served by the FileServer's own directory-index
		// handling, not by the fallback.
		{"/", "<!doctype html><div id=root></div>"},
	} {
		rr := get(t, h, http.MethodGet, tc.path)
		if rr.Code != http.StatusOK {
			t.Errorf("GET %s: status %d, want 200", tc.path, rr.Code)
			continue
		}
		if body, _ := io.ReadAll(rr.Body); string(body) != tc.want {
			t.Errorf("GET %s: body %q, want %q", tc.path, body, tc.want)
		}
	}
}

// TestSPAIndexHTMLRedirectsToRoot pins the behaviour that dictates how
// the fallback rewrites.
//
// http.FileServer canonicalises an explicit /index.html away with a 301
// to "./". That is fine for a direct request, and fatal as a fallback
// target: a browser follows the redirect, so answering a reload of
// /channels by rewriting to /index.html would land the operator on /
// with the path gone from the address bar — the deep-link bug, still
// there, now wearing a 301. Hence Handler rewrites to "/".
func TestSPAIndexHTMLRedirectsToRoot(t *testing.T) {
	h := Handler(testDist())

	rr := get(t, h, http.MethodGet, "/index.html")
	if rr.Code != http.StatusMovedPermanently {
		t.Fatalf("GET /index.html: status %d, want 301 — if the FileServer stopped canonicalising, revisit the rewrite target in Handler", rr.Code)
	}
	if loc := rr.Header().Get("Location"); loc != "./" {
		t.Errorf("GET /index.html: Location %q, want \"./\"", loc)
	}
}

// TestSPARealFileWithoutAnExtension pins the existence check as load
// bearing on its own.
//
// Every file vite emits today has an extension, so the extension check
// above already answers for all of them and the fs.Stat call looks like
// belt-and-braces. It is not: an extension-less file served from dist/
// — a `_headers`, a `.well-known` document, a `robots` written without
// one — would be shadowed by the shell, returning HTML with a 200 to
// something that parses it as anything but. The failure is silent on
// both ends, so the check is tested rather than trusted.
func TestSPARealFileWithoutAnExtension(t *testing.T) {
	h := Handler(testDist())

	rr := get(t, h, http.MethodGet, "/_headers")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /_headers: status %d, want 200", rr.Code)
	}
	body, _ := io.ReadAll(rr.Body)
	if string(body) != "/*\n  X-Frame-Options: DENY" {
		t.Errorf("GET /_headers: body %q — an extension-less REAL file must be served as itself, not replaced by the SPA shell", body)
	}
}

func TestSPADeepLinksServeTheShell(t *testing.T) {
	h := Handler(testDist())

	// Every page the router owns. A reload or a pasted link on any of
	// these must load the SPA, not a 404 — this is the whole reason the
	// handler exists rather than a bare http.FileServer.
	for _, p := range []string{
		"/channels",
		"/routing",
		"/defaults",
		"/deliveries",
		"/tenants",
		// A nested path, in case a future page takes a parameter.
		"/channels/ops-telegram",
		// A path that looks like a directory.
		"/deliveries/",
	} {
		rr := get(t, h, http.MethodGet, p)
		if rr.Code != http.StatusOK {
			t.Errorf("GET %s: status %d, want 200 with the SPA shell — a client-side route must survive a reload", p, rr.Code)
			continue
		}
		body, _ := io.ReadAll(rr.Body)
		if string(body) != "<!doctype html><div id=root></div>" {
			t.Errorf("GET %s: body %q, want the index.html shell", p, body)
		}
		if ct := rr.Header().Get("Content-Type"); ct == "" {
			t.Errorf("GET %s: no Content-Type; the rewrite must go back through the FileServer so it still sniffs one", p)
		}
	}
}

func TestSPAMissingAssetStaysA404(t *testing.T) {
	h := Handler(testDist())

	// The failure this guards: answering a missing bundle with
	// index.html makes the browser parse HTML as JavaScript and report
	// "Unexpected token '<'", which reads as a corrupt build rather
	// than a missing file. A stale index referencing a deleted hashed
	// asset after a deploy is exactly how that happens.
	for _, p := range []string{
		"/assets/index-deadbee.js",
		"/assets/index-deadbee.css",
		"/assets/index-abc123.js.map",
		"/nope.png",
		"/manifest.json",
	} {
		rr := get(t, h, http.MethodGet, p)
		if rr.Code != http.StatusNotFound {
			t.Errorf("GET %s: status %d, want 404 — a missing ASSET must not be answered with the SPA shell", p, rr.Code)
		}
	}
}

func TestSPADoesNotSwallowAPIPaths(t *testing.T) {
	h := Handler(testDist())

	// chi matches the API routes before this handler today, so these
	// never arrive. Pinned anyway: a JSON client that got an HTML 200
	// for a mistyped endpoint would report a parse error instead of the
	// 404 it asked for, and the mount order is one edit away.
	for _, p := range []string{"/api", "/api/v1/channels", "/api/v1/nope"} {
		rr := get(t, h, http.MethodGet, p)
		if rr.Code != http.StatusNotFound {
			t.Errorf("GET %s: status %d, want 404 — /api must never be answered with the SPA shell", p, rr.Code)
		}
	}
}

func TestSPAFallbackIsGETAndHEADOnly(t *testing.T) {
	h := Handler(testDist())

	// HEAD gets the fallback (a browser's own preflight of a bookmark);
	// a write to an unknown path is a client bug and stays a 404.
	if rr := get(t, h, http.MethodHead, "/channels"); rr.Code != http.StatusOK {
		t.Errorf("HEAD /channels: status %d, want 200", rr.Code)
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		rr := get(t, h, m, "/channels")
		if rr.Code == http.StatusOK {
			t.Errorf("%s /channels: 200 — a write to an unknown path must not be answered with the SPA shell", m)
		}
	}
}

func TestSPAFallbackDoesNotEscapeTheEmbeddedTree(t *testing.T) {
	h := Handler(testDist())

	// Traversal attempts are the FileServer's job (it cleans the path),
	// but the fallback adds a second decision point and this pins that
	// it did not open one: nothing outside dist/ is reachable, and a
	// cleaned path landing on a real file is served as that file.
	for _, p := range []string{
		"/../ui.go",
		"/..%2fui.go",
		"/assets/../../spa.go",
	} {
		rr := get(t, h, http.MethodGet, p)
		if body, _ := io.ReadAll(rr.Body); strings.Contains(string(body), "package ui") {
			t.Errorf("GET %s: served Go source from outside dist/", p)
		}
	}
}
