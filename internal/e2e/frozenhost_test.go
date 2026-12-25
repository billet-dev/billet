package e2e

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/fakeactions"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/simulated"
	"github.com/billet-dev/billet/internal/state"
)

const (
	frozenHost        = "frozen-1"
	frozenIncarnation = "0123456789abcdef0123456789abcdef"
)

// firstLaunchFails is a backend whose first launch starts its compute and then fails, which
// its node answers by removing it and proving it gone.
type firstLaunchFails struct {
	*gatedProvider

	launches atomic.Int64
}

func (f *firstLaunchFails) Launch(ctx context.Context, spec provider.Spec) (*provider.Instance, error) {
	inst, err := f.Provider.Launch(ctx, spec)
	if f.launches.Add(1) == 1 && err == nil {
		return nil, errors.New("the guest ended as it started")
	}

	return inst, err
}

// A HOST THAT ANSWERS NOTHING HOLDS UP NO OTHER HOST'S TIER (#2624). A launch fails on a
// healthy host, which proves its compute gone, while another registered host takes no
// command. The failed runner is retired by its own host alone, and the tier launches again.
func TestAFrozenHostDoesNotHoldUpAnothersTier(t *testing.T) {
	const request int64 = 6201

	failing := &firstLaunchFails{gatedProvider: &gatedProvider{}}

	s, _, _ := simulatedStack(t, overTheWire,
		withBackend(config.ProviderSimulated, func(t *testing.T, deployment string) provider.Provider {
			t.Helper()

			p, err := simulated.New(deployment, simulated.WithLogger(testLogger(t)))
			if err != nil {
				t.Fatalf("simulated.New: %v", err)
			}
			failing.Provider = p

			return failing
		}),
		withAlsoConfigure(func(c *config.Config) {
			// THE TIER IS THE HEALTHY HOST'S, so the frozen one has no part in it.
			for i := range c.Tiers {
				c.Tiers[i].Node = "e2e-host"
			}
		}))

	deployment, err := state.DeploymentID(s.dir)
	if err != nil {
		t.Fatalf("DeploymentID: %v", err)
	}
	registerSilentHost(t, s.wireAddr, deployment, frozenHost, frozenIncarnation)

	stop := s.run(t)
	defer stop()

	// WITHDRAWN BEFORE THE PLANE STOPS, pass or fail: a command queued for it is otherwise
	// waited for past the plane's own stop.
	defer func() {
		if err := s.wire.Withdraw(context.WithoutCancel(t.Context()), frozenHost, frozenIncarnation); err != nil &&
			!errors.Is(err, nodeplane.ErrUnregistered) {
			t.Errorf("withdraw the frozen host: %v", err)
		}
	}()

	s.plane.queue(fakeactions.StatisticsJSON(1, 0),
		fakeactions.JobJSON("JobAvailable", request, "push", simulatedTier))
	awaitWithin(t, "billet to bid for the job", func() bool { return containsID(s.plane.acquiredIDs(), request) })
	s.plane.queue(fakeactions.StatisticsJSON(0, 1),
		fakeactions.JobJSON("JobAssigned", request, "push", simulatedTier))

	awaitWithin(t, "the first launch to fail", func() bool { return failing.launches.Load() >= 1 })

	// GITHUB STILL HAS THE JOB ASSIGNED, so its next messages have the tier launch for it.
	for range 3 {
		s.plane.queue(fakeactions.StatisticsJSON(0, 1))
	}
	awaitWithin(t, "the tier to launch again beside a host that answers nothing", func() bool {
		return failing.launches.Load() >= 2
	})

	leaseID, _ := provider.LeaseOf(s.awaitOneRunning(t)[0])
	if lease, err := s.alloc.Lease(t.Context(), leaseID); err != nil || lease.Node != s.node {
		t.Fatalf("the runner that replaced it is %+v, %v, want it on %s", lease, err, s.node)
	}

	// THE FAILED RUNNER IS SETTLED, not left behind: the one member is the running one.
	awaitWithin(t, "the failed runner to be retired", func() bool {
		members, err := s.alloc.PoolRunners(t.Context(), simulatedTier)

		return err == nil && len(members) == 1 && members[0].LeaseID == leaseID
	})
}

// NO OTHER HOST'S WORD SETTLES A LEASE WHOSE HOST IS NOT REGISTERED, and the host that comes
// back is asked again (#2624), here by a plane that delivered the launch and so knows its
// owner; TestADestroyNamingAHostThatIsGoneProvesNothing is the plane that does not. A job runs, its node hands it off and leaves, and a healthy
// host that holds nothing is registered: a destroy naming the lease's host is could-not-tell
// and the job runs on. The host's next process adopts it under the same name, and only then
// does the destroy end it.
func TestADestroyWaitsForTheHostItsLeaseRecords(t *testing.T) {
	const request int64 = 6301

	s, _, gate := simulatedStack(t, overTheWire)

	stop := s.run(t)
	defer stop()

	s.plane.queue(fakeactions.StatisticsJSON(1, 0),
		fakeactions.JobJSON("JobAvailable", request, "push", simulatedTier))
	awaitWithin(t, "billet to bid for the job", func() bool { return containsID(s.plane.acquiredIDs(), request) })
	s.plane.queue(fakeactions.StatisticsJSON(0, 1),
		fakeactions.JobJSON("JobAssigned", request, "push", simulatedTier))

	name := s.awaitOneRunning(t)[0]
	leaseID, _ := provider.LeaseOf(name)

	lease, err := s.alloc.Lease(t.Context(), leaseID)
	if err != nil || lease.Node != s.node {
		t.Fatalf("the job's lease is %+v, %v, want it on %s", lease, err, s.node)
	}

	s.hurryOnce.Do(func() { close(s.hurry) })
	s.stopNode()

	empty, err := simulated.New(s.assembled.ctl.Deployment(), simulated.WithLogger(testLogger(t)))
	if err != nil {
		t.Fatalf("simulated.New: %v", err)
	}
	startHost(t, s, "healthy-1", empty)

	if err := s.wire.NewRunner().DestroyOn(t.Context(), lease.RequestID, lease.Node); !errors.Is(err, dispatch.ErrCustody) {
		t.Errorf("a destroy naming a host that left answered %v, want ErrCustody", err)
	}
	if inst, found, err := gate.Find(t.Context(), name); err != nil || !found || !inst.Running {
		t.Fatalf("the job is not running after a destroy nobody could answer: %+v, %v, %v", inst, found, err)
	}
	if after, err := s.alloc.Lease(t.Context(), leaseID); err != nil || after.Node != s.node {
		t.Fatalf("the lease is %+v, %v, want it held on %s", after, err, s.node)
	}

	// THE HOST'S NEXT PROCESS ADOPTS THE JOB, and the lease still names that host.
	startHost(t, s, s.node, gate)
	if after, err := s.alloc.Lease(t.Context(), leaseID); err != nil || after.Node != s.node {
		t.Fatalf("after its node restarted the lease is %+v, %v, want it on %s", after, err, s.node)
	}

	awaitWithin(t, "the host that came back to end its job", func() bool {
		if err := s.wire.NewRunner().DestroyOn(t.Context(), lease.RequestID, lease.Node); err != nil {
			t.Logf("destroy on %s: %v", lease.Node, err)

			return false
		}

		_, found, err := gate.Find(t.Context(), name)

		return err == nil && !found
	})
}

// startHost starts a node process named host over p and waits until the plane has it.
func startHost(t *testing.T, s *stack, host string, p provider.Provider) {
	t.Helper()

	hurry := make(chan struct{})
	startNodeLoop(t, slog.New(slog.DiscardHandler), s.wireAddr, nodeProcess{
		host: host, deployment: s.assembled.ctl.Deployment(), provider: p, kind: s.kind, hurry: hurry,
	})
	// AFTER startNodeLoop's own cleanup, so it runs first and ends its drain.
	t.Cleanup(func() { close(hurry) })

	awaitWithin(t, host+" to poll", func() bool { return s.wire.WaitersForTest(host) > 0 })
}

// awaitWithin waits up to thirty seconds for what a test needs to have happened, far less
// than the plane waits for one command.
func awaitWithin(t *testing.T, what string, happened func() bool) {
	t.Helper()

	for deadline := time.Now().Add(30 * time.Second); !happened(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited 30 s for %s", what)
		}
	}
}
