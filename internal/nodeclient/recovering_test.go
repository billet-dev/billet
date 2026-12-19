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

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeclient"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// ledgerController is a controller whose plane's registrar is a real allocator on a throwaway
// ledger, so a node taken out of placement is taken out of the ledger's placeable hosts.
func ledgerController(t *testing.T) (*controller, *alloc.Allocator) {
	t.Helper()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: testNodeVCPU, MaxMemory: testNodeMemory},
		[]config.Tier{testTier})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	return newController(t, nodeplane.WithRegistrar(a)), a
}

// placeableHosts is how many hosts the ledger would place work on.
func placeableHosts(t *testing.T, a *alloc.Allocator) int {
	t.Helper()

	_, _, hosts, err := a.PlaceableContribution(t.Context())
	if err != nil {
		t.Fatalf("read the placeable hosts: %v", err)
	}

	return hosts
}

// setRecoverErr sets what the compute's recovery answers.
func (f *fakeCompute) setRecoverErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.recoverErr = err
}

// runRecovering runs the node loop on c and compute until the test ends, answering its end.
// onReady, if any, is called as Ready is.
func runRecovering(t *testing.T, c *nodeclient.Client, compute *fakeCompute, onReady func()) <-chan error {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	hurry := make(chan struct{})
	done := make(chan error, 1)

	var wg sync.WaitGroup

	ready := func() {}
	if onReady != nil {
		ready = onReady
	}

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
			Ready:        ready,
		})
	})
	t.Cleanup(func() {
		cancel()
		close(hurry)
		compute.setHolding(false)
		wg.Wait()
	})

	return done
}

// A RECOVERY THAT KEEPS FAILING TENDS WHAT IT ADOPTED AND LEAVES PLACEMENT (#1172).
//
// Its registration is accepted and its recovery fails, again and again. Between attempts it
// serves in draining mode on that registration: it tends, a destroy the plane sends reaches its
// compute, a launch is refused as draining, which takes the node out of the ledger's placeable
// hosts, and it stays out across the failed attempts that follow, since it does not register
// again; no retry cuts a poll. Once a recovery succeeds it registers again, which puts it back,
// opens its caches only after that, and takes work.
func TestARecoveryThatKeepsFailingTendsWhatItAdoptedAndLeavesPlacement(t *testing.T) {
	a, ledger := ledgerController(t)

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var (
		ready          atomic.Bool
		registeredThen atomic.Int64
	)

	compute := &fakeCompute{holding: true, recoverErr: errors.New("the provider could not list its instances")}
	done := runRecovering(t, c, compute, func() {
		registeredThen.Store(int64(a.sent(registerRoute)))
		ready.Store(true)
	})

	waitFor(t, func() bool { return compute.recoverCount() >= 1 && a.sent(pollRoute) >= 1 })

	registered := a.sent(registerRoute)

	if hosts := placeableHosts(t, ledger); hosts != 1 {
		t.Fatalf("the ledger places on %d hosts after the registration, want the node's one", hosts)
	}

	// IT TENDS, and a destroy the plane sends reaches the compute, while its recovery fails.
	tended := compute.tended()
	waitFor(t, func() bool { return compute.tended() > tended })

	runner := a.plane.NewRunner()

	if err := runner.Destroy(t.Context(), 902); err != nil {
		t.Fatalf("a destroy of a node whose recovery fails: %v", err)
	}

	if _, _, destroyed := compute.snapshot(); !slices.Contains(destroyed, 902) {
		t.Fatalf("a destroy did not reach a node whose recovery fails; it destroyed %v", destroyed)
	}

	// A LAUNCH IS REFUSED AS DRAINING, and the node leaves placement.
	err = runner.Launch(t.Context(), testLease(9), dispatch.Job{RequestID: 901})
	if err == nil || !strings.Contains(err.Error(), "this node is draining and will not start new work") {
		t.Fatalf("a launch on a node whose recovery fails answered %v, want its draining refusal", err)
	}

	if _, launched, _ := compute.snapshot(); len(launched) != 0 {
		t.Fatalf("a node whose recovery fails launched %v", launched)
	}

	if hosts := placeableHosts(t, ledger); hosts != 0 {
		t.Fatalf("the ledger places on %d hosts once a launch was refused as draining, want none", hosts)
	}

	// AND STAYS OUT across the failed recoveries that follow: it does not register again, and
	// no retry cuts a poll.
	recovered := compute.recoverCount()
	waitFor(t, func() bool { return compute.recoverCount() > recovered+1 })

	if hosts := placeableHosts(t, ledger); hosts != 0 {
		t.Fatalf("the ledger places on %d hosts after more failed recoveries, want none", hosts)
	}

	if n := a.sent(registerRoute); n != registered {
		t.Fatalf("a node whose recovery fails registered %d more times on a registration that stands",
			n-registered)
	}

	if n := a.cutPolls.Load(); n != 0 {
		t.Fatalf("a node whose recovery fails hung up on %d polls before the plane answered", n)
	}

	if ready.Load() {
		t.Fatal("a node whose recovery never succeeded opened its caches")
	}

	// A RECOVERY THAT SUCCEEDS REGISTERS AGAIN, which puts the node back, before Ready.
	compute.setRecoverErr(nil)

	waitFor(t, ready.Load)

	if n := registeredThen.Load(); n <= int64(registered) {
		t.Fatalf("Ready ran with %d registrations, want one past the %d it drained on", n, registered)
	}

	if hosts := placeableHosts(t, ledger); hosts != 1 {
		t.Fatalf("the ledger places on %d hosts once its recovery succeeded, want the node's one", hosts)
	}

	if err := runner.Launch(t.Context(), testLease(10), dispatch.Job{RequestID: 903}); err != nil {
		t.Fatalf("a launch once the node recovered: %v", err)
	}

	if _, launched, _ := compute.snapshot(); !slices.Contains(launched, 903) {
		t.Fatalf("a node that recovered launched %v, want 903", launched)
	}

	select {
	case err := <-done:
		t.Fatalf("the loop ended with %v", err)
	default:
	}
}

// A NODE RECOVERING WHOM THE PLANE FORGOT REGISTERS AGAIN (#1172), and only then: its draining
// serve stands on the registration it has, and the plane's word that it no longer holds it is
// what sends it back to register, as the healthy loop does.
func TestARecoveringNodeThePlaneForgotRegistersAgain(t *testing.T) {
	a := newController(t)

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	compute := &fakeCompute{holding: true, recoverErr: errors.New("the provider could not list its instances")}
	runRecovering(t, c, compute, nil)

	waitFor(t, func() bool { return compute.recoverCount() >= 3 })

	registered := a.sent(registerRoute)
	if registered != 1 {
		t.Fatalf("a node whose recovery fails registered %d times before the plane forgot it, want once", registered)
	}

	a.plane.ForgetForTest("n1")

	waitFor(t, func() bool { return a.sent(registerRoute) > registered })
}

// A NODE RECOVERING ANOTHER PROCESS TOOK THE NAME FROM DRAINS AS SUPERSEDED (#1172): what it
// holds goes to custody once, claimed, and it ends superseded once it holds nothing.
func TestARecoveringNodeSupersededDrainsInCustody(t *testing.T) {
	a := refusingController(t)

	a.mu.Lock()
	a.unavailable = func(path string, _ int) bool { return path == launchedRoute }
	a.mu.Unlock()

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	run := runRefusable(t, c, newFollowingCompute(c))

	waitFor(t, func() bool { return a.sent(pollRoute) >= 1 })

	a.mu.Lock()
	a.supersede = func(path string, _ int) bool { return path == pollRoute }
	a.mu.Unlock()

	waitFor(t, func() bool { return slices.Equal(a.heard.first(), []string{"l1"}) })

	if n := run.compute.supersededCount(); n != 1 {
		t.Fatalf("what runs here was handed to custody %d times, want once", n)
	}

	run.compute.setHolding(false)

	select {
	case err := <-run.done:
		if !errors.Is(err, nodeclient.ErrSuperseded) {
			t.Fatalf("the process ended with %v, want superseded", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the process did not stop once it held nothing")
	}
}

// A NODE RECOVERING WHOSE CONTROLLER IS LOST REGISTERS WITH THE NEXT (#1172): polls no controller
// answers are counted across the serves between its recoveries, and a recovery no controller
// answers counts with them, so the controller is lost after two in a row of either.
func TestARecoveringNodeWhoseControllerIsLostRegistersWithTheNext(t *testing.T) {
	for _, lost := range []string{"its polls", "its recovery"} {
		a, b := newController(t), newController(t)

		c, err := nodeclient.New(nodeclient.Options{Node: "n1", Targets: []nodeclient.Target{
			{Base: a.srv.URL}, {Base: b.srv.URL},
		}})
		if err != nil {
			t.Fatalf("%s: New: %v", lost, err)
		}

		var compute *fakeCompute
		if lost == "its polls" {
			compute = &fakeCompute{holding: true, recoverErr: errors.New("the provider could not list its instances")}
			runRecovering(t, c, compute, nil)
		} else {
			// Its recovery asks the plane, and fails first for an answer of its own.
			a.mu.Lock()
			a.unavailable = func(path string, _ int) bool { return path == launchedRoute }
			a.mu.Unlock()

			run := runRefusable(t, c, newFollowingCompute(c))
			compute = run.compute.fakeCompute
		}

		waitFor(t, func() bool { return a.sent(pollRoute) >= 1 })

		polled := a.sent(pollRoute)

		// EVERYTHING DROPPED, the recovery's request included: the 503 above is an answer, and
		// the handler judges it before a drop.
		a.mu.Lock()
		a.unavailable = nil
		a.drop = func(string, int) bool { return true }
		a.mu.Unlock()

		waitFor(t, func() bool { return b.sent(registerRoute) >= 1 })

		// A RECOVERY NO CONTROLLER ANSWERED counts toward the two, so the node polls the lost
		// controller at most once before it registers with the next.
		if n := a.sent(pollRoute) - polled; lost == "its recovery" && n > 1 {
			t.Errorf("%s: the node polled the lost controller %d times before registering with the next", lost, n)
		}

		if compute.supersededCount() != 0 {
			t.Errorf("%s: a lost controller handed what runs here to custody", lost)
		}
	}
}

// A RECOVERY WHOSE LIST THE PLANE REFUSED REGISTERS AGAIN WITH IT (#1081, #1172), without
// draining: the refusal is the plane's word, met again at the registration.
func TestARecoveryWhoseListIsRefusedRegistersAgainWithoutDraining(t *testing.T) {
	a := newController(t)

	a.mu.Lock()
	a.respond = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != launchedRoute {
			return false
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)

		if err := json.NewEncoder(w).Encode(nodeapi.ErrorResponse{
			Code: nodeapi.CodeRefused, Message: "this host's list names another node's instance",
		}); err != nil {
			t.Errorf("answer the refusal: %v", err)
		}

		return true
	}
	a.mu.Unlock()

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	runRefusable(t, c, newFollowingCompute(c))

	waitFor(t, func() bool { return a.sent(registerRoute) >= 3 })

	if n := a.sent(pollRoute); n != 0 {
		t.Fatalf("a node whose list was refused drained, polling %d times, rather than registering again", n)
	}
}
