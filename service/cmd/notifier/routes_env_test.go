// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"strings"
	"testing"
)

func TestLoadManagedRoutesAbsentIsNoRoutes(t *testing.T) {
	// Unset and whitespace-only must both mean "the operator declared no
	// routes", which is the DoD state: byte-identical to the pre-routes
	// behaviour, each channel's own filters deciding.
	for name, raw := range map[string]string{"unset": "", "blank": "   ", "empty array": "[]"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("NOTIFIER_ROUTES", raw)
			got, err := loadManagedRoutes()
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if len(got) != 0 {
				t.Fatalf("got %d routes, want none: %+v", len(got), got)
			}
		})
	}
}

func TestLoadManagedRoutesDecodesTheWholeMatchBlock(t *testing.T) {
	t.Setenv("NOTIFIER_ROUTES", `[
		{"name":"pager","match":{"minSeverity":"error","maxSeverity":"critical",
		 "sources":["my-backup"],"kinds":["backup.failed"],"labels":{"env":"prod"}},
		 "channels":["ops","oncall"],"stop":true,"cooldown":"90s"},
		{"name":"chat","enabled":false,"channels":["ops"]}
	]`)
	got, err := loadManagedRoutes()
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d routes, want 2: %+v", len(got), got)
	}

	// Every field on the wire must survive the hop. A silently dropped
	// `labels` or `maxSeverity` is a route that matches more than the
	// operator wrote, which is the failure mode that pages people.
	r := got[0]
	if r.Name != "pager" || !r.Enabled || r.MinSeverity != "error" || r.MaxSeverity != "critical" ||
		!r.Stop || r.Cooldown != "90s" {
		t.Errorf("scalars: %+v", r)
	}
	if len(r.Sources) != 1 || r.Sources[0] != "my-backup" {
		t.Errorf("sources: %+v", r.Sources)
	}
	if len(r.Kinds) != 1 || r.Kinds[0] != "backup.failed" {
		t.Errorf("kinds: %+v", r.Kinds)
	}
	if r.Labels["env"] != "prod" || len(r.Labels) != 1 {
		t.Errorf("labels: %+v", r.Labels)
	}
	if len(r.Channels) != 2 || r.Channels[0] != "ops" || r.Channels[1] != "oncall" {
		t.Errorf("channels: %+v", r.Channels)
	}

	// The declared cooldown string is carried verbatim, not re-formatted:
	// the operator reads it back in the SPA.
	if got[0].Cooldown != "90s" {
		t.Errorf("cooldown %q must round-trip as written", got[0].Cooldown)
	}
}

func TestLoadManagedRoutesEnabledDefaultsToTrue(t *testing.T) {
	// `enabled` is a pointer precisely so an omitted key can mean true: a
	// route an operator wrote is one they want. A plain bool would silently
	// disable every route that did not spell it out.
	for name, tc := range map[string]struct {
		raw  string
		want bool
	}{
		"omitted":        {`[{"name":"r","channels":["ops"]}]`, true},
		"explicit true":  {`[{"name":"r","channels":["ops"],"enabled":true}]`, true},
		"explicit false": {`[{"name":"r","channels":["ops"],"enabled":false}]`, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("NOTIFIER_ROUTES", tc.raw)
			got, err := loadManagedRoutes()
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if got[0].Enabled != tc.want {
				t.Fatalf("Enabled = %v, want %v", got[0].Enabled, tc.want)
			}
		})
	}
}

func TestLoadManagedRoutesRejects(t *testing.T) {
	for name, tc := range map[string]struct {
		raw  string
		want string
	}{
		"not JSON":           {`{`, "parse NOTIFIER_ROUTES"},
		"object not array":   {`{"name":"r"}`, "parse NOTIFIER_ROUTES"},
		"unnamed route":      {`[{"channels":["ops"]}]`, "route #0 has no name"},
		"second unnamed":     {`[{"name":"a","channels":["ops"]},{"channels":["ops"]}]`, "route #1 has no name"},
		"duplicate names":    {`[{"name":"a","channels":["x"]},{"name":"a","channels":["y"]}]`, "duplicate route name"},
		"no channels":        {`[{"name":"a"}]`, "channel"},
		"unknown severity":   {`[{"name":"a","channels":["x"],"match":{"minSeverity":"loud"}}]`, "minSeverity"},
		"inverted range":     {`[{"name":"a","channels":["x"],"match":{"minSeverity":"critical","maxSeverity":"info"}}]`, "maxSeverity"},
		"bad cooldown":       {`[{"name":"a","channels":["x"],"cooldown":"15 minutes"}]`, "cooldown"},
		"reserved -legacy":   {`[{"name":"ops-legacy","channels":["x"]}]`, "-legacy"},
		"defaults also read": {`[{"name":"a","channels":["x"]}]`, "no fallback channel exists"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("NOTIFIER_ROUTES", tc.raw)
			if name == "defaults also read" {
				// loadManagedRoutes validates the table AND the defaults
				// together, because a route's stop semantics and the
				// fallback are one decision. A bad NOTIFIER_DEFAULTS must
				// not slip through just because the routes themselves are
				// fine.
				t.Setenv("NOTIFIER_DEFAULTS", `{"minSeverity":"error"}`)
			}
			_, err := loadManagedRoutes()
			if err == nil {
				t.Fatalf("%s was accepted", name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestLoadRoutingDefaultsAbsentIsNil(t *testing.T) {
	// nil and &RoutingDefaults{} are DIFFERENT instructions to the
	// registry: nil leaves a UI-set fallback alone, an empty block clears
	// it. Collapsing them would silently delete an operator's SPA config on
	// the next deploy of a stack that never declared `defaults`.
	for name, raw := range map[string]string{"unset": "", "blank": "  "} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("NOTIFIER_DEFAULTS", raw)
			got, err := loadRoutingDefaults()
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if got != nil {
				t.Fatalf("got %+v, want nil", got)
			}
		})
	}

	t.Setenv("NOTIFIER_DEFAULTS", `{}`)
	got, err := loadRoutingDefaults()
	if err != nil {
		t.Fatalf("an empty object is a legitimate 'clear the fallback': %v", err)
	}
	if got == nil {
		t.Fatal("an empty object must be a non-nil empty declaration, not nil")
	}
	if got.Channel != "" || got.MinSeverity != "" {
		t.Fatalf("got %+v, want both fields empty", got)
	}
}

func TestLoadRoutingDefaults(t *testing.T) {
	t.Setenv("NOTIFIER_DEFAULTS", `{"channel":"ops","minSeverity":"warning"}`)
	got, err := loadRoutingDefaults()
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if got == nil || got.Channel != "ops" || got.MinSeverity != "warning" {
		t.Fatalf("got %+v", got)
	}

	// Channel alone is legitimate: the floor then falls back to `error`,
	// not `warning`, because the catch-all is the storm-prone destination.
	t.Setenv("NOTIFIER_DEFAULTS", `{"channel":"ops"}`)
	got, err = loadRoutingDefaults()
	if err != nil || got == nil || got.Channel != "ops" || got.MinSeverity != "" {
		t.Fatalf("got %+v %v", got, err)
	}
	if got.ResolvedMinSeverity() != "error" {
		t.Fatalf("resolved floor = %q, want error", got.ResolvedMinSeverity())
	}
}

func TestLoadRoutingDefaultsRejects(t *testing.T) {
	for name, tc := range map[string]struct {
		raw  string
		want string
	}{
		"not JSON":          {`{`, "parse NOTIFIER_DEFAULTS"},
		"array not object":  {`[{"channel":"ops"}]`, "parse NOTIFIER_DEFAULTS"},
		"unknown severity":  {`{"channel":"ops","minSeverity":"loud"}`, "minSeverity"},
		"floor no channel":  {`{"minSeverity":"error"}`, "no fallback channel exists"},
		"severity is cased": {`{"channel":"ops","minSeverity":"ERROR"}`, "minSeverity"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("NOTIFIER_DEFAULTS", tc.raw)
			_, err := loadRoutingDefaults()
			if err == nil {
				t.Fatalf("%s was accepted", name)
			}
			if !strings.Contains(err.Error(), "NOTIFIER_DEFAULTS") {
				t.Errorf("err = %q must name the variable the operator has to fix", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}
