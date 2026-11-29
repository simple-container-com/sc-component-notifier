// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/simple-container-com/api/pkg/api/logger"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
)

// decodeDefaults is the plugin's advertised defaults as a map, the way
// SC core sees them before the operator's raw is merged on top.
func decodeDefaults(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(componentDefaultsJSON, &m); err != nil {
		t.Fatalf("unmarshal componentDefaultsJSON: %v", err)
	}

	return m
}

// resolveDefaults runs the REAL pipeline a deploy runs: the plugin's
// defaults through InterpolateDefaults, then through a collector
// carrying the tpl extension PreProvision lands, then
// ResolvePlaceholders.
func resolveDefaults(t *testing.T) map[string]any {
	t.Helper()
	interpolated := pApi.InterpolateDefaults(decodeDefaults(t), pApi.DefaultsContext{
		Name:  "my-notifier",
		Env:   "staging",
		Stack: "infra",
	})
	collector := pApi.NewComputeContextCollector(context.Background(), logger.New(), "infra", "staging")
	collector.AddResourceTplExtension("my-notifier", map[string]string{
		"scheduler-token":      "tok-from-preprovision",
		"self-url":             "https://notify.example.com",
		"storage-bucket":       "notifier-data--staging",
		"storage-region":       "eu-central-1",
		"storage-prefix":       "notifier",
		"channels-json":        "[]",
		"channel-secrets-json": "{\"tg\":\"bot-token\"}",
		"cooldown":             "15m",
		"event-token-ttl":      "720h0m0s",
	})
	if err := collector.ResolvePlaceholders(&interpolated); err != nil {
		t.Fatalf("ResolvePlaceholders: %v", err)
	}

	return interpolated
}

// scheduleRequestOf digs out the one lambda schedule's request payload.
func scheduleRequestOf(t *testing.T, defaults map[string]any) string {
	t.Helper()
	extras, ok := defaults["cloudExtras"].(map[string]any)
	if !ok {
		t.Fatalf("defaults have no cloudExtras map: %#v", defaults["cloudExtras"])
	}
	schedules, ok := extras["lambdaSchedules"].([]any)
	if !ok || len(schedules) != 1 {
		t.Fatalf("want exactly one lambdaSchedule, got %#v", extras["lambdaSchedules"])
	}
	sched, ok := schedules[0].(map[string]any)
	if !ok {
		t.Fatalf("schedule is not a map: %#v", schedules[0])
	}
	req, ok := sched["request"].(string)
	if !ok {
		t.Fatalf("schedule request is not a string: %#v", sched["request"])
	}

	return req
}

// THE regression test for the sentinel position in a schedule payload.
//
// The delivery drain cannot be a goroutine (Lambda freezes background
// work when the handler returns), so it is an HTTP endpoint driven by
// an EventBridge rule, and that rule's input has to carry a bearer
// token. The obvious way to write it — the `$$sc:` sentinel next to the
// token it guards, `"Bearer $$sc:${resource:${name}.scheduler-token}"`
// — does not substitute: `substituteString` returns the string
// unchanged unless it BEGINS with the sentinel, and says nothing when
// it doesn't.
//
// That shipped to sc-component-observatory on 2026-11-19; the rule
// fired on time and the tick answered 401 twice holding the literal
// placeholder in its input. It was then misread as a hard limit of SC
// ("`${secret:}` resolves in a schedule payload but the tpl-extension
// form does not") and a ~30-line comment saying so stood where
// [schedulerTickRequest] stands now — which is why every operator has
// been pasting this block into server.yaml by hand since.
//
// Invert this test by moving `$$sc:` from the front of the payload to in
// front of the token and it fails holding that literal, which is
// precisely the live 401.
func TestComponentDefaults_SchedulerTokenResolvesInScheduleRequest(t *testing.T) {
	if raw := scheduleRequestOf(t, decodeDefaults(t)); !strings.HasPrefix(raw, pApi.DefaultsSentinel) {
		t.Fatalf("schedule request must START with %q or no token in it ever substitutes; got %q",
			pApi.DefaultsSentinel, raw)
	}

	got := scheduleRequestOf(t, resolveDefaults(t))
	if strings.Contains(got, "${") || strings.Contains(got, pApi.DefaultsSentinel) {
		t.Fatalf("schedule request still holds an unresolved placeholder — this is the live 401: %s", got)
	}

	// Decode it: the rule's input IS the Lambda event, so a payload
	// that resolved but no longer parses is just as dead.
	var event struct {
		Path    string            `json:"path"`
		Headers map[string]string `json:"headers"`
	}
	if err := json.Unmarshal([]byte(got), &event); err != nil {
		t.Fatalf("resolved schedule request is not valid JSON: %v\n%s", err, got)
	}
	if event.Path != "/api/v1/scheduler/delivery/tick" {
		t.Fatalf("schedule path = %q, want /api/v1/scheduler/delivery/tick", event.Path)
	}
	if event.Headers["Authorization"] != "Bearer tok-from-preprovision" {
		t.Fatalf("Authorization = %q, want %q", event.Headers["Authorization"], "Bearer tok-from-preprovision")
	}
}

// The go-embedb bucket must resolve through the SAME pass, and to the
// same bucket STORAGE_BUCKET gets — one bucket, one lifecycle policy,
// one set of grants. An unresolved value here is worse than a missing
// one: the service would take the literal `${resource:…}` string as a
// bucket name and every queue write would fail against a bucket that
// cannot exist.
func TestComponentDefaults_GoEmbedbBucketResolves(t *testing.T) {
	env, ok := resolveDefaults(t)["env"].(map[string]any)
	if !ok {
		t.Fatalf("defaults have no env map")
	}
	if got := env["GOEMBEDB_S3_BUCKET"]; got != "notifier-data--staging" {
		t.Fatalf("GOEMBEDB_S3_BUCKET = %#v, want the operator's effective bucket", got)
	}
	if got := env["STORAGE_BUCKET"]; got != env["GOEMBEDB_S3_BUCKET"] {
		t.Fatalf("STORAGE_BUCKET %#v and GOEMBEDB_S3_BUCKET %#v must name the SAME bucket",
			env["STORAGE_BUCKET"], env["GOEMBEDB_S3_BUCKET"])
	}
	if got := env["USE_GOEMBEDB"]; got != "1" {
		t.Fatalf("USE_GOEMBEDB = %#v, want \"1\" — the colocated store it replaced refuses RMW upserts from every warm execution environment but the lease owner, which in a queue means dropped notifications", got)
	}
}

// The image default is what makes the plugin/image lockstep structural
// instead of a convention two pins have to honour. Both halves matter:
// a stamped build must name its own tag, and an unstamped one must name
// nothing at all (`:dev` was never pushed, and SC's own "image
// required" is a far better error than a pull failure).
func TestDefaultImage_TracksTheStampedVersion(t *testing.T) {
	for _, tc := range []struct {
		version, want string
	}{
		{"v2026.11.25-6bc751f", imageRepo + ":v2026.11.25-6bc751f"},
		{"dev", ""},
		{"", ""},
	} {
		t.Run(tc.version, func(t *testing.T) {
			orig := version
			version = tc.version
			defer func() { version = orig }()

			if got := defaultImage(); got != tc.want {
				t.Fatalf("defaultImage() with version %q = %q, want %q", tc.version, got, tc.want)
			}
		})
	}
}

// A schedule `name` over 14 characters is rejected at APPLY, after
// preview has passed — the worst place to learn it. Assert it here
// instead, where a one-character rename is free.
//
// The interval is asserted too: the delivery queue's retry backoff is
// written against a one-minute tick, so a slower schedule stretches
// every backoff step with it.
func TestComponentDefaults_ScheduleShape(t *testing.T) {
	extras := decodeDefaults(t)["cloudExtras"].(map[string]any)
	for _, s := range extras["lambdaSchedules"].([]any) {
		sched, _ := s.(map[string]any)
		name, _ := sched["name"].(string)
		if name == "" {
			t.Fatalf("schedule has no name: %#v", s)
		}
		if len(name) > 14 {
			t.Fatalf("schedule name %q is %d chars; >14 is rejected at apply, after preview passes", name, len(name))
		}
		if got := sched["expression"]; got != "rate(1 minute)" {
			t.Fatalf("schedule expression = %#v, want rate(1 minute) — the queue's retry backoff assumes it", got)
		}
	}
}

// The cloudrun block must resolve through the same pipeline: a literal
// placeholder in GOEMBEDB_GCS_BUCKET, a bucket grant or the tick's app
// token would deploy cleanly and fail at runtime.
func TestComponentDefaults_CloudRunBlockResolves(t *testing.T) {
	resolved := resolveDefaults(t)
	cr, ok := resolved["cloudrun"].(map[string]any)
	if !ok {
		t.Fatalf("defaults have no cloudrun block")
	}
	blob, _ := json.Marshal(cr)
	if strings.Contains(string(blob), "${") || strings.Contains(string(blob), pApi.DefaultsSentinel) {
		t.Fatalf("cloudrun block holds an unresolved placeholder: %s", blob)
	}

	env := cr["env"].(map[string]any)
	if env["GOEMBEDB_GCS_BUCKET"] != "notifier-data--staging" || env["GOEMBEDB_S3_BUCKET"] != "" {
		t.Fatalf("cloudrun env = %v", env)
	}
	if cr["maxInstances"] != float64(1) {
		t.Fatalf("maxInstances = %v, want 1", cr["maxInstances"])
	}
	roles := cr["bucketRoles"].([]any)
	if r := roles[0].(map[string]any); r["bucket"] != "notifier-data--staging" || r["role"] != "roles/storage.objectAdmin" {
		t.Fatalf("bucketRoles = %v", roles)
	}

	scheds := cr["schedules"].([]any)
	if len(scheds) != 1 {
		t.Fatalf("schedules = %v", scheds)
	}
	s := scheds[0].(map[string]any)
	lambdaPath := "/api/v1/scheduler/delivery/tick"
	if s["path"] != lambdaPath || s["cron"] != "* * * * *" || s["appToken"] != "tok-from-preprovision" {
		t.Fatalf("schedule = %v", s)
	}
	if strings.HasPrefix(s["appToken"].(string), "Bearer") {
		t.Fatal("appToken must be the bare JWT; the template adds Bearer")
	}
}

func TestComponentDefaults_ChannelSecretsAreSecretEnv(t *testing.T) {
	resolved := resolveDefaults(t)
	secrets, ok := resolved["secrets"].(map[string]any)
	if !ok || secrets["NOTIFIER_CHANNEL_SECRETS"] != `{"tg":"bot-token"}` {
		t.Fatalf("secrets = %#v", resolved["secrets"])
	}
	if env := resolved["env"].(map[string]any); env["NOTIFIER_CHANNEL_SECRETS"] != nil {
		t.Fatal("channel secrets must not be plain env")
	}
}
