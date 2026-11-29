// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

// Package main — go-embedb boot helper. Kept in its own file so the
// S3Store path (the default) remains readable without the Mongo /
// ferretdb dependency showing in main.go.
//
// Pattern mirrors sc-component-observatory's bootGoEmbed verbatim: one
// cold-start boot, a package-scoped FerretDB instance plus a connected
// mongo.Client, every subsequent handler call reuses both. The
// Lambda-specific knobs (AckWaitLiveOnly, large HeartbeatTTL, auto
// replicaId from AWS_LAMBDA_LOG_STREAM_NAME) are hard-wired on when
// AWS_LAMBDA_FUNCTION_NAME is set, so an operator who enables
// USE_GOEMBEDB does not have to remember Bug 13.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readpref"

	"github.com/FerretDB/FerretDB/ferretdb"
)

// goEmbed is the booted state. Accessed through bootGoEmbed below;
// guards cold-start re-entry with a sync.Once, same shape smoke-lambda
// uses — a Lambda container may enter the handler many times, and
// re-opening the SQLite listener on each call would turn a sub-ms read
// into an expensive connect.
type goEmbed struct {
	FDB     *ferretdb.FerretDB
	Client  *mongo.Client
	ReplSet string
	// cancel stops the FerretDB.Run goroutine. Only reached from a
	// test / graceful-shutdown path; a Lambda container simply freezes.
	cancel context.CancelFunc
	// runDone is closed when FerretDB.Run returns, so a test can wait
	// for the listener to actually be down before tearing a temp dir.
	runDone chan struct{}
}

var (
	goEmbedOnce sync.Once
	goEmbedVal  *goEmbed
	goEmbedErr  error
)

// bootGoEmbed brings up go-embedb + the Mongo client once per process.
// Re-entry after a successful boot is a no-op; a failed boot is cached
// so every subsequent call fails fast rather than retrying a listener
// on an already-bound socket (which would print a cryptic "address
// already in use" on every request).
func bootGoEmbed(logger *slog.Logger) (*goEmbed, error) {
	goEmbedOnce.Do(func() {
		goEmbedVal, goEmbedErr = bootGoEmbedOnce(logger)
	})
	return goEmbedVal, goEmbedErr
}

func bootGoEmbedOnce(logger *slog.Logger) (*goEmbed, error) {
	dir := envOrDefault("GOEMBEDB_SQLITE_DIR", "/tmp/goembedb")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("goembedb: mkdir sqlite dir %q: %w", dir, err)
	}
	replSet := envOrDefault("GOEMBEDB_REPLSET_NAME", "notifier")

	cfg := &ferretdb.Config{
		Logger:      logger.With("subsystem", "ferretdb"),
		Handler:     "sqlite",
		SQLiteURL:   "file:" + dir + "/",
		Listener:    ferretdb.ListenerConfig{TCP: "127.0.0.1:0"},
		ReplSetName: replSet,
	}

	// Replication is optional on long-lived hosts and required on Lambda
	// and Cloud Run, whose filesystems die with the instance: an ephemeral
	// store silently breaks the single-flight tick lease (double delivery),
	// idempotency keys and cooldowns. See replicationFromEnv.
	rep, err := replicationFromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	if rep != nil {
		cfg.ReplicationStorage = rep
		logger.Info("goembedb replication configured", append(replicationLogAttrs(rep),
			"ackWaitLiveOnly", rep.AckWaitLiveOnly, "heartbeatTTL", rep.HeartbeatTTL)...)
	} else {
		logger.Warn("GOEMBEDB_GCS_BUCKET and GOEMBEDB_S3_BUCKET unset: running single-node, no replication")
	}

	fdb, err := ferretdb.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("goembedb: ferretdb.New: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		if runErr := fdb.Run(ctx); runErr != nil && !errors.Is(runErr, context.Canceled) {
			logger.Error("ferretdb.Run exited", "err", runErr)
		}
	}()

	uri := fdb.MongoDBURI()
	cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer ccancel()
	// SetDirect: the embed advertises a single-host rs which a non-
	// direct mongo-driver waits to elect a primary against; direct
	// connection skips SDAM and pins to the loopback socket.
	client, err := mongo.Connect(cctx, options.Client().ApplyURI(uri).SetDirect(true))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("goembedb: mongo.Connect: %w", err)
	}
	if err := client.Ping(cctx, readpref.Primary()); err != nil {
		cancel()
		return nil, fmt.Errorf("goembedb: mongo ping: %w", err)
	}

	logger.Info("goembedb booted",
		"uri", uri, "replSet", replSet, "sqliteDir", dir,
		"replicationEnabled", cfg.ReplicationStorage != nil)

	return &goEmbed{
		FDB:     fdb,
		Client:  client,
		ReplSet: replSet,
		cancel:  cancel,
		runDone: runDone,
	}, nil
}

const defaultGoEmbedPrefix = "sc-component-notifier/"

// replicationFromEnv maps the GOEMBEDB_* env to go-embedb's replication
// config. GOEMBEDB_GCS_BUCKET wins over GOEMBEDB_S3_BUCKET. On Lambda and
// Cloud Run, where the filesystem is per-instance and CPU is frozen or
// throttled between requests (renewal happens in nt-tick, every minute),
// a bucket is mandatory and the TTL / ack-wait defaults follow the tick.
func replicationFromEnv(getenv func(string) string) (*ferretdb.ReplicationStorageConfig, error) {
	or := func(name, def string) string {
		if v := getenv(name); v != "" {
			return v
		}
		return def
	}
	lambda := getenv("AWS_LAMBDA_FUNCTION_NAME") != ""
	cloudRun := getenv("K_SERVICE") != ""

	var rep *ferretdb.ReplicationStorageConfig
	switch {
	case getenv("GOEMBEDB_GCS_BUCKET") != "":
		rep = &ferretdb.ReplicationStorageConfig{
			Backend:   "gcs",
			GCSBucket: getenv("GOEMBEDB_GCS_BUCKET"),
			GCSPrefix: or("GOEMBEDB_GCS_PREFIX", defaultGoEmbedPrefix),
		}
	case getenv("GOEMBEDB_S3_BUCKET") != "":
		rep = &ferretdb.ReplicationStorageConfig{
			Backend:  "s3",
			S3Bucket: getenv("GOEMBEDB_S3_BUCKET"),
			S3Prefix: or("GOEMBEDB_S3_PREFIX", defaultGoEmbedPrefix),
			S3Region: or("GOEMBEDB_S3_REGION", getenv("AWS_REGION")),
		}
	case lambda:
		return nil, fmt.Errorf("goembedb: GOEMBEDB_S3_BUCKET is required on Lambda: /tmp is per-container and ephemeral, which defeats the single-flight tick lease and idempotency expiry. Set GOEMBEDB_S3_BUCKET or leave USE_GOEMBEDB=0")
	case cloudRun:
		return nil, fmt.Errorf("goembedb: GOEMBEDB_GCS_BUCKET is required on Cloud Run (K_SERVICE=%q): the instance filesystem is in memory and is wiped on every scale-to-zero, which defeats the single-flight tick lease and idempotency expiry", getenv("K_SERVICE"))
	default:
		return nil, nil
	}

	if n, err := strconv.Atoi(getenv("GOEMBEDB_MAX_REPLICAS")); err == nil && n > 0 {
		rep.MaxReplicas = n
	}
	if d, err := time.ParseDuration(getenv("GOEMBEDB_HEARTBEAT_TTL")); err == nil && d > 0 {
		rep.HeartbeatTTL = d
	}
	if lambda || cloudRun {
		// Must stay >= 3x the nt-tick cadence (1 minute). Cloud Scheduler
		// delivered 1-minute ticks up to 95s apart live, which 3m does not cover.
		if rep.HeartbeatTTL == 0 {
			rep.HeartbeatTTL = 3 * time.Minute
			if cloudRun {
				rep.HeartbeatTTL = 5 * time.Minute
			}
		}
		if lambda && rep.MaxReplicas == 0 {
			rep.MaxReplicas = 10
		}
		rep.AckWaitLiveOnly = true
	}
	switch getenv("GOEMBEDB_ACK_WAIT_LIVE_ONLY") {
	case "1", "true", "TRUE", "yes", "on":
		rep.AckWaitLiveOnly = true
	}
	return rep, nil
}

func envOrDefault(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// replicationLogAttrs names the bucket, prefix and (S3 only) region of
// the backend actually in use.
func replicationLogAttrs(rep *ferretdb.ReplicationStorageConfig) []any {
	if rep.Backend == "gcs" {
		return []any{"backend", rep.Backend, "bucket", rep.GCSBucket, "prefix", rep.GCSPrefix}
	}
	return []any{"backend", rep.Backend, "bucket", rep.S3Bucket, "prefix", rep.S3Prefix, "region", rep.S3Region}
}
