package e2e

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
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
// owner; TestADestroyNamingAHostThatIsGoneProvesNothing is the plane that does not. A job
// runs, its node hands it off and leaves, and a healthy host that holds nothing is
// registered: a destroy naming the lease's host is could-not-tell and the job runs on. The
// host's next process adopts it under the same name, and only then does the destroy end it.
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

// A RETIREMENT LEFT BY ONE CONTROLLER IS FINISHED BY THE NEXT ONCE ITS HOST REGISTERS, with
// nobody asked to release anything (#2624), which is every upgrade's order: the controller
// serves before its hosts are back. Until then the capacity is held, whether the host is
// away for a moment or long enough for the lease to be quarantined.
func TestARetirementAHostWasAwayForEndsWhenItRegisters(t *testing.T) {
	const request int64 = 6501

	for name, tc := range map[string]struct {
		away time.Duration
		// released is an operator's word that the host is gone for good, here a wrong one.
		released bool
	}{
		"back before its lease expires":      {},
		"back after its lease expired":       {away: time.Hour},
		"back after an operator released it": {away: time.Hour, released: true},
	} {
		t.Run(name, func(t *testing.T) {
			first, _, gate := simulatedStack(t, overTheWire)
			first.plane.mu.Lock()
			first.plane.tier = simulatedTier
			first.plane.mu.Unlock()
			stop := first.run(t)

			first.plane.queue(fakeactions.StatisticsJSON(1, 0),
				fakeactions.JobJSON("JobAvailable", request, "push", simulatedTier))
			awaitWithin(t, "billet to bid for the job", func() bool {
				return containsID(first.plane.acquiredIDs(), request)
			})
			first.plane.queue(fakeactions.StatisticsJSON(0, 1),
				fakeactions.JobJSON("JobAssigned", request, "push", simulatedTier))

			instance := first.awaitOneRunning(t)[0]
			leaseID, _ := provider.LeaseOf(instance)

			// ACKNOWLEDGED FIRST: an assignment left unacknowledged is redelivered to the next
			// controller, which rightly starts another runner for it.
			awaitWithin(t, "both messages to be acknowledged", func() bool { return len(first.plane.ackedIDs()) >= 2 })

			// THE CONTROLLER STOPS WITH THE RUNNER RETIRING, and its host with the runner running.
			stop()

			if err := first.alloc.RetirePoolRunner(t.Context(), leaseID); err != nil {
				t.Fatalf("RetirePoolRunner: %v", err)
			}

			first.stopNode()
			first.closeDB()

			clock := &offsetClock{}
			s := newStackIn(t, first.dir, first.plane, overTheWire, withClock(clock.now),
				withReapInterval(50*time.Millisecond), withTiers(first.tiers),
				withBackend(config.ProviderSimulated, func(*testing.T, string) provider.Provider { return gate }),
				func(c *stackConfig) { c.noFirstNode = true })
			s.run(t)

			// ANOTHER HOST, WHICH HOLDS NOTHING, is there before the one that matters.
			empty, err := simulated.New(s.assembled.ctl.Deployment(), simulated.WithLogger(testLogger(t)))
			if err != nil {
				t.Fatalf("simulated.New: %v", err)
			}
			startHost(t, s, "healthy-1", empty)

			// ITS REGISTRATION GOES FIRST, so the host has been asked for by then or is next.
			awaitWithin(t, "the retirement to be asked", func() bool {
				s.plane.mu.Lock()
				defer s.plane.mu.Unlock()

				return s.plane.registeredRunner == ""
			})

			if tc.away > 0 {
				clock.advance(tc.away)
				awaitWithin(t, "the lease to be quarantined", func() bool {
					held, err := s.alloc.Quarantined(t.Context())

					return err == nil && len(held) == 1 && held[0].ID == leaseID
				})
			}

			if inst, found, err := gate.Find(t.Context(), instance); err != nil || !found || !inst.Running {
				t.Fatalf("the runner is not running while its host is away: %+v, %v, %v", inst, found, err)
			}
			// TRIED TWICE MORE while its host is away: the second is asked only once the first
			// has ended.
			asked := s.plane.runnersLookedUp()
			awaitWithin(t, "the retirement to be tried twice more", func() bool {
				return s.plane.runnersLookedUp() >= asked+2
			})
			if after, err := s.alloc.Lease(t.Context(), leaseID); err != nil || after.Phase.Terminal() {
				t.Fatalf("while its host is away the lease is %+v, %v, want it held", after, err)
			}

			settled := func() bool {
				members, err := s.alloc.PoolRunners(t.Context(), simulatedTier)

				return err == nil && !slices.ContainsFunc(members, func(m alloc.PoolRunner) bool {
					return m.LeaseID == leaseID
				})
			}
			if tc.released {
				if _, err := s.alloc.ForceRelease(t.Context(), leaseID); err != nil {
					t.Fatalf("ForceRelease: %v", err)
				}
				awaitWithin(t, "the released retirement to be forgotten", settled)
			}

			back := time.Now()
			startHost(t, s, s.node, gate)

			// ITS RUNNER GOES TOO, a wrongly released one as an instance no lease accounts for.
			awaitWithin(t, "the host that came back to end the runner and its retirement", func() bool {
				_, found, err := gate.Find(t.Context(), instance)

				return err == nil && !found && settled()
			})
			t.Logf("settled %s after its host was started", time.Since(back).Round(time.Millisecond))

			// ENDED, AND SAID SO: an unread lease is not an ended one.
			if after, err := s.alloc.Lease(t.Context(), leaseID); !errors.Is(err, alloc.ErrLeaseNotFound) {
				t.Errorf("the lease reads %+v, %v, want it ended and its capacity back", after, err)
			}
		})
	}
}

// A LAUNCH ITS HOST LEFT BEFORE TAKING IS RELEASED AT ONCE (#2623, #2624): nothing started,
// the lease names no host, and no host is asked about it. A node's planned restart does this
// to every launch queued for it.
func TestALaunchALeavingHostNeverTookIsReleasedAtOnce(t *testing.T) {
	const request int64 = 6401

	s, _, _ := simulatedStack(t, overTheWire, func(c *stackConfig) { c.noFirstNode = true },
		withAlsoConfigure(func(c *config.Config) {
			for i := range c.Tiers {
				c.Tiers[i].Node = frozenHost
			}
		}))
	registerSilentHost(t, s.wireAddr, s.assembled.ctl.Deployment(), frozenHost, frozenIncarnation)
	s.run(t)

	s.plane.queue(fakeactions.StatisticsJSON(1, 0),
		fakeactions.JobJSON("JobAvailable", request, "push", simulatedTier))
	awaitWithin(t, "billet to bid for the job", func() bool { return containsID(s.plane.acquiredIDs(), request) })
	s.plane.queue(fakeactions.StatisticsJSON(0, 1),
		fakeactions.JobJSON("JobAssigned", request, "push", simulatedTier))
	awaitWithin(t, "the launch to be queued for its host", func() bool {
		return s.wire.QueuedLaunchForTest(frozenHost, request)
	})

	if err := s.wire.Withdraw(t.Context(), frozenHost, frozenIncarnation); err != nil {
		t.Fatalf("Withdraw: %v", err)
	}
	left := time.Now()

	// NO MESSAGE IS SENT, so what releases it is the refusal alone.
	awaitWithin(t, "the refused launch to give its capacity back", func() bool {
		q, err := s.alloc.Quiescence(t.Context())

		return err == nil && len(q.Outstanding) == 0
	})
	took := time.Since(left)
	t.Logf("released %s after its host left", took.Round(time.Millisecond))

	if took > 10*time.Second {
		t.Errorf("a launch nobody took held its capacity for %s", took)
	}
}

// notBeside is a returning host whose backend takes a while to end the runner it came back
// with, and says whether the host was taking work, or began a launch, while that runner was
// still there.
type notBeside struct {
	*gatedProvider

	leftover *provider.Instance
	serving  func() bool
	launched atomic.Int64
	early    atomic.Bool
}

func (n *notBeside) Launch(ctx context.Context, spec provider.Spec) (*provider.Instance, error) {
	if _, found, err := n.Find(ctx, n.leftover.Name); err != nil || found {
		n.early.Store(true)
	}
	n.launched.Add(1)

	return n.gatedProvider.Launch(ctx, spec)
}

func (n *notBeside) Destroy(ctx context.Context, id string) (provider.Teardown, error) {
	if id == n.leftover.ID {
		for began := time.Now(); time.Since(began) < 500*time.Millisecond; time.Sleep(10 * time.Millisecond) {
			if n.serving() {
				n.early.Store(true)
			}
		}
	}

	return n.gatedProvider.Destroy(ctx, id)
}

// A HOST THAT COMES BACK AFTER A FORCED RELEASE ENDS THE JOB IT WAS STILL RUNNING (#2624):
// the operator's word was wrong, and the capacity is no longer that job's. This is what the
// operator's page warns of.
func TestAForcedReleaseEndsTheJobItsHostComesBackWith(t *testing.T) {
	const request, next int64 = 6601, 6602

	for name, tc := range map[string]struct {
		// readopted is a job a restarted node took back before its host went, so its lease is
		// in custody and only that host can carry the release out.
		readopted bool
	}{
		"released in quarantine, at once":      {},
		"released in custody, by its own host": {readopted: true},
	} {
		t.Run(name, func(t *testing.T) {
			first, _, gate := simulatedStack(t, overTheWire)
			first.plane.mu.Lock()
			first.plane.tier = simulatedTier
			first.plane.mu.Unlock()
			// ITS RUN IS NOT ON RECORD HERE, which decides nothing about the job.
			first.plane.setREST(http.NotFound)
			stop := first.run(t)

			first.plane.queue(fakeactions.StatisticsJSON(1, 0),
				fakeactions.JobJSON("JobAvailable", request, "push", simulatedTier))
			awaitWithin(t, "billet to bid for the job", func() bool {
				return containsID(first.plane.acquiredIDs(), request)
			})
			first.plane.queue(fakeactions.StatisticsJSON(0, 1),
				fakeactions.JobJSON("JobAssigned", request, "push", simulatedTier))

			instance := first.awaitOneRunning(t)[0]
			leaseID, _ := provider.LeaseOf(instance)

			started := fakeactions.JobFields{RunnerID: 99, RunnerName: instance}
			first.plane.queue(fakeactions.StatisticsJSON(0, 1),
				started.Apply(fakeactions.JobJSON("JobStarted", request, "push", simulatedTier)))
			awaitWithin(t, "the job to be recorded as running", func() bool {
				job, err := first.alloc.Job(t.Context(), leaseID)

				return err == nil && job.StartedAt != ""
			})

			// REFUSED WHILE ITS CONTROLLER HOLDS THE LEASE, however long its host is silent.
			if _, err := first.alloc.ForceRelease(t.Context(), leaseID); !errors.Is(err, alloc.ErrBadTransition) {
				t.Fatalf("ForceRelease of a held job's lease = %v, want it refused", err)
			}

			// CONTROLLER AND HOST GO TOGETHER, and the host is away as the release is forced.
			stop()
			first.stopNode()
			first.closeDB()

			clock := &offsetClock{}
			held := alloc.PhaseCustody
			if !tc.readopted {
				clock.advance(time.Hour)
				held = alloc.PhaseQuarantine
			}

			s := newStackIn(t, first.dir, first.plane, overTheWire, withClock(clock.now),
				withReapInterval(50*time.Millisecond), withTiers(first.tiers),
				withBackend(config.ProviderSimulated, func(*testing.T, string) provider.Provider { return gate }),
				func(c *stackConfig) { c.noFirstNode = !tc.readopted })
			s.run(t)

			awaitWithin(t, "the running job's lease to be held as "+string(held), func() bool {
				lease, err := s.alloc.Lease(t.Context(), leaseID)

				return err == nil && lease.Phase == held
			})
			if tc.readopted {
				// THE SECOND SIGNAL, without which a stop waits for the job.
				s.hurryOnce.Do(func() { close(s.hurry) })
				s.stopNode()
			}

			if result, err := s.alloc.ForceRelease(t.Context(), leaseID); err != nil || result.Pending != tc.readopted {
				t.Fatalf("ForceRelease = %+v, %v, want pending %v", result, err, tc.readopted)
			}
			leftover, found, err := gate.Find(t.Context(), instance)
			if err != nil || !found || !leftover.Running {
				t.Fatalf("the job is not running as its host comes back: %+v, %v, %v", leftover, found, err)
			}

			// ANOTHER JOB WAITS FOR THAT ROOM as the host returns.
			s.plane.queue(fakeactions.StatisticsJSON(1, 1),
				fakeactions.JobJSON("JobAvailable", next, "push", simulatedTier))
			s.plane.queue(fakeactions.StatisticsJSON(0, 2),
				fakeactions.JobJSON("JobAssigned", next, "push", simulatedTier))

			back := &notBeside{
				gatedProvider: gate, leftover: leftover,
				serving: func() bool {
					return s.wire.WaitersForTest(s.node) > 0 || s.wire.InflightForTest(s.node) > 0
				},
			}
			startHost(t, s, s.node, back)

			awaitWithin(t, "the returning host to end the job it was running", func() bool {
				_, found, err := gate.Find(t.Context(), instance)

				return err == nil && !found
			})
			awaitWithin(t, "the ended job to be recorded as failed by the release", func() bool {
				job, err := s.alloc.Job(t.Context(), leaseID)

				return err == nil && job.Conclusion == string(alloc.PhaseFailed) &&
					job.FailureReason == alloc.ForceReleasedReason
			})
			awaitWithin(t, "the waiting job to be launched there", func() bool { return back.launched.Load() > 0 })

			// ITS ROOM WAS SOLD WHILE IT WAS AWAY, so its recovery ends the job before it takes work.
			// One in custody is given back by the host itself and ended by a sweep after (#2630).
			if !tc.readopted && back.early.Load() {
				t.Error("the host took work into the released job's room with that job still there")
			}

			// GITHUB'S RESULT FOR THE KILLED JOB COMES LAST, and once more. Its lease has ended, so
			// billet destroys by the request alone and asks every host when it knows no owner
			// (#2651); the next job has another request, so nothing of it is touched here.
			running := func() []string {
				instances, err := gate.List(t.Context())
				if err != nil {
					t.Fatalf("List: %v", err)
				}
				var names []string
				for _, inst := range instances {
					if inst.Running {
						names = append(names, inst.Name)
					}
				}

				return names
			}

			// THE NEXT JOB IS STARTED ON ITS MACHINE FIRST, which nothing may then retire as spare:
			// GitHub still counts the killed job, so there may be a second one.
			var beside string
			awaitWithin(t, "the waiting job's machine to run", func() bool {
				for _, name := range running() {
					if name != instance {
						beside = name
					}
				}

				return beside != ""
			})
			nextLease, _ := provider.LeaseOf(beside)
			began := fakeactions.JobFields{RunnerID: 99, RunnerName: beside}
			s.plane.queue(fakeactions.StatisticsJSON(0, 2),
				began.Apply(fakeactions.JobJSON("JobStarted", next, "push", simulatedTier)))
			awaitWithin(t, "the waiting job to be recorded as running", func() bool {
				job, err := s.alloc.Job(t.Context(), nextLease)

				return err == nil && job.StartedAt != ""
			})

			over := fakeactions.JobFields{RunnerID: 99, RunnerName: instance, Result: "failed"}
			for range 2 {
				acked := len(s.plane.ackedIDs())
				s.plane.queue(fakeactions.StatisticsJSON(0, 1),
					over.Apply(fakeactions.JobJSON("JobCompleted", request, "push", simulatedTier)))
				awaitWithin(t, "the killed job's completion to be acknowledged", func() bool {
					return len(s.plane.ackedIDs()) > acked
				})
			}

			awaitWithin(t, "the killed job's result to be recorded", func() bool {
				job, err := s.alloc.Job(t.Context(), leaseID)

				return err == nil && job.Result == "failed"
			})
			if job, err := s.alloc.Job(t.Context(), leaseID); err != nil ||
				job.Conclusion != string(alloc.PhaseFailed) || job.FailureReason != alloc.ForceReleasedReason {
				t.Errorf("after GitHub's result the job reads %+v, %v, want the forced release kept", job, err)
			}
			if after := running(); !slices.Contains(after, beside) {
				t.Errorf("after the killed job's completion %v run, want the next job's %s left alone", after, beside)
			}
		})
	}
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
