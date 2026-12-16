package server

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
)

// A CONTROL PLANE THAT RUNS NO JOB RUNS WHAT ANY PLANE MUST, AND WAITS FOR ITS STOP (#1031, #2198): no
// listener, but its reaper fires, as its rollouts and retention run beside it, and a stop is no
// fault; any other with no tier still refuses, as one with nothing to listen for.
func TestAPlaneWithoutJobsRunsWhatAnyPlaneMustUntilItsStop(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, alloc.Limits{MaxVCPU: 8, MaxMemory: 64 * config.GiB}, nil)

	var reaps atomic.Int32

	observeReaps := ControlPlaneOption(func(s *Server) { s.onReap = func(int) { reaps.Add(1) } })

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() {
		done <- New(a, nil, nil, "test", slog.New(slog.DiscardHandler), WithoutJobs(),
			WithReapInterval(20*time.Millisecond), observeReaps).Run(ctx)
	}()

	deadline := time.Now().Add(30 * time.Second)

	for reaps.Load() < 2 {
		select {
		case err := <-done:
			t.Fatalf("a plane without jobs returned %v before its stop", err)
		case <-time.After(20 * time.Millisecond):
		}

		if time.Now().After(deadline) {
			t.Fatal("a plane without jobs never reaped")
		}
	}

	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("a plane without jobs stopped with %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a plane without jobs did not stop with its context")
	}

	err := New(nil, nil, nil, "test", slog.New(slog.DiscardHandler)).Run(t.Context())
	if err == nil || errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "no tiers configured") {
		t.Errorf("a plane with no tier and jobs to run answered %v, want refused", err)
	}
}
