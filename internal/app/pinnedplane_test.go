package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/releasesource"
	"github.com/billet-dev/billet/internal/rollout"
	"github.com/billet-dev/billet/internal/server"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// countingTransport answers every request 404 without a socket, and counts them.
type countingTransport struct{ requests atomic.Int32 }

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.requests.Add(1)

	return &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found",
		Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
}

// A PINNED PLANE THAT RUNS NO JOB NEVER UPGRADES ITSELF (#2201): a deployment whose
// billet.yaml pins its release with `automatic: false`, as the browser-deployment module
// renders it, runs a control plane whose starter asks no release source anything and
// starts no rollout, however long it runs; the same plane with automatic left on asks on
// every tick, so the plane is driving its starter and the pin is what holds it.
func TestAPinnedPlaneWithoutJobsStartsNoRolloutOfItsOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		off, jobs := false, false

		pinned := &config.Config{
			Server:  &config.ServerConfig{Jobs: &jobs},
			Release: &config.ReleaseConfig{Version: "v0.79.0", Automatic: &off},
		}

		if errs := config.ValidateRelease(pinned.Release); len(errs) > 0 {
			t.Fatalf("the module's release block is refused: %v", errs)
		}

		automatic := &config.Config{Server: &config.ServerConfig{Jobs: &jobs},
			Release: &config.ReleaseConfig{Version: "v0.79.0"}}

		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)

		run := func(cfg *config.Config) (*countingTransport, chan error) {
			db, err := state.Open(ctx, ledgertest.Dir(t))
			if err != nil {
				t.Fatalf("open ledger: %v", err)
			}

			t.Cleanup(func() { _ = db.Close() })

			a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, nil)
			if err != nil {
				t.Fatalf("allocator: %v", err)
			}

			counter := &countingTransport{}

			starter, err := newRolloutStarter(cfg, rollout.New(db), LedgerFleet{Alloc: a},
				releasesource.Host("v0.78.0", releasesource.Range{Min: nodeapi.MinVersion, Max: nodeapi.Version},
					state.LatestSchemaVersion(), "test"),
				&releasesource.Client{HTTP: &http.Client{Transport: counter}})
			if err != nil {
				t.Fatalf("starter: %v", err)
			}

			done := make(chan error, 1)

			go func() {
				done <- server.New(a, nil, nil, "test", slog.New(slog.DiscardHandler), server.WithoutJobs(),
					server.WithRolloutStarter(starter, time.Minute)).Run(ctx)
			}()

			return counter, done
		}

		heldCounter, heldDone := run(pinned)
		movingCounter, movingDone := run(automatic)

		time.Sleep(10 * time.Minute)
		synctest.Wait()

		cancel()

		for _, done := range []chan error{heldDone, movingDone} {
			if err := <-done; err != nil {
				t.Errorf("a plane without jobs stopped with %v", err)
			}
		}

		if n := movingCounter.requests.Load(); n < 5 {
			t.Fatalf("the plane with automatic updates asked its release source %d time(s) in ten "+
				"minutes; the plane is not driving its starter, so the pinned one proves nothing", n)
		}

		// A ROLLOUT STARTS ONLY FROM A RESOLVED TARGET, so a starter that asked nothing started nothing.
		if n := heldCounter.requests.Load(); n != 0 {
			t.Errorf("a plane pinned with release.automatic false asked its release source %d time(s)", n)
		}
	})
}
