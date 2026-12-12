package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"
)

// tickInterval reads NOTIFIER_TICK_INTERVAL, the period of the in-process
// delivery ticker. Unset, empty or "0" means off — the default, because on
// Lambda the runtime freezes background goroutines between invocations and the
// drain must be driven by POST /api/v1/scheduler/delivery/tick instead.
func tickInterval() (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv("NOTIFIER_TICK_INTERVAL"))
	if raw == "" || raw == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%q is not a Go duration (e.g. \"30s\", \"1m\"): %w", raw, err)
	}
	if d < time.Second {
		return 0, fmt.Errorf("%q is below the 1s minimum", raw)
	}
	return d, nil
}

// runDeliveryTicker does what the scheduler tick endpoint does — one
// replication tick, then one drain — every interval until ctx ends. The drain
// holds the single-flight tick lease, so it is safe beside an external caller
// of the endpoint and across replicas.
func runDeliveryTicker(ctx context.Context, every time.Duration, drain func(context.Context) error) {
	slog.Info("delivery ticker started", "interval", every.String())
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			tctx, cancel := context.WithTimeout(ctx, 2*every)
			if err := drain(tctx); err != nil {
				slog.Warn("delivery ticker: tick failed", "err", err)
			}
			cancel()
		}
	}
}
