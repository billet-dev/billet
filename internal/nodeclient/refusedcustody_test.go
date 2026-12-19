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

// refusingController is a controller whose registrations are refused for good once armed, and
// whose custody claims are answered and kept.
func refusingController(t *testing.T) (*controller, *atomic.Bool, *claimsHeard) {
	t.Helper()

	a := newController(t)
	armed := &atomic.Bool{}
	heard := &claimsHeard{}

	a.mu.Lock()
	a.respond = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == registerRoute && armed.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)

			if err := json.NewEncoder(w).Encode(nodeapi.ErrorResponse{
				Code: nodeapi.CodeRefused, Message: "this node's list names another node's instance",
			}); err != nil {
				t.Errorf("answer the refusal: %v", err)
			}

			return true
		}

		return heard.respond(w, r)
	}
	a.mu.Unlock()

	return a, armed, heard
}

// A PROCESS REFUSED WHILE THE PLANE STILL HOLDS IT KEEPS ANSWERING IT (#1168).
//
// Its recovery failed, so it registers again, and that registration is refused for good; the
// refusal changes nothing on the plane, so this process is still the one everything addressed to
// its node reaches. It keeps polling in draining mode: the plane's broadcast is answered at once,
// not after its command timeout; a launch is refused as draining and a destroy reaches its compute;
// nothing goes to custody; it never registers again; its caches are opened. Once it holds nothing it withdraws and stops with the refusal; stopped while it waits, it
// stops with the refusal at once.
func TestARefusedProcessThePlaneStillHoldsKeepsAnsweringIt(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		a, armed, heard := refusingController(t)

		a.mu.Lock()
		a.unavailable = func(path string, _ int) bool { return path == launchedRoute }
		a.mu.Unlock()

		c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		compute := newFollowingCompute(c)
		cancel, done, ready := runRefusable(t, c, compute)

		waitFor(t, func() bool { return a.sent(launchedRoute) >= 1 })

		if ready() {
			t.Fatalf("stopped %v: a process whose recovery failed opened its caches, so the drain's opening "+
				"cannot be seen", stopped)
		}

		registered := a.sent(registerRoute)
		armed.Store(true)

		// REFUSED, IT GOES ON POLLING.
		waitFor(t, func() bool { return a.sent(registerRoute) > registered })
		refusedAt, polledAt := a.sent(registerRoute), a.sent(pollRoute)
		waitFor(t, func() bool { return a.sent(pollRoute) > polledAt+2 })

		if !ready() {
			t.Fatalf("stopped %v: the drain did not open the caches its guests reach", stopped)
		}

		// THE PLANE'S BROADCAST IS ANSWERED, well inside its command timeout.
		sweepCtx, cancelSweep := context.WithTimeout(t.Context(), 15*time.Second)
		err = a.plane.NewRunner().Sweep(sweepCtx)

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

		if n := compute.supersededCount(); n != 0 || heard.first() != nil {
			t.Fatalf("stopped %v: a process the plane still holds handed its work to custody %d times and "+
				"claimed %v", stopped, n, heard.first())
		}

		if stopped {
			cancel()
		} else {
			compute.setHolding(false)
		}

		select {
		case err := <-done:
			if !errors.Is(err, nodeclient.ErrRefused) {
				t.Fatalf("stopped %v: the process ended with %v, want its refusal", stopped, err)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("stopped %v: the process did not stop", stopped)
		}

		if n := a.sent(registerRoute); n != refusedAt {
			t.Errorf("stopped %v: the refused process registered %d more times", stopped, n-refusedAt)
		}

		if withdrew := a.sent(withdrawRoute) > 0; withdrew != !stopped {
			t.Errorf("stopped %v: the process withdrew %v, want %v", stopped, withdrew, !stopped)
		}
	}
}

// A PROCESS REFUSED ONCE THE PLANE NO LONGER HOLDS IT FINISHES WHAT IT HOLDS IN CUSTODY (#1168).
//
// The plane forgot it, so its poll is answered unregistered and it registers again, refused for
// good: nothing is routed to it any more, so it hands what it holds to custody once, claims it,
// and stops with the refusal once it holds nothing, never withdrawing a registration it has not.
func TestARefusedProcessThePlaneNoLongerHoldsFinishesInCustody(t *testing.T) {
	a, armed, heard := refusingController(t)

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	compute := newFollowingCompute(c)
	_, done, _ := runRefusable(t, c, compute)

	waitFor(t, func() bool { return a.sent(pollRoute) >= 1 })

	armed.Store(true)
	a.plane.ForgetForTest("n1")

	waitFor(t, func() bool { return slices.Equal(heard.first(), []string{"l1"}) })

	if n := compute.supersededCount(); n != 1 {
		t.Fatalf("what runs here was handed to custody %d times, want once", n)
	}

	compute.setHolding(false)

	select {
	case err := <-done:
		if !errors.Is(err, nodeclient.ErrRefused) {
			t.Fatalf("the process ended with %v, want its refusal", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the process did not stop once it held nothing")
	}

	if n := a.sent(withdrawRoute); n != 0 {
		t.Errorf("a process the plane no longer holds withdrew %d times", n)
	}
}

// runRefusable runs the node loop on c and compute, answering its stop, its end and whether Ready
// was called.
func runRefusable(
	t *testing.T, c *nodeclient.Client, compute nodeclient.Compute,
) (context.CancelFunc, <-chan error, func() bool) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	hurry := make(chan struct{})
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
			Hurry:        hurry,
			Ready:        func() { ready.Store(true) },
		})
	})
	t.Cleanup(func() {
		cancel()
		close(hurry)
		wg.Wait()
	})

	return cancel, done, ready.Load
}
