package workspacectl

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/workspace"
)

// A KICK IS A PASS NOW (#2279): the controller's loop passes at once, then at a kick without its
// clock moving, at most once more for kicks that came during a pass, and at its ticks still; a nil
// Kick wakes nothing and never fires.
func TestAKickIsAPassNow(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		kick := NewKick()
		hold := make(chan struct{})

		var count atomic.Int32

		done := make(chan struct{})

		go func() {
			defer close(done)

			passes(ctx, 5*time.Second, kick.woken(), func() {
				if count.Add(1) == 2 {
					<-hold
				}
			})
		}()

		synctest.Wait()

		if n := count.Load(); n != 1 {
			t.Fatalf("%d passes at the start, want 1", n)
		}

		began := time.Now()

		// A KICK: a pass now, the clock not moved.
		kick.Wake()
		synctest.Wait()

		if n := count.Load(); n != 2 || time.Since(began) != 0 {
			t.Fatalf("%d passes %v after a kick, want 2 at once", count.Load(), time.Since(began))
		}

		// KICKS DURING A PASS are one pass after it.
		kick.Wake()
		kick.Wake()
		kick.Wake()
		close(hold)
		synctest.Wait()

		if n := count.Load(); n != 3 || time.Since(began) != 0 {
			t.Fatalf("%d passes after three kicks during one, want 3 at once", n)
		}

		// AND ITS TICKS STILL.
		time.Sleep(5 * time.Second)
		synctest.Wait()

		if n := count.Load(); n != 4 {
			t.Fatalf("%d passes after a tick, want 4", n)
		}

		cancel()
		<-done
	})

	var none *Kick
	none.Wake()

	if none.woken() != nil {
		t.Error("a nil Kick has a channel a pass would wait on")
	}
}

// lookingWire is a fingerprintWire that counts each target it is asked for, which is how a pass is
// seen to have reached a host.
type lookingWire struct {
	*fingerprintWire
	looked atomic.Int32
}

func (w *lookingWire) WorkspaceTargetOf(name string) (nodeplane.WorkspaceTarget, bool) {
	w.looked.Add(1)

	return w.fingerprintWire.WorkspaceTargetOf(name)
}

// THE CONTROLLER'S RUN TAKES ITS KICK (#2279): with its interval an hour, a host whose registration
// settled after the first pass found no target for it is asked its fingerprint at a kick, which
// only the kick can bring.
func TestTheControllersRunTakesItsKick(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, workspace.Network{})
	h.image, h.unasked = netAlias, true
	h.publish(t, nil)

	wire := &lookingWire{fingerprintWire: &fingerprintWire{targets: map[string]nodeplane.WorkspaceTarget{}}}
	kick := NewKick()

	c, err := New(h.a, wire, h.cfg, netDeployment, slog.New(slog.DiscardHandler), WithKick(kick),
		WithInterval(time.Hour, time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	ran := make(chan struct{})

	go func() {
		defer close(ran)
		c.Run(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		<-ran
	})

	// THE FIRST PASS reached the host, which had no target.
	waitUntil(t, "the first pass to reach the host", func() bool { return wire.looked.Load() > 0 })

	wire.mu.Lock()
	wire.targets[netHost] = nodeplane.WorkspaceTarget{Node: netHost, Incarnation: "one", LedgerEpoch: h.epoch,
		Wire: nodeapi.Version}
	wire.mu.Unlock()

	kick.Wake()

	waitUntil(t, "the host to be asked its fingerprint at the kick", func() bool {
		for _, a := range wire.fingerprintsAsked() {
			if a.node == netHost {
				return true
			}
		}

		return false
	})
}

// waitUntil waits for cond within ten seconds, failing with what.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()

	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within 10 s", what)
		}
	}
}
