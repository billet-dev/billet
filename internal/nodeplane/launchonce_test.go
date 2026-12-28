package nodeplane

import (
	"errors"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// A LAUNCH IS HANDED OUT ONCE, whatever became of its answer (#2691). Two backends can start
// a second machine for a lease asked for twice: EC2's token names the instance type too, and
// CodeBuild's is good for five minutes. So a launch a node took is never given again, neither
// to that process polling without having answered it nor to the one that replaces it.
func TestALaunchANodeTookIsNeverHandedOutAgain(t *testing.T) {
	t.Parallel()

	p := testPlane(t, WithClock(newTestClock().now), WithCommandTimeout(time.Hour))
	p.SetPollWindowForTest(50 * time.Millisecond)
	registerIncarnation(t, p, "n1", "first")

	launched := make(chan error, 1)
	go func() { launched <- p.NewRunner().Launch(t.Context(), testLease(), dispatch.Job{RequestID: 7}) }()

	waitForQueued(t, p, "n1")

	taken, ok, err := p.Poll(t.Context(), "n1", "first")
	if err != nil || !ok || taken.Kind != nodeapi.CommandLaunch {
		t.Fatalf("the first poll took %+v (ok %v, err %v), want the launch", taken, ok, err)
	}

	again := func(incarnation, when string) {
		t.Helper()

		if cmd, ok, err := p.Poll(t.Context(), "n1", incarnation); err != nil || ok {
			t.Fatalf("%s a poll was given %+v (ok %v, err %v), want nothing", when, cmd, ok, err)
		}
	}

	again("first", "with the launch unanswered")

	registerIncarnation(t, p, "n1", "second")
	again("second", "after the node's process was replaced")

	// CUSTODY, which is what keeps the caller from asking for the lease again.
	select {
	case err := <-launched:
		if !errors.Is(err, dispatch.ErrCustody) {
			t.Fatalf("the launch ended with %v, want custody", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the launch's caller is still waiting")
	}

	again("second", "after its caller was told")
}
