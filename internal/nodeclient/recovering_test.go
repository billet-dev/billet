package nodeclient_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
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
	t.Cleanup(func() { _ = db.Close() }) //nolint:errcheck // the test's own throwaway ledger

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

// runRecovering runs the node loop on c and compute until the test ends, answering its end and
// whether Ready was called.
func runRecovering(t *testing.T, c *nodeclient.Client, compute *fakeCompute) (<-chan error, func() bool) {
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
		compute.setHolding(false)
		wg.Wait()
	})

	return done, ready.Load
}

// A RECOVERY THAT KEEPS FAILING TENDS WHAT IT ADOPTED AND LEAVES PLACEMENT (#1172).
//
// Its registration is accepted and its recovery fails, again and again. Between attempts it
// serves in draining mode on that registration: what it adopted is tended, a launch is refused
// as draining, which takes the node out of the ledger's placeable hosts, and it stays out across
// the failed attempts that follow, since it does not register again. Once a recovery succeeds it
// registers again, which puts it back, and it takes work.
func TestARecoveryThatKeepsFailingTendsWhatItAdoptedAndLeavesPlacement(t *testing.T) {
	a, ledger := ledgerController(t)

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	compute := &fakeCompute{holding: true, recoverErr: errors.New("the provider could not list its instances")}
	done, ready := runRecovering(t, c, compute)

	waitFor(t, func() bool { return compute.recoverCount() >= 1 })

	registered := a.sent(registerRoute)

	if hosts := placeableHosts(t, ledger); hosts != 1 {
		t.Fatalf("the ledger places on %d hosts after the registration, want the node's one", hosts)
	}

	// WHAT IT ADOPTED IS TENDED while its recovery fails.
	tended := compute.tended()
	waitFor(t, func() bool { return compute.tended() > tended })

	// A LAUNCH IS REFUSED AS DRAINING, and the node leaves placement.
	err = a.plane.NewRunner().Launch(t.Context(), testLease(9), dispatch.Job{RequestID: 901})
	if err == nil || !strings.Contains(err.Error(), "this node is draining and will not start new work") {
		t.Fatalf("a launch on a node whose recovery fails answered %v, want its draining refusal", err)
	}

	if _, launched, _ := compute.snapshot(); len(launched) != 0 {
		t.Fatalf("a node whose recovery fails launched %v", launched)
	}

	if hosts := placeableHosts(t, ledger); hosts != 0 {
		t.Fatalf("the ledger places on %d hosts once a launch was refused as draining, want none", hosts)
	}

	// AND STAYS OUT across the failed recoveries that follow: it does not register again.
	recovered := compute.recoverCount()
	waitFor(t, func() bool { return compute.recoverCount() > recovered+1 })

	if hosts := placeableHosts(t, ledger); hosts != 0 {
		t.Fatalf("the ledger places on %d hosts after more failed recoveries, want none", hosts)
	}

	if n := a.sent(registerRoute); n != registered {
		t.Fatalf("a node whose recovery fails registered %d more times on a registration that stands",
			n-registered)
	}

	if ready() {
		t.Fatal("a node whose recovery never succeeded opened its caches")
	}

	// A RECOVERY THAT SUCCEEDS REGISTERS AGAIN, which puts the node back.
	compute.setRecoverErr(nil)

	waitFor(t, func() bool { return ready() })

	if n := a.sent(registerRoute); n <= registered {
		t.Fatal("a recovery that succeeded after draining did not register again")
	}

	if hosts := placeableHosts(t, ledger); hosts != 1 {
		t.Fatalf("the ledger places on %d hosts once its recovery succeeded, want the node's one", hosts)
	}

	select {
	case err := <-done:
		t.Fatalf("the loop ended with %v", err)
	default:
	}
}

// A NODE RECOVERING WHOM THE PLANE FORGOT REGISTERS AGAIN (#1172): its draining serve stands
// on the registration it has, and the plane's word that it no longer holds it is the one thing
// that sends it back to register, as the healthy loop does.
func TestARecoveringNodeThePlaneForgotRegistersAgain(t *testing.T) {
	a := newController(t)

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	compute := &fakeCompute{holding: true, recoverErr: errors.New("the provider could not list its instances")}
	runRecovering(t, c, compute)

	waitFor(t, func() bool { return a.sent(pollRoute) >= 1 })

	registered := a.sent(registerRoute)
	a.plane.ForgetForTest("n1")

	waitFor(t, func() bool { return a.sent(registerRoute) > registered })
}
