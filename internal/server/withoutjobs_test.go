package server

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// A CONTROL PLANE THAT RUNS NO JOB WAITS FOR ITS STOP (#1031), and a stop is no fault; any other
// with no tier still refuses, as one with nothing to listen for.
func TestAPlaneWithoutJobsWaitsForItsStop(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- New(nil, nil, nil, "test", slog.New(slog.DiscardHandler), WithoutJobs()).Run(ctx) }()

	select {
	case err := <-done:
		t.Fatalf("a plane without jobs returned %v before its stop", err)
	case <-time.After(200 * time.Millisecond):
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
