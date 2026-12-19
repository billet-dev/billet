package nodeclient_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeclient"
)

const (
	registerRoute = "/v1/register"
	launchedRoute = "/v1/nodes/n1/launched"
	withdrawRoute = "/v1/nodes/n1/withdraw"
)

// refusing is a controller whose registrations are refused for good once armed, whose
// custody claims are answered and kept, and which counts the polls it is sent once it began
// to answer a withdrawal.
type refusing struct {
	*controller

	armed      atomic.Bool
	heard      *claimsHeard
	withdrawal atomic.Bool
	pollsAfter atomic.Int64
}

func refusingController(t *testing.T) *refusing {
	t.Helper()

	r := &refusing{controller: newController(t), heard: &claimsHeard{}}

	r.mu.Lock()
	r.respond = func(w http.ResponseWriter, req *http.Request) bool {
		switch {
		case req.URL.Path == registerRoute && r.armed.Load():
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)

			if err := json.NewEncoder(w).Encode(nodeapi.ErrorResponse{
				Code: nodeapi.CodeRefused, Message: "this node's list names another node's instance",
			}); err != nil {
				t.Errorf("answer the refusal: %v", err)
			}

			return true
		case req.URL.Path == pollRoute && r.withdrawal.Load():
			r.pollsAfter.Add(1)
		case req.URL.Path == withdrawRoute:
			// HELD over several poll windows, so a poll sent once the withdrawal began
			// arrives while it is held.
			r.withdrawal.Store(true)
			time.Sleep(200 * time.Millisecond)
		}

		return r.heard.respond(w, req)
	}
	r.mu.Unlock()

	return r
}

// refusedRun is the node loop on a client and its compute.
type refusedRun struct {
	compute *followingCompute
	stop    context.CancelFunc
	hurry   func()
	done    <-chan error
	ready   func() bool
}

// startRefused runs the loop against a and then the targets after it, and returns once a,
// having accepted its first registration and failed its recovery, has refused it and it has
// polled a since.
func startRefused(t *testing.T, a *refusing, targets ...string) (*nodeclient.Client, *refusedRun) {
	t.Helper()

	a.mu.Lock()
	a.unavailable = func(path string, _ int) bool { return path == launchedRoute }
	a.mu.Unlock()

	opts := nodeclient.Options{Node: "n1", Base: a.srv.URL}
	if len(targets) > 0 {
		opts = nodeclient.Options{Node: "n1"}
		for _, base := range append([]string{a.srv.URL}, targets...) {
			opts.Targets = append(opts.Targets, nodeclient.Target{Base: base})
		}
	}

	c, err := nodeclient.New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	run := runRefusable(t, c, newFollowingCompute(c))

	waitFor(t, func() bool { return a.sent(launchedRoute) >= 1 })

	if run.ready() {
		t.Fatal("a process whose recovery failed opened its caches, so the drain's opening cannot be seen")
	}

	registered := a.sent(registerRoute)
	a.armed.Store(true)

	waitFor(t, func() bool { return a.sent(registerRoute) > registered })
	polled := a.sent(pollRoute)
	waitFor(t, func() bool { return a.sent(pollRoute) > polled+2 })

	return c, run
}

// A PROCESS REFUSED WHILE THE PLANE STILL HOLDS IT KEEPS ANSWERING IT (#1168).
//
// Its recovery failed, so it registers again, and that registration is refused for good; the plane
// still holds this process, so everything addressed to its node reaches it. It keeps polling in
// draining mode: the plane's broadcast is answered, a launch is refused as draining and a destroy
// reaches its compute; nothing goes to custody; it never registers again; its janitor runs on; its
// caches are opened. A stop does not end the wait, a second signal does, without a withdrawal;
// otherwise it withdraws once it holds nothing, and polls no more once it began to.
func TestARefusedProcessThePlaneStillHoldsKeepsAnsweringIt(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		a := refusingController(t)
		_, run := startRefused(t, a)
		compute := run.compute

		registered := a.sent(registerRoute)

		if !run.ready() {
			t.Fatalf("stopped %v: the drain did not open the caches its guests reach", stopped)
		}

		if compute.aliveCount() < 1 || compute.aliveReturnedCount() != 0 {
			t.Fatalf("stopped %v: the janitor started %d times and ended %d, want running", stopped,
				compute.aliveCount(), compute.aliveReturnedCount())
		}

		// THE PLANE'S BROADCAST IS ANSWERED by a node it still lists.
		if nodes := a.plane.Nodes(); !slices.Equal(nodes, []string{"n1"}) {
			t.Fatalf("stopped %v: the plane lists %v, want the refused process's node", stopped, nodes)
		}

		sweepCtx, cancelSweep := context.WithTimeout(t.Context(), 15*time.Second)
		err := a.plane.NewRunner().Sweep(sweepCtx)

		cancelSweep()

		if err != nil {
			t.Fatalf("stopped %v: the plane's sweep of a refused process it still holds: %v", stopped, err)
		}

		// A LAUNCH IS REFUSED AS DRAINING, and a destroy reaches the compute.
		runner := a.plane.NewRunner()

		err = runner.Launch(t.Context(), testLease(9), dispatch.Job{RequestID: 901})
		if err == nil || !strings.Contains(err.Error(), "draining") {
			t.Fatalf("stopped %v: a launch on a refused process answered %v, want its draining refusal", stopped, err)
		}

		if err := runner.Destroy(t.Context(), 902); err != nil {
			t.Fatalf("stopped %v: a destroy of a refused process the plane still holds: %v", stopped, err)
		}

		if _, launched, destroyed := compute.snapshot(); slices.Contains(launched, 901) || !slices.Contains(destroyed, 902) {
			t.Fatalf("stopped %v: the compute launched %v and destroyed %v, want no 901 and 902 destroyed",
				stopped, launched, destroyed)
		}

		if stopped {
			// A STOP DOES NOT END THE WAIT: it goes on polling.
			run.stop()

			polled := a.sent(pollRoute)
			waitFor(t, func() bool { return a.sent(pollRoute) > polled+2 })

			select {
			case err := <-run.done:
				t.Fatalf("stopped: the process ended with %v on the first signal, while compute ran here", err)
			default:
			}

			run.hurry()
		} else {
			compute.setHolding(false)
		}

		select {
		case err := <-run.done:
			if !errors.Is(err, nodeclient.ErrRefused) {
				t.Fatalf("stopped %v: the process ended with %v, want its refusal", stopped, err)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("stopped %v: the process did not stop", stopped)
		}

		if n := compute.supersededCount(); n != 0 || a.heard.first() != nil {
			t.Fatalf("stopped %v: a process the plane still holds handed its work to custody %d times and "+
				"claimed %v", stopped, n, a.heard.first())
		}

		if n := a.sent(registerRoute); n != registered {
			t.Errorf("stopped %v: the refused process registered %d more times", stopped, n-registered)
		}

		if withdrew := a.sent(withdrawRoute) > 0; withdrew != !stopped {
			t.Errorf("stopped %v: the process withdrew %v, want %v", stopped, withdrew, !stopped)
		}

		if n := a.pollsAfter.Load(); n != 0 {
			t.Errorf("stopped %v: the process polled %d times once its withdrawal began", stopped, n)
		}
	}
}

// A PROCESS REFUSED ONCE THE PLANE NO LONGER HOLDS IT FINISHES WHAT IT HOLDS IN CUSTODY (#1168).
//
// The plane forgot it, so its poll is answered unregistered and it registers again, refused for
// good: nothing is routed to it any more, so it hands what it holds to custody once, claims it,
// and stops with the refusal once it holds nothing.
func TestARefusedProcessThePlaneNoLongerHoldsFinishesInCustody(t *testing.T) {
	a := refusingController(t)

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	run := runRefusable(t, c, newFollowingCompute(c))

	waitFor(t, func() bool { return a.sent(pollRoute) >= 1 })

	a.armed.Store(true)
	a.plane.ForgetForTest("n1")

	waitFor(t, func() bool { return slices.Equal(a.heard.first(), []string{"l1"}) })

	if n := run.compute.supersededCount(); n != 1 {
		t.Fatalf("what runs here was handed to custody %d times, want once", n)
	}

	run.compute.setHolding(false)
	waitRefused(t, run)
}

// A REFUSED PROCESS ANOTHER TOOK THE NAME FROM GOES TO CUSTODY, AND NEVER WITHDRAWS (#1168).
//
// Its poll is answered superseded, which leaves the wire it registered on: only its custody keeps
// it from withdrawing a name another process holds.
func TestARefusedProcessSupersededGoesToCustodyAndNeverWithdraws(t *testing.T) {
	a := refusingController(t)
	c, run := startRefused(t, a)

	a.mu.Lock()
	a.supersede = func(path string, _ int) bool { return path == pollRoute }
	a.mu.Unlock()

	waitFor(t, func() bool { return slices.Equal(a.heard.first(), []string{"l1"}) })

	if n := run.compute.supersededCount(); n != 1 {
		t.Fatalf("what runs here was handed to custody %d times, want once", n)
	}

	if c.WireVersion() == 0 {
		t.Fatal("a superseded poll cleared the wire, so nothing here can show a withdrawal held back")
	}

	run.compute.setHolding(false)
	waitRefused(t, run)

	if n := a.sent(withdrawRoute); n != 0 {
		t.Errorf("a superseded refused process withdrew %d times", n)
	}
}

// A REFUSED PROCESS WHOSE CONTROLLER FELL SILENT ASKS THE NEXT, AND NEVER REGISTERS THERE (#1168).
//
// The next controller does not hold it, and its poll says so: what runs here goes to custody,
// claimed at that controller.
func TestARefusedProcessWhoseControllerFellSilentAsksTheNext(t *testing.T) {
	a := refusingController(t)
	b := refusingController(t)
	b.armed.Store(true)

	_, run := startRefused(t, a, b.srv.URL)

	a.mu.Lock()
	a.drop = func(path string, _ int) bool { return path == pollRoute }
	a.mu.Unlock()

	waitFor(t, func() bool { return slices.Equal(b.heard.first(), []string{"l1"}) })

	if n := run.compute.supersededCount(); n != 1 {
		t.Fatalf("what runs here was handed to custody %d times, want once", n)
	}

	run.compute.setHolding(false)
	waitRefused(t, run)

	if n := b.sent(registerRoute); n != 0 {
		t.Errorf("the refused process registered %d times with the next controller", n)
	}
}

// A BLIP IS NOT THE PLANE'S WORD (#1168). A refused process whose controller missed polls, with
// another named that answers nothing, comes back to it and is still served there: nothing goes to
// custody, and it withdraws from it once it holds nothing.
func TestARefusedProcessComesBackToTheControllerThatStillHoldsIt(t *testing.T) {
	a := refusingController(t)
	_, run := startRefused(t, a, "http://"+deadAddress(t))

	base := a.sent(pollRoute)

	a.mu.Lock()
	a.drop = func(path string, n int) bool { return path == pollRoute && n > base && n <= base+3 }
	a.mu.Unlock()

	waitFor(t, func() bool { return a.sent(pollRoute) > base+8 })

	sweepCtx, cancelSweep := context.WithTimeout(t.Context(), 15*time.Second)
	err := a.plane.NewRunner().Sweep(sweepCtx)

	cancelSweep()

	if err != nil {
		t.Fatalf("the plane's sweep of a refused process it still holds, after a blip: %v", err)
	}

	if n := run.compute.supersededCount(); n != 0 || a.heard.first() != nil {
		t.Fatalf("a blip handed what runs here to custody %d times and claimed %v", n, a.heard.first())
	}

	run.compute.setHolding(false)
	waitRefused(t, run)

	if n := a.sent(withdrawRoute); n != 1 {
		t.Errorf("the process withdrew %d times from the controller that held it, want once", n)
	}
}

// A PROCESS REFUSED AT ITS FIRST REGISTRATION, HOLDING NOTHING IT KNOWS OF, STOPS AT ONCE (#2308):
// it opens no cache, polls nothing and hands nothing to custody.
func TestARefusedFirstRegistrationHoldingNothingStopsAtOnce(t *testing.T) {
	a := refusingController(t)
	a.armed.Store(true)

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	compute := newFollowingCompute(c)
	compute.setHolding(false)

	run := runRefusable(t, c, compute)
	waitRefused(t, run)

	if run.ready() || a.sent(pollRoute) != 0 || compute.supersededCount() != 0 {
		t.Errorf("a process refused at its first registration opened its caches %v, polled %d times and "+
			"handed its work to custody %d times", run.ready(), a.sent(pollRoute), compute.supersededCount())
	}
}

// waitRefused waits for the loop to end, and holds it to its refusal.
func waitRefused(t *testing.T, run *refusedRun) {
	t.Helper()

	select {
	case err := <-run.done:
		if !errors.Is(err, nodeclient.ErrRefused) {
			t.Fatalf("the process ended with %v, want its refusal", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the process did not stop")
	}
}

// runRefusable runs the node loop on c and compute.
func runRefusable(t *testing.T, c *nodeclient.Client, compute *followingCompute) *refusedRun {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	hurryCh := make(chan struct{})
	hurry := sync.OnceFunc(func() { close(hurryCh) })
	done := make(chan error, 1)

	var (
		wg    sync.WaitGroup
		ready atomic.Bool
	)

	wg.Go(func() {
		done <- nodeclient.Run(ctx, c, compute, nodeclient.LoopOptions{
			VCPU:         testNodeVCPU,
			Memory:       testNodeMemory,
			Provider:     config.ProviderDocker,
			Deployment:   deployment,
			Log:          slog.New(slog.DiscardHandler),
			Backoff:      20 * time.Millisecond,
			SweepEvery:   10 * time.Millisecond,
			DrainTimeout: time.Hour,
			Hurry:        hurryCh,
			Ready:        func() { ready.Store(true) },
		})
	})
	t.Cleanup(func() {
		cancel()
		hurry()
		wg.Wait()
	})

	return &refusedRun{compute: compute, stop: cancel, hurry: hurry, done: done, ready: ready.Load}
}
