package nodeplane

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// A BOUND DESTROY IS NOT QUEUED BEHIND A LAUNCH OF ITS REQUEST FOR ANOTHER LEASE, which it would end. That
// lease's own launch is no obstacle.
func TestABoundDestroyIsRefusedBehindAnotherLeasesLaunch(t *testing.T) {
	t.Parallel()

	for _, taken := range []bool{false, true} {
		p := testPlane(t, WithClock(newTestClock().now), WithCommandTimeout(time.Hour))
		p.SetPollWindowForTest(50 * time.Millisecond)
		registerIncarnation(t, p, "holder", "holder-1")

		mine := testLease()
		first := make(chan error, 1)
		go func() { first <- p.NewRunner().Launch(t.Context(), mine, dispatch.Job{RequestID: 7}) }()
		waitForQueued(t, p, "holder")
		if err := p.Result("holder", "holder-1", nodeapi.CommandResult{ID: pollOne(t, p).ID, OK: true}); err != nil {
			t.Fatalf("report: %v", err)
		}
		if err := <-first; err != nil {
			t.Fatalf("launch: %v", err)
		}

		theirs := testLease()
		theirs.ID = "another"
		second := make(chan error, 1)
		go func() { second <- p.NewRunner().Launch(t.Context(), theirs, dispatch.Job{RequestID: 7}) }()
		waitForQueued(t, p, "holder")
		var launch nodeapi.Command
		if taken {
			launch = pollOne(t, p)
		}

		// BOUNDED, so one queued where it must be refused fails here and does not wait for a node's answer.
		destroy := func() error {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			return p.NewRunner().DestroyCompletedBound(ctx, 7, "Succeeded", mine.ID, "holder",
				mine.Epoch, alloc.PhaseDone, dispatch.CacheAuthority{})
		}
		if err := destroy(); !errors.Is(err, dispatch.ErrHolderUnavailable) {
			t.Fatalf("with the other lease's launch taken %t, the destroy answered %v", taken, err)
		}
		want := 1
		if taken {
			want = 0
		}
		if got := p.QueuedForTest("holder"); got != want {
			t.Fatalf("%d commands are queued, want %d: the destroy is not", got, want)
		}

		if !taken {
			launch = pollOne(t, p)
		}
		if err := p.Result("holder", "holder-1", nodeapi.CommandResult{ID: launch.ID, OK: true}); err != nil {
			t.Fatalf("report: %v", err)
		}
		if err := <-second; err != nil {
			t.Fatalf("the other lease's launch: %v", err)
		}

		// ANOTHER REQUEST'S LAUNCH IS NO OBSTACLE, still out as the destroy is queued.
		third := make(chan error, 1)
		go func() { third <- p.NewRunner().Launch(t.Context(), theirs, dispatch.Job{RequestID: 8}) }()
		waitForQueued(t, p, "holder")
		launch = pollOne(t, p)

		ended := make(chan error, 1)
		go func() { ended <- destroy() }()
		waitForQueued(t, p, "holder")
		if err := p.Result("holder", "holder-1", nodeapi.CommandResult{ID: pollOne(t, p).ID, OK: true}); err != nil {
			t.Fatalf("report: %v", err)
		}
		if err := <-ended; err != nil {
			t.Fatalf("with no launch of its request, the destroy answered %v", err)
		}
		if err := p.Result("holder", "holder-1", nodeapi.CommandResult{ID: launch.ID, OK: true}); err != nil {
			t.Fatalf("report: %v", err)
		}
		if err := <-third; err != nil {
			t.Fatalf("the other request's launch: %v", err)
		}
	}
}
