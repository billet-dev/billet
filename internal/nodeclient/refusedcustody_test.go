package nodeclient_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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

// refusing is a controller whose registrations are refused for good once armed, counted, and
// whose custody claims are answered and kept. It holds a withdrawal's answer until a poll
// arrives or half a second passes, many of the loop's poll windows and backoffs, so a poll sent
// once the withdrawal began is waited for.
type refusing struct {
	*controller

	armed   atomic.Bool
	refused atomic.Int64
	heard   *claimsHeard
	polled  chan struct{}
}

func refusingController(t *testing.T) *refusing {
	t.Helper()

	r := &refusing{controller: newController(t), heard: &claimsHeard{}, polled: make(chan struct{}, 1)}

	r.mu.Lock()
	r.respond = func(w http.ResponseWriter, req *http.Request) bool {
		switch {
		case req.URL.Path == registerRoute && r.armed.Load():
			r.refused.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)

			if err := json.NewEncoder(w).Encode(nodeapi.ErrorResponse{
				Code: nodeapi.CodeRefused, Message: "this node's list names another node's instance",
			}); err != nil {
				t.Errorf("answer the refusal: %v", err)
			}

			return true
		case req.URL.Path == pollRoute:
			select {
			case r.polled <- struct{}{}:
			default:
			}
		case req.URL.Path == withdrawRoute:
			select {
			case <-r.polled:
			default:
			}

			select {
			case <-r.polled:
			case <-time.After(500 * time.Millisecond):
			}
		}

		return r.heard.respond(w, req)
	}
	r.mu.Unlock()

	return r
}

// watch is a node's transport, on a transport of its own, that says what the node sent: a poll
// sent once a withdrawal began, whether a refused registration carried guest disks, and, once
// armed, a stop as soon as a refusal is read.
type watch struct {
	next         http.Transport
	withdrawing  atomic.Bool
	pollsAfter   atomic.Int64
	refusedDisks atomic.Bool
	onRefusal    atomic.Pointer[func()]
}

func (w *watch) RoundTrip(req *http.Request) (*http.Response, error) {
	var carriedDisks bool

	switch req.URL.Path {
	case withdrawRoute:
		w.withdrawing.Store(true)
	case pollRoute:
		if w.withdrawing.Load() {
			w.pollsAfter.Add(1)
		}
	case registerRoute:
		if req.Body != nil {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}

			req.Body = io.NopCloser(bytes.NewReader(body))
			carriedDisks = saidDisks(string(body))
		}
	}

	res, err := w.next.RoundTrip(req)
	if err == nil && req.URL.Path == registerRoute && res.StatusCode == http.StatusForbidden {
		if carriedDisks {
			w.refusedDisks.Store(true)
		}

		if stop := w.onRefusal.Load(); stop != nil {
			(*stop)()
		}
	}

	return res, err
}

// client is a node client of the controllers at bases, the first of them current, sending
// through w.
func (w *watch) client(t *testing.T, bases ...string) *nodeclient.Client {
	t.Helper()

	opts := nodeclient.Options{Node: "n1"}
	for _, base := range bases {
		opts.Targets = append(opts.Targets, nodeclient.Target{Base: base, HTTP: &http.Client{Transport: w}})
	}

	c, err := nodeclient.New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	t.Cleanup(w.next.CloseIdleConnections)

	return c
}

// refusedRun is the node loop on a client and its compute.
type refusedRun struct {
	compute *followingCompute
	stop    context.CancelFunc
	hurry   func()
	done    <-chan error
	ready   func() bool
	watch   *watch
}

// startRefused runs the loop against a and then the bases after it, and returns once a, having
// accepted its first registration, has refused the registration that follows and it has polled
// a since. Its recovery fails until a is armed, so it drains on that first registration (#1172),
// then succeeds, so it registers again to take work, which a refuses. A stopAtRefusal run is
// stopped as the refusal is read.
func startRefused(t *testing.T, a *refusing, stopAtRefusal bool, bases ...string) (*nodeclient.Client, *refusedRun) {
	t.Helper()

	a.mu.Lock()
	a.unavailable = func(path string, _ int) bool { return path == launchedRoute }
	a.mu.Unlock()

	w := &watch{}
	c := w.client(t, append([]string{a.srv.URL}, bases...)...)
	run := runRefusable(t, c, newFollowingCompute(c))
	run.watch = w

	// SAMPLED ONCE IT DRAINS on its first registration, so a recovery has failed and been
	// answered by then.
	waitFor(t, func() bool { return a.sent(pollRoute) >= 1 })

	if run.ready() {
		t.Fatal("a process whose recovery failed opened its caches, so the drain's opening cannot be seen")
	}

	if stopAtRefusal {
		stop := func() { run.stop() }
		w.onRefusal.Store(&stop)
	}

	a.armed.Store(true)

	a.mu.Lock()
	a.unavailable = nil
	a.mu.Unlock()

	waitFor(t, func() bool { return a.refused.Load() >= 1 })
	polled := a.sent(pollRoute)
	waitFor(t, func() bool { return a.sent(pollRoute) > polled+2 })

	return c, run
}

// A PROCESS REFUSED WHILE THE PLANE STILL HOLDS IT KEEPS ANSWERING IT (#1168).
//
// Its recovery succeeded after failing, so it registers again, refused for good; the plane
// still holds this process, so everything addressed to its node reaches it. It keeps polling in
// draining mode: the plane's broadcast is answered, a launch is refused as draining and a destroy
// reaches its compute; nothing goes to custody; it never registers again; its caches are opened. A
// stop does not end the wait: what it holds finishing does, or a second signal. Either way it
// withdraws as it stops, and polls no more once it began to.
func TestARefusedProcessThePlaneStillHoldsKeepsAnsweringIt(t *testing.T) {
	for _, end := range []string{"finished", "stopped, then a second signal", "stopped, then finished"} {
		a := refusingController(t)
		_, run := startRefused(t, a, false)
		compute := run.compute

		refused := a.refused.Load()

		if !run.ready() {
			t.Fatalf("%s: the drain did not open the caches its guests reach", end)
		}

		if compute.aliveCount() < 1 || compute.aliveReturnedCount() != 0 {
			t.Fatalf("%s: the janitor started %d times and ended %d, want running", end,
				compute.aliveCount(), compute.aliveReturnedCount())
		}

		// THE PLANE'S BROADCAST IS ANSWERED by a node it still lists.
		sweepListed(t, a, end)

		// A LAUNCH IS REFUSED AS DRAINING, and a destroy reaches the compute.
		runner := a.plane.NewRunner()

		err := runner.Launch(t.Context(), testLease(9), dispatch.Job{RequestID: 901})
		if err == nil || !strings.Contains(err.Error(), "this node is draining and will not start new work") {
			t.Fatalf("%s: a launch on a refused process answered %v, want its draining refusal", end, err)
		}

		if err := runner.Destroy(t.Context(), 902); err != nil {
			t.Fatalf("%s: a destroy of a refused process the plane still holds: %v", end, err)
		}

		if _, launched, destroyed := compute.snapshot(); slices.Contains(launched, 901) || !slices.Contains(destroyed, 902) {
			t.Fatalf("%s: the compute launched %v and destroyed %v, want no 901 and 902 destroyed",
				end, launched, destroyed)
		}

		if end != "finished" {
			// A STOP DOES NOT END THE WAIT: it goes on polling.
			run.stop()

			polled := a.sent(pollRoute)
			waitFor(t, func() bool { return a.sent(pollRoute) > polled+2 })

			select {
			case err := <-run.done:
				t.Fatalf("%s: the process ended with %v on the first signal, while compute ran here", end, err)
			default:
			}
		}

		if end == "stopped, then a second signal" {
			run.hurry()
		} else {
			compute.setHolding(false)
		}

		waitRefused(t, run)

		if n := compute.supersededCount(); n != 0 || a.heard.first() != nil {
			t.Fatalf("%s: a process the plane still holds handed its work to custody %d times and claimed %v",
				end, n, a.heard.first())
		}

		if n := a.refused.Load(); n != refused {
			t.Errorf("%s: the refused process registered %d more times", end, n-refused)
		}

		if n := a.sent(withdrawRoute); n != 1 {
			t.Errorf("%s: the process withdrew %d times, want once", end, n)
		}

		if n := run.watch.pollsAfter.Load(); n != 0 {
			t.Errorf("%s: the process polled %d times once its withdrawal began", end, n)
		}
	}
}

// A STOP READ WITH THE REFUSAL DOES NOT TURN IT INTO A STOP'S DRAIN (#1168), which would register
// again or hand over: the refused process drains, polling, until a second signal.
func TestARefusalReadWithAStopStillDrainsAsRefused(t *testing.T) {
	a := refusingController(t)
	_, run := startRefused(t, a, true)

	refused := a.refused.Load()
	polled := a.sent(pollRoute)
	waitFor(t, func() bool { return a.sent(pollRoute) > polled+2 })

	run.hurry()
	waitRefused(t, run)

	if n := a.refused.Load(); n != refused {
		t.Errorf("a refused process stopped as it was refused registered %d more times", n-refused)
	}

	if n := run.compute.supersededCount(); n != 0 {
		t.Errorf("a refused process stopped as it was refused handed its work to custody %d times", n)
	}

	if n := a.sent(withdrawRoute); n != 1 {
		t.Errorf("a refused process stopped as it was refused withdrew %d times, want once", n)
	}

	if n := run.watch.pollsAfter.Load(); n != 0 {
		t.Errorf("a refused process stopped as it was refused polled %d times once its withdrawal began", n)
	}
}

// A STOP DOES NOT CUT SHORT THE RETRY A REFUSAL LED TO (#1168): a registration that carried its
// guest disks is asked again without them, whatever a stop read with the refusal says, and the
// plane's verdict on that retry is the answer.
func TestARefusalIsStillTheAnswerWhenAStopCutsItsRetryShort(t *testing.T) {
	a := refusingController(t)
	w := &watch{}
	c := w.client(t, a.srv.URL)

	if err := c.Register(t.Context(), disksRegistration()); err != nil {
		t.Fatalf("the first registration: %v", err)
	}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()

	stopAt := func() { stop() }
	w.onRefusal.Store(&stopAt)
	a.armed.Store(true)

	err := c.Register(ctx, disksRegistration())

	if !w.refusedDisks.Load() {
		t.Fatal("the refused registration carried no guest disks, so nothing was retried")
	}

	if !errors.Is(err, nodeclient.ErrRefused) {
		t.Fatalf("a refusal whose retry came after a stop answered %v, want the plane's refusal", err)
	}

	if n := a.refused.Load(); n < 2 {
		t.Fatalf("the plane refused %d registrations, want the retry asked as well", n)
	}
}

// A PROCESS REFUSED ONCE THE PLANE NO LONGER HOLDS IT FINISHES WHAT IT HOLDS IN CUSTODY (#1168).
//
// The plane forgot it, so its poll is answered unregistered and it registers again, refused for
// good: nothing is routed to it any more, so it hands what it holds to custody once, claims it,
// never registers again, and stops with the refusal once it holds nothing. (It withdraws nothing
// here whatever custody says: the unregistered answer cleared its wire, which the superseded test
// does not.)
func TestARefusedProcessThePlaneNoLongerHoldsFinishesInCustody(t *testing.T) {
	a := refusingController(t)
	w := &watch{}
	c := w.client(t, a.srv.URL)
	run := runRefusable(t, c, newFollowingCompute(c))

	waitFor(t, func() bool { return a.sent(pollRoute) >= 1 })

	a.armed.Store(true)
	a.plane.ForgetForTest("n1")

	waitFor(t, func() bool { return slices.Equal(a.heard.first(), []string{"l1"}) })

	if n := run.compute.supersededCount(); n != 1 {
		t.Fatalf("what runs here was handed to custody %d times, want once", n)
	}

	refused := a.refused.Load()

	run.compute.setHolding(false)
	waitRefused(t, run)

	if n := a.refused.Load(); n != refused {
		t.Errorf("a refused process in custody registered %d more times", n-refused)
	}
}

// A REFUSED PROCESS ANOTHER TOOK THE NAME FROM GOES TO CUSTODY, AND NEVER WITHDRAWS (#1168).
//
// Its poll is answered superseded, which leaves the wire it registered on: only its custody keeps
// it from withdrawing a name another process holds.
func TestARefusedProcessSupersededGoesToCustodyAndNeverWithdraws(t *testing.T) {
	a := refusingController(t)
	c, run := startRefused(t, a, false)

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

	_, run := startRefused(t, a, false, b.srv.URL)

	a.mu.Lock()
	a.drop = func(path string, _ int) bool { return path == pollRoute }
	a.mu.Unlock()

	waitFor(t, func() bool { return slices.Equal(b.heard.first(), []string{"l1"}) })

	if n := b.sent(pollRoute); n < 1 {
		t.Fatalf("the next controller was polled %d times before its custody claim", n)
	}

	if n := run.compute.supersededCount(); n != 1 {
		t.Fatalf("what runs here was handed to custody %d times, want once", n)
	}

	run.compute.setHolding(false)
	waitRefused(t, run)

	if n := b.sent(registerRoute); n != 0 {
		t.Errorf("the refused process registered %d times with the next controller", n)
	}
}

// A BLIP IS NOT THE PLANE'S WORD (#1168). A refused process whose controller missed polls asks
// the next, which answers nothing, and comes back to the first, which still holds it and serves
// it: nothing goes to custody, and it withdraws from the first once it holds nothing.
func TestARefusedProcessComesBackToTheControllerThatStillHoldsIt(t *testing.T) {
	a := refusingController(t)
	b := refusingController(t)

	b.mu.Lock()
	b.drop = func(string, int) bool { return true }
	b.mu.Unlock()

	_, run := startRefused(t, a, false, b.srv.URL)

	base := a.sent(pollRoute)

	a.mu.Lock()
	a.drop = func(path string, n int) bool { return path == pollRoute && n > base && n <= base+3 }
	a.mu.Unlock()

	waitFor(t, func() bool { return b.sent(pollRoute) >= 2 && a.sent(pollRoute) > base+8 })

	sweepListed(t, a, "after a blip")

	if n := run.compute.supersededCount(); n != 0 || a.heard.first() != nil {
		t.Fatalf("a blip handed what runs here to custody %d times and claimed %v", n, a.heard.first())
	}

	run.compute.setHolding(false)
	waitRefused(t, run)

	if n := a.sent(withdrawRoute); n != 1 {
		t.Errorf("the process withdrew %d times from the controller that held it, want once", n)
	}

	if n := b.sent(registerRoute); n != 0 {
		t.Errorf("the refused process registered %d times with the controller that answered nothing", n)
	}
}

// A PROCESS REFUSED AT ITS FIRST REGISTRATION, HOLDING NOTHING IT KNOWS OF, STOPS AT ONCE (#2308):
// it opens no cache, polls nothing and hands nothing to custody.
func TestARefusedFirstRegistrationHoldingNothingStopsAtOnce(t *testing.T) {
	a := refusingController(t)
	a.armed.Store(true)

	w := &watch{}
	c := w.client(t, a.srv.URL)
	compute := newFollowingCompute(c)
	compute.setHolding(false)

	run := runRefusable(t, c, compute)
	waitRefused(t, run)

	if run.ready() || a.sent(pollRoute) != 0 || compute.supersededCount() != 0 {
		t.Errorf("a process refused at its first registration opened its caches %v, polled %d times and "+
			"handed its work to custody %d times", run.ready(), a.sent(pollRoute), compute.supersededCount())
	}
}

// sweepListed holds a's plane to listing the refused process's node, then sweeps it: a sweep of
// a fleet the plane lists nothing in would answer nil without asking anyone.
func sweepListed(t *testing.T, a *refusing, when string) {
	t.Helper()

	if nodes := a.plane.Nodes(); !slices.Equal(nodes, []string{"n1"}) {
		t.Fatalf("%s: the plane lists %v, want the refused process's node", when, nodes)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	if err := a.plane.NewRunner().Sweep(ctx); err != nil {
		t.Fatalf("%s: the plane's sweep of a refused process it still holds: %v", when, err)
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

// runRefusable runs the node loop on c and compute. Its cleanup lets what compute holds finish,
// so a loop that ignores its second signal is still joined.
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
		compute.setHolding(false)
		wg.Wait()
	})

	return &refusedRun{compute: compute, stop: cancel, hurry: hurry, done: done, ready: ready.Load}
}
