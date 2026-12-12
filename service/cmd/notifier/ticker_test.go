package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestTickInterval(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{"", 0, false}, {"0", 0, false}, {"30s", 30 * time.Second, false},
		{"abc", 0, true}, {"10ms", 0, true},
	} {
		t.Setenv("NOTIFIER_TICK_INTERVAL", tc.in)
		got, err := tickInterval()
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("%q: got %v, %v", tc.in, got, err)
		}
	}
}

func TestRunDeliveryTickerStopsOnCancel(t *testing.T) {
	var n atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		runDeliveryTicker(ctx, 10*time.Millisecond, func(context.Context) error { n.Add(1); return nil })
		close(done)
	}()
	time.Sleep(60 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("ticker did not stop")
	}
	if n.Load() == 0 {
		t.Fatal("ticker never fired")
	}
}
