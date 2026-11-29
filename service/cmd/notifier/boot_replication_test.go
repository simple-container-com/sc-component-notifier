// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"strings"
	"testing"
	"time"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestReplicationFromEnv(t *testing.T) {
	t.Run("gcs on cloud run", func(t *testing.T) {
		rep, err := replicationFromEnv(envMap(map[string]string{"K_SERVICE": "s-notifier", "GOEMBEDB_GCS_BUCKET": "state"}))
		if err != nil {
			t.Fatal(err)
		}
		if rep.Backend != "gcs" || rep.GCSBucket != "state" || rep.GCSPrefix != defaultGoEmbedPrefix {
			t.Fatalf("got %+v", rep)
		}
		if rep.HeartbeatTTL != 5*time.Minute || !rep.AckWaitLiveOnly {
			t.Fatalf("cloud run must get tick-driven tuning with room for Scheduler jitter, got ttl=%v liveOnly=%v", rep.HeartbeatTTL, rep.AckWaitLiveOnly)
		}
	})

	t.Run("gcs wins over s3", func(t *testing.T) {
		rep, err := replicationFromEnv(envMap(map[string]string{
			"GOEMBEDB_GCS_BUCKET": "g", "GOEMBEDB_GCS_PREFIX": "p/", "GOEMBEDB_S3_BUCKET": "s",
		}))
		if err != nil {
			t.Fatal(err)
		}
		if rep.Backend != "gcs" || rep.GCSPrefix != "p/" || rep.S3Bucket != "" {
			t.Fatalf("got %+v", rep)
		}
	})

	t.Run("s3 on lambda unchanged", func(t *testing.T) {
		rep, err := replicationFromEnv(envMap(map[string]string{
			"AWS_LAMBDA_FUNCTION_NAME": "fn", "GOEMBEDB_S3_BUCKET": "s", "AWS_REGION": "eu-west-1",
		}))
		if err != nil {
			t.Fatal(err)
		}
		if rep.Backend != "s3" || rep.S3Region != "eu-west-1" || rep.MaxReplicas != 10 ||
			rep.HeartbeatTTL != 3*time.Minute || !rep.AckWaitLiveOnly {
			t.Fatalf("got %+v", rep)
		}
	})

	t.Run("long-lived host keeps engine defaults", func(t *testing.T) {
		rep, err := replicationFromEnv(envMap(map[string]string{"GOEMBEDB_S3_BUCKET": "s"}))
		if err != nil {
			t.Fatal(err)
		}
		if rep.HeartbeatTTL != 0 || rep.AckWaitLiveOnly || rep.MaxReplicas != 0 {
			t.Fatalf("got %+v", rep)
		}
	})

	t.Run("cloud run without bucket refuses", func(t *testing.T) {
		rep, err := replicationFromEnv(envMap(map[string]string{"K_SERVICE": "s-notifier", "GOEMBEDB_S3_BUCKET": ""}))
		if err == nil || rep != nil || !strings.Contains(err.Error(), "GOEMBEDB_GCS_BUCKET is required on Cloud Run") {
			t.Fatalf("got %+v, %v", rep, err)
		}
	})

	t.Run("lambda without bucket refuses", func(t *testing.T) {
		if _, err := replicationFromEnv(envMap(map[string]string{"AWS_LAMBDA_FUNCTION_NAME": "fn"})); err == nil {
			t.Fatal("want error")
		}
	})

	t.Run("local single node allowed", func(t *testing.T) {
		rep, err := replicationFromEnv(envMap(nil))
		if err != nil || rep != nil {
			t.Fatalf("got %+v, %v", rep, err)
		}
	})
}
