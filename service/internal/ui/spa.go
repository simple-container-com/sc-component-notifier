// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package ui

import (
	"io/fs"
	"net/http"
	"path"
	"strings"
)

// Handler serves the embedded SPA with a fallback to index.html for
// client-side routes.
//
// A bare http.FileServer is NOT enough once the SPA has more than one
// page. The router puts real URLs in the address bar (/channels,
// /deliveries), and those paths do not exist in dist/ — so a reload, a
// bookmark, or a link pasted into an incident channel would 404 on a
// page that works perfectly when reached by clicking. The symptom is
// confined to the second visit, which is exactly when an operator is
// under pressure.
//
// The fallback is deliberately narrow. Three kinds of request are NOT
// rewritten:
//
//   - Anything with an extension (.js, .css, .map, .png). A missing
//     asset must stay a 404: answering it with index.html makes the
//     browser parse HTML as JavaScript and report "Unexpected token '<'"
//     — which sends whoever reads it looking for a syntax error in the
//     bundle instead of a missing file. This is the one that bites,
//     because it turns a cache-busting mistake after a deploy into a
//     mystery.
//   - /api/*, in case the mount order ever changes. Routed requests
//     never reach here today (chi matches the API routes first), but a
//     JSON client that received an HTML 200 for a mistyped endpoint
//     would report a parse error rather than the 404 it asked for.
//   - Anything that is not GET or HEAD. A POST to an unknown path is a
//     client bug; replying 200 with a document hides it.
func Handler(dist fs.FS) http.Handler {
	files := http.FileServer(http.FS(dist))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !spaFallbackApplies(r, dist) {
			files.ServeHTTP(w, r)
			return
		}
		// Served by rewriting the path rather than by reading the file
		// here, so the FileServer still sets Content-Type,
		// Last-Modified and handles conditional requests — and the
		// status stays 200. A 404 carrying the document would make the
		// SPA load while every uptime check on the page reported it
		// down.
		//
		// Rewritten to "/" and NOT to "/index.html": http.FileServer
		// canonicalises an explicit index.html away with a 301 to "./".
		// A browser follows that, so a reload of /channels would land
		// on / — the address bar loses the path and the operator is
		// dropped on the first page. The directory index at "/" serves
		// the same bytes with a 200 and no redirect.
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/"
		r2.URL.RawPath = ""
		files.ServeHTTP(w, r2)
	})
}

// spaFallbackApplies reports whether this request should be answered
// with the SPA shell instead of a 404.
func spaFallbackApplies(r *http.Request, dist fs.FS) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	p := r.URL.Path
	if strings.HasPrefix(p, "/api/") || p == "/api" {
		return false
	}
	// An extension means an asset, and a missing asset stays a 404.
	if path.Ext(p) != "" {
		return false
	}
	// Only when the path does not exist: an existing file (or a
	// directory with an index) is served as itself.
	name := strings.TrimPrefix(path.Clean(p), "/")
	if name == "" || name == "." {
		return false
	}
	if _, err := fs.Stat(dist, name); err == nil {
		return false
	}
	return true
}
