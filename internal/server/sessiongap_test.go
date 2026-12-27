package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/state"
)

const (
	gapSmall = "billet-2vcpu-gap"
	gapLarge = "billet-8vcpu-gap"
)

// gapWorld is a control plane's Server over a real ledger, with GitHub and the machines faked:
// what was started and stopped, and when.
type gapWorld struct {
	*fakeProvisioner

	a     *alloc.Allocator
	tiers []config.Tier
	began time.Time

	mu        sync.Mutex
	started   []gapEvent
	stopped   []gapEvent
	stuck     bool
	log       bytes.Buffer
	up        map[string]bool
	assigned  map[string]int
	fails     map[string]bool
	openAfter map[string]time.Duration
	launchFor time.Duration
	offline   bool
	busy      bool

	last    []ClosedSession
	lastErr error
	saved   [][]ClosedSession
}

// The inspector is found by assertion, so a fake missing half of it would ask GitHub nothing.
var _ RunnerInspector = (*gapWorld)(nil)

type gapEvent struct {
	tier  string
	lease string
	at    time.Duration
}

func newGapWorld(t *testing.T) *gapWorld {
	t.Helper()

	small, large := tier(gapSmall), tier(gapLarge)
	small.VCPU, large.VCPU = 2, 8

	w := &gapWorld{fakeProvisioner: &fakeProvisioner{}, tiers: []config.Tier{large, small}, began: time.Now(),
		assigned: map[string]int{}, fails: map[string]bool{}, up: map[string]bool{}, openAfter: map[string]time.Duration{}}
	w.newSession = func(label string) Session {
		time.Sleep(w.openAfter[label])

		return &fakeSession{longPoll: 50 * time.Second, stats: &Statistics{TotalAssignedJobs: w.assigned[label]}}
	}

	return w
}

func (w *gapWorld) LastClosed() ([]ClosedSession, error) { return w.last, w.lastErr }

func (w *gapWorld) SaveClosed(closed []ClosedSession) error {
	w.saved = append(w.saved, closed)
	w.last = closed

	return nil
}

// EnsureScaleSet answers a tier's one set, whichever start asks, as GitHub does.
func (w *gapWorld) EnsureScaleSet(_ context.Context, name, group string, _ []string) (*ScaleSet, error) {
	id := 1 + slices.IndexFunc(w.tiers, func(t config.Tier) bool { return t.Label == name })

	w.fakeProvisioner.mu.Lock()
	defer w.fakeProvisioner.mu.Unlock()

	if w.labels == nil {
		w.labels = map[int]string{}
	}
	w.labels[id] = name

	return &ScaleSet{ID: id, Name: name, Group: group}, nil
}

func (w *gapWorld) Launch(ctx context.Context, lease *alloc.Lease, job dispatch.Job) error {
	w.mu.Lock()
	w.started = append(w.started, gapEvent{tier: lease.Tier, lease: lease.ID, at: time.Since(w.began)})
	fails, takes := w.fails[lease.Tier], w.launchFor
	w.mu.Unlock()

	time.Sleep(takes)

	if fails {
		return errors.New("the machine would not start")
	}

	w.mu.Lock()
	w.up[provider.InstanceName(lease.ID)] = true
	w.mu.Unlock()

	return w.a.RegisterPoolRunner(ctx, alloc.PoolRunner{LeaseID: lease.ID, Tier: lease.Tier,
		LaunchRequestID: job.RequestID, RunnerName: provider.InstanceName(lease.ID)})
}

func (w *gapWorld) Destroy(context.Context, int64) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.stopped = append(w.stopped, gapEvent{at: time.Since(w.began)})

	if w.stuck {
		return errors.New("the machine is not proved gone")
	}

	return nil
}

func (w *gapWorld) InspectRunner(_ context.Context, name string, _ int64) (RunnerState, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	return RunnerState{Present: true, Online: w.up[name] && !w.offline}, nil
}

func (*gapWorld) WithdrawRunner(context.Context, int64) error { return nil }

func (w *gapWorld) RemoveRunner(_ context.Context, _ int64, name string) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.busy {
		return fmt.Errorf("remove %s: %w", name, ErrRunnerBusy)
	}

	return nil
}

// Write keeps the server's log.
func (w *gapWorld) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.log.Write(p)
}

func (w *gapWorld) said(line string) int {
	w.mu.Lock()
	defer w.mu.Unlock()

	return strings.Count(w.log.String(), line)
}

func (w *gapWorld) starts() []gapEvent {
	w.mu.Lock()
	defer w.mu.Unlock()

	return slices.Clone(w.started)
}

func (w *gapWorld) stops() []gapEvent {
	w.mu.Lock()
	defer w.mu.Unlock()

	return slices.Clone(w.stopped)
}

// charged reports whether the nth runner started still holds its room.
func (w *gapWorld) charged(t *testing.T, n int) bool {
	t.Helper()

	lease, err := w.a.Lease(t.Context(), w.starts()[n].lease)
	if errors.Is(err, alloc.ErrLeaseNotFound) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}

	return !lease.Phase.Terminal()
}

func (w *gapWorld) startedTiers() []string {
	var out []string
	for _, e := range w.starts() {
		out = append(out, e.tier)
	}

	return out
}

// closedAgo has the last stop's record hold both tiers' sessions as closed that long ago. The
// sets' ids are the order the server makes them in, which is the tiers'.
func (w *gapWorld) closedAgo(large, small time.Duration) {
	w.last = []ClosedSession{
		{Tier: gapLarge, ScaleSetID: 1, ClosedAt: w.began.Add(-large)},
		{Tier: gapSmall, ScaleSetID: 2, ClosedAt: w.began.Add(-small)},
	}
}

// steadyAllocator grants leases that outlive the test, since no node is here to renew one a
// restart left running.
func (w *gapWorld) steadyAllocator(t *testing.T) *alloc.Allocator {
	t.Helper()

	return newAllocator(t, alloc.Limits{MaxVCPU: 64, MaxMemory: 512 * config.GiB}, w.tiers,
		alloc.WithLeaseTTL(24*time.Hour))
}

// run starts the server and returns what stops and joins it.
func (w *gapWorld) run(t *testing.T, opts ...ControlPlaneOption) func() {
	t.Helper()

	if w.a == nil {
		w.a = newAllocator(t, alloc.Limits{MaxVCPU: 64, MaxMemory: 512 * config.GiB}, w.tiers)
	}

	ctx, cancel := context.WithCancel(t.Context())
	s := New(w.a, w, w.tiers, "owner", slog.New(slog.NewTextHandler(w, nil)), append([]ControlPlaneOption{WithNodeRunner(w), WithStopHandoff(),
		WithSessionGapRecovery(w)}, opts...)...)
	done := make(chan error, 1)

	go func() { done <- s.Run(ctx) }()

	stop := sync.OnceFunc(func() {
		cancel()

		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
	t.Cleanup(stop)

	return stop
}

func passes(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// AFTER A GAP NOT PROVED SHORT, ONE RUNNER A TARGET: on its smallest tier, once nothing has
// happened there for ten seconds, kept a minute from when GitHub says it is online, then
// retired, and none after it.
func TestALongGapStartsOneRunnerAndRetiresIt(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.launchFor = 20 * time.Second
		w.run(t)

		passes(gapQuiet - time.Second)

		if got := w.starts(); len(got) != 0 {
			t.Fatalf("started %v before the target was quiet for %s", got, gapQuiet)
		}

		passes(2 * time.Second)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapSmall}) {
			t.Fatalf("started %v, want one runner on the smallest tier", got)
		}

		// Its launch, then nearly its minute: GitHub is asked at most gapInspectEvery after it.
		passes(20*time.Second + gapRunnerListens - 2*time.Second)

		if got := w.stops(); len(got) != 0 {
			t.Fatalf("the runner was retired at %v, inside its minute", got)
		}

		passes(4*time.Second + gapInspectEvery)

		if got := w.stops(); len(got) != 1 {
			t.Fatalf("%d runners were retired after its minute, want the one started", len(got))
		}

		passes(time.Hour)

		if got := w.starts(); len(got) != 1 {
			t.Errorf("started %v in the hour after, want nothing more", got)
		}
	})
}

// ONLY A GAP PROVED UNDER 45 SECONDS, FROM THE FIRST SESSION CLOSED TO THE LAST ONE OPEN, STARTS
// NOTHING. Anything not proved is long.
func TestOnlyAProvedShortGapStartsNothing(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		set  func(w *gapWorld)
		want int
	}{
		"just under the bound": {set: func(w *gapWorld) {
			w.closedAgo(sessionGapProved-time.Second, time.Second)
		}},
		"at the bound": {want: 1, set: func(w *gapWorld) { w.closedAgo(sessionGapProved, time.Second) }},
		"each tier short and the target's gap long": {want: 1, set: func(w *gapWorld) {
			w.closedAgo(30*time.Second, 0)
			w.openAfter[gapSmall] = 30 * time.Second
		}},
		"a clock that went back": {want: 1, set: func(w *gapWorld) { w.closedAgo(-time.Second, time.Second) }},
		"one tier not recorded": {want: 1, set: func(w *gapWorld) {
			w.closedAgo(time.Second, time.Second)
			w.last = w.last[:1]
		}},
		"another scale set's record": {want: 1, set: func(w *gapWorld) {
			w.closedAgo(time.Second, time.Second)
			w.last[1].ScaleSetID = 77
		}},
		"a record that cannot be read": {want: 1, set: func(w *gapWorld) {
			w.closedAgo(time.Second, time.Second)
			w.lastErr = errors.New("disk")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				w := newGapWorld(t)
				c.set(w)
				w.run(t)
				passes(10 * time.Minute)

				if got := w.starts(); len(got) != c.want {
					t.Errorf("started %v, want %d", got, c.want)
				}
			})
		})
	}
}

// A RUNNER STARTED FOR A JOB IS THE RECOVERY: no second one is started for it.
func TestARunnerStartedForAJobIsTheRecovery(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.assigned[gapLarge] = 1
		// Longer than the quiet a target waits for, so a launch under way is what holds it.
		w.launchFor = 3 * gapQuiet
		w.run(t)
		passes(10 * time.Minute)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapLarge}) {
			t.Errorf("started %v, want only the assigned job's runner", got)
		}
		if got := w.stops(); len(got) != 0 {
			t.Errorf("retired %v, with its job still assigned", got)
		}
	})
}

// A RUNNER STARTED BEFORE THE LAST SESSION OPENED is not taken for the one that tier's jobs need.
func TestARunnerStartedBeforeTheLastSessionIsNotTheRecovery(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.assigned[gapLarge] = 1
		w.openAfter[gapSmall] = 80 * time.Second
		w.run(t)
		passes(10 * time.Minute)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapLarge, gapSmall}) {
			t.Errorf("started %v, want the job's and then the recovery's", got)
		}
	})
}

// A RUNNER THAT TOOK A JOB IS KEPT: GitHub refuses its removal, and nothing stops it.
func TestARecoveryRunnerThatTookAJobIsKept(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.busy = true
		w.run(t)
		passes(10 * time.Minute)

		if got := w.starts(); len(got) != 1 {
			t.Fatalf("started %v, want one", got)
		}
		if got := w.stops(); len(got) != 0 {
			t.Errorf("a runner GitHub says is busy was stopped at %v", got)
		}
	})
}

// A TIER WITH NO ROOM IS PASSED OVER, and so is one whose machine would not start.
func TestTheRecoveryGoesToTheNextTier(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		set  func(w *gapWorld)
		want []string
	}{
		"no room": {set: func(w *gapWorld) { w.tiers[1].Node = "a-host-that-is-gone" }, want: []string{gapLarge}},
		"a launch that failed": {set: func(w *gapWorld) { w.fails[gapSmall] = true },
			want: []string{gapSmall, gapLarge}},
		"rented and smaller": {set: func(w *gapWorld) { w.tiers[1].Provider = config.ProviderEC2 },
			want: []string{gapLarge}},
		"may be rented and smaller": {set: func(w *gapWorld) {
			w.tiers[1].Provider = ""
			w.tiers[1].Providers = []config.ProviderKind{config.ProviderFirecracker, config.ProviderEC2}
			w.tiers[1].Launch = map[config.ProviderKind]config.TierLaunch{
				config.ProviderFirecracker: {Image: "ubuntu-2404-x64"}, config.ProviderEC2: {Image: "ami-1"}}
		}, want: []string{gapLarge}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				w := newGapWorld(t)
				c.set(w)
				w.run(t)
				passes(10 * time.Minute)

				if got := w.startedTiers(); !slices.Equal(got, c.want) {
					t.Errorf("started %v, want %v", got, c.want)
				}
			})
		})
	}
}

// A SEALED DEPLOYMENT, A DRY RUN AND A TARGET THIS DEPLOYMENT NEVER SERVED start none.
func TestTheRecoveryStartsNothingWhereNoneIsWanted(t *testing.T) {
	t.Parallel()

	t.Run("sealed", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			w := newGapWorld(t)
			db := openState(t)

			a, err := alloc.New(db, alloc.Limits{MaxVCPU: 64, MaxMemory: 512 * config.GiB}, w.tiers)
			if err != nil {
				t.Fatal(err)
			}
			registerDefaultHosts(t, a)
			w.a = a
			if _, err := db.Seal(t.Context(), state.SealRequest{
				Provenance: state.ProvenanceOperator, Reason: "draining", Actor: "ops",
			}); err != nil {
				t.Fatal(err)
			}
			w.run(t)
			passes(10 * time.Minute)

			if got := w.starts(); len(got) != 0 {
				t.Errorf("a sealed deployment started %v", got)
			}
		})
	})

	t.Run("dry run", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			w := newGapWorld(t)
			w.run(t, AdvertiseNothing())
			passes(10 * time.Minute)

			if got := w.starts(); len(got) != 0 {
				t.Errorf("a dry run started %v", got)
			}
		})
	})

	t.Run("a new deployment, then its restart", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			w := newGapWorld(t)
			target := Target{Config: config.GitHubTarget{Name: "acme", Org: "acme"}, Provisioner: w}
			opts := []ControlPlaneOption{WithTargets(target), WithCompletionLedger(openState(t))}

			stop := w.run(t, opts...)
			passes(10 * time.Minute)

			if got := w.starts(); len(got) != 0 {
				t.Errorf("a deployment's first start started %v", got)
			}

			stop()
			w.last = nil
			w.run(t, opts...)
			passes(10 * time.Minute)

			if got := w.starts(); len(got) != 1 {
				t.Errorf("its restart with no short gap proved started %v, want one", got)
			}
		})
	})
}

// EACH TARGET HAS ITS OWN, since a runner of one releases nothing of another's.
func TestEachTargetIsRecovered(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.tiers[0].Target, w.tiers[1].Target = "one", "two"
		w.run(t, WithTargets(
			Target{Config: config.GitHubTarget{Name: "one", Org: "one"}, Provisioner: w},
			Target{Config: config.GitHubTarget{Name: "two", Org: "two"}, Provisioner: w}))
		passes(10 * time.Minute)

		got := w.startedTiers()
		slices.Sort(got)

		if !slices.Equal(got, []string{gapSmall, gapLarge}) {
			t.Errorf("started %v, want one on each target", got)
		}
	})
}

// A RUNNER GITHUB NEVER SEES ONLINE does not hold its place for ever.
func TestARecoveryRunnerNeverOnlineIsGivenUp(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.offline = true
		w.run(t)
		passes(gapQuiet + gapRunnerPatience - time.Second)

		if got := w.stops(); len(got) != 0 {
			t.Fatalf("retired at %v, before %s", got, gapRunnerPatience)
		}

		passes(time.Hour)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapSmall, gapLarge}) {
			t.Errorf("started %v, want each tier tried once", got)
		}
		if got := w.stops(); len(got) != 2 {
			t.Errorf("%d were retired, want both", len(got))
		}
	})
}

// A TARGET WITH NO ROOM IS ASKED AGAIN, not given up on: said once, and answered once a job's end
// makes room.
func TestAFullTargetIsAskedAgain(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.a = newAllocator(t, alloc.Limits{MaxVCPU: 8, MaxMemory: 512 * config.GiB}, w.tiers)
		full := poolLeaseForTier(t, w.a, gapLarge)
		w.run(t)

		for range 20 {
			passes(30 * time.Second)

			if err := w.a.Heartbeat(t.Context(), full.ID, full.Epoch); err != nil {
				t.Fatal(err)
			}
		}

		if got := w.starts(); len(got) != 0 {
			t.Fatalf("a full target started %v", got)
		}
		if n := w.said("no tier has room now"); n != 1 {
			t.Errorf("said %d times that it had no room, want once", n)
		}

		if err := w.a.Release(t.Context(), full.ID, full.Epoch, alloc.PhaseDone); err != nil {
			t.Fatal(err)
		}

		passes(2 * gapRetryEvery)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapSmall}) {
			t.Errorf("started %v once there was room, want the recovery's runner", got)
		}
	})
}

// A JOB'S TIER WAITING FOR ROOM IS NOT ROBBED OF IT: the runner that would fit beside what is
// running, and keep the job's from fitting, is not bought.
func TestTheRecoveryTakesNoWaitingJobsRoom(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.a = newAllocator(t, alloc.Limits{MaxVCPU: 9, MaxMemory: 512 * config.GiB}, w.tiers)
		w.assigned[gapLarge] = 1
		running := poolLeaseForTier(t, w.a, gapSmall)
		w.run(t)

		for range 6 {
			passes(20 * time.Second)

			if err := w.a.Heartbeat(t.Context(), running.ID, running.Epoch); err != nil {
				t.Fatal(err)
			}
		}

		if got := w.starts(); len(got) != 0 {
			t.Fatalf("started %v with a job waiting for that room", got)
		}

		if err := w.a.Release(t.Context(), running.ID, running.Epoch, alloc.PhaseDone); err != nil {
			t.Fatal(err)
		}

		passes(5 * time.Minute)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapLarge}) {
			t.Errorf("started %v, want the waiting job's runner alone", got)
		}
	})
}

// A TRY THAT CAME TO NOTHING GIVES ITS ROOM BACK ONLY ONCE ITS MACHINE IS PROVED GONE, and the
// next tier's does not wait for that.
func TestAFailedTryHoldsItsRoomUntilItsMachineIsGone(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.a = w.steadyAllocator(t)
		w.offline, w.stuck = true, true
		w.run(t)
		passes(gapQuiet + gapRunnerPatience + time.Minute)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapSmall, gapLarge}) {
			t.Fatalf("started %v, want the next tier tried while the first's machine is not proved gone", got)
		}
		if !w.charged(t, 0) {
			t.Fatal("a machine not proved gone gave its room back")
		}

		w.mu.Lock()
		w.stuck = false
		w.mu.Unlock()
		passes(30 * time.Minute)

		for n, started := range w.starts() {
			if w.charged(t, n) {
				t.Errorf("%s still holds its room once its machine was gone", started.tier)
			}
		}
	})
}

// EVERY TIER TRIED AND FAILED IS SAID ONCE, with what to do.
func TestARecoveryThatFailedEverywhereSaysWhatToDo(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.fails[gapSmall], w.fails[gapLarge] = true, true
		w.run(t)
		passes(time.Hour)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapSmall, gapLarge}) {
			t.Errorf("started %v, want each tier tried once", got)
		}
		if n := w.said("queue any one job in the organization to release them"); n != 1 {
			t.Errorf("said what to do %d times, want once", n)
		}
	})
}

// A RESTART IN THE MIDDLE GOES ON WITH THE SAME RECOVERY.
func TestARestartInTheMiddleOfARecovery(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		// before is how long the first control plane ran, and online whether its runner was.
		before  time.Duration
		offline bool
		away    time.Duration
		killed  bool
		// want is how many runners the two started together.
		want int
	}{
		"before a runner was started":            {before: gapQuiet / 2, away: time.Second, want: 1},
		"its runner not online yet":              {before: 2 * gapQuiet, offline: true, away: time.Second, want: 1},
		"its runner online":                      {before: 2 * gapQuiet, away: time.Second, want: 1},
		"away long enough to be a gap anew":      {before: 2 * gapQuiet, away: time.Minute, want: 2},
		"no record of the stop, as after a kill": {before: 2 * gapQuiet, away: time.Second, killed: true, want: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				w := newGapWorld(t)
				w.a = w.steadyAllocator(t)
				w.offline = c.offline
				stop := w.run(t)
				passes(c.before)
				stop()

				if c.killed {
					w.last = nil
				}

				passes(c.away)

				stop = w.run(t)
				passes(30 * time.Second)

				w.mu.Lock()
				w.offline = false
				w.mu.Unlock()

				if stopped := len(w.stops()); c.offline && stopped != 0 {
					t.Errorf("the recovery's runner was retired before its minute")
				}

				passes(10 * time.Minute)

				if got := w.starts(); len(got) != c.want {
					t.Errorf("started %v, want %d", got, c.want)
				}
				if got := w.stops(); len(got) != c.want {
					t.Errorf("%d retired, want every one of the %d", len(got), c.want)
				}

				stop()

				for _, closed := range w.last {
					if closed.Owed || closed.Runner != "" {
						t.Errorf("a stop after the answer recorded %+v", closed)
					}
				}
			})
		})
	}
}

// A PLANNED STOP RECORDS WHAT IT PROVED CLOSED, dated before the close was asked for.
func TestAPlannedStopRecordsItsCloses(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		opened := w.newSession
		w.newSession = func(label string) Session {
			session, ok := opened(label).(*fakeSession)
			if !ok {
				t.Error("not a fake session")
			}
			session.onClose = func(context.Context) error {
				time.Sleep(2 * time.Second)

				return nil
			}

			return session
		}

		stop := w.run(t)
		passes(10 * time.Minute)

		stopped := time.Now()
		stop()

		if len(w.saved) != 1 || len(w.saved[0]) != 2 {
			t.Fatalf("recorded %v, want both tiers once", w.saved)
		}

		for _, c := range w.saved[0] {
			if c.ScaleSetID == 0 || !c.ClosedAt.Equal(stopped) {
				t.Errorf("recorded %+v, want its set and %v", c, stopped)
			}
		}
	})
}

// A CLOSE THAT FAILED IS NOT ONE.
func TestAFailedCloseIsNotRecorded(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.newSession = func(label string) Session {
			return &fakeSession{longPoll: 50 * time.Second, stats: &Statistics{},
				onClose: func(context.Context) error {
					if label == gapSmall {
						return errors.New("github: 502")
					}

					return nil
				}}
		}
		stop := w.run(t)
		passes(10 * time.Minute)
		stop()

		if len(w.saved) != 1 || len(w.saved[0]) != 1 || w.saved[0][0].Tier != gapLarge {
			t.Errorf("recorded %v, want only %s", w.saved, gapLarge)
		}
	})
}
