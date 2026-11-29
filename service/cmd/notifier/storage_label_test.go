// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"slices"
	"testing"
)

func TestBackendLabel_NamesTheRealStorage(t *testing.T) {
	for _, c := range []struct {
		embed bool
		st    string
		want  string
	}{{true, "gcs", "goembedb"}, {false, "gcs", "gcs"}, {false, "filesystem", "filesystem"}, {false, "s3", "s3"}} {
		if got := backendLabel(c.embed, c.st); got != c.want {
			t.Errorf("backendLabel(%v, %q) = %q, want %q", c.embed, c.st, got, c.want)
		}
	}
}

func TestReplicationLogAttrs_NamesOnlyTheActiveBackend(t *testing.T) {
	rep, err := replicationFromEnv(envMap(map[string]string{"GOEMBEDB_GCS_BUCKET": "gb", "AWS_REGION": "eu-central-1"}))
	if err != nil {
		t.Fatal(err)
	}
	attrs := replicationLogAttrs(rep)
	if slices.Contains(attrs, any("region")) || !slices.Contains(attrs, any("gb")) {
		t.Fatalf("GCS attrs = %v", attrs)
	}
}
