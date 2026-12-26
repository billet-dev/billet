package nodeplane

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// A DESTROY NAMING ITS HOST ASKS NO OTHER (#2624): the plane knows no owner, as after a
// restart or a launch that failed cleanly, and a second host never answers.
func TestADestroyNamingItsHostWaitsForNoOther(t *testing.T) {
	t.Parallel()

	// LONGER THAN THE TEST, so an answer waited for from the silent host never comes.
	p := testPlane(t, WithCommandTimeout(time.Hour))
	register(t, p, "n1", config.ProviderDocker)
	register(t, p, "silent", config.ProviderDocker)
	answerOneCommand(t, p, "")

	done := make(chan error, 1)

	go func() { done <- p.NewRunner().DestroyOn(t.Context(), 7, "n1") }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the host that holds it confirmed the destroy, and it answered %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the destroy waited for a host its lease was never on")
	}

	if n := p.QueuedForTest("silent"); n != 0 {
		t.Errorf("%d commands were queued for a host the lease was never on", n)
	}
}

// AND A HOST THAT IS NOT REGISTERED IS COULD-NOT-TELL, whatever the others would say: a
// host that never held the compute truthfully has nothing to remove.
func TestADestroyNamingAHostThatIsGoneProvesNothing(t *testing.T) {
	t.Parallel()

	p := testPlane(t, WithCommandTimeout(time.Hour))
	register(t, p, "n1", config.ProviderDocker)
	answerOneCommand(t, p, "")

	if err := p.NewRunner().DestroyOn(t.Context(), 7, "gone"); !errors.Is(err, dispatch.ErrCustody) {
		t.Errorf("a destroy on a host that is not registered answered %v, want ErrCustody", err)
	}

	if n := p.QueuedForTest("n1"); n != 0 {
		t.Errorf("%d commands were queued for another host", n)
	}
}

// NOR IS ANOTHER HOST'S WORD TAKEN FOR ONE THAT DOES NOT ANSWER: the destroy fails, and a
// host that would confirm it is never asked.
func TestADestroyNamingAFrozenHostFails(t *testing.T) {
	t.Parallel()

	p := testPlane(t, WithCommandTimeout(100*time.Millisecond))
	register(t, p, "frozen", config.ProviderDocker)
	register(t, p, "n1", config.ProviderDocker)
	taken := answerEveryCommand(t, p, "n1")

	if err := p.NewRunner().DestroyOn(t.Context(), 7, "frozen"); err == nil {
		t.Error("a destroy its host never answered reported success")
	}

	// TAKEN OR STILL QUEUED: a healthy host empties its queue, so the queue alone hides one.
	if n := int(taken.Load()) + p.QueuedForTest("n1"); n != 0 {
		t.Errorf("%d commands were sent to another host", n)
	}
}

// answerEveryCommand has host confirm whatever it is sent, and counts it.
func answerEveryCommand(t *testing.T, p *Plane, host string) *atomic.Int64 {
	t.Helper()

	var taken atomic.Int64

	go func() {
		for t.Context().Err() == nil {
			got, took, err := p.Poll(t.Context(), host, "")
			if err != nil || !took {
				continue
			}
			taken.Add(1)

			//nolint:errcheck // the result's fate is not what this counts
			_ = p.Result(host, "", nodeapi.CommandResult{ID: got.ID, OK: true})
		}
	}()

	return &taken
}
