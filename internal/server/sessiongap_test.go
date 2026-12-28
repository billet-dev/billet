package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

const (
	gapSmall = "billet-2vcpu-gap"
	// SORTS BEFORE THE SMALL ONE, so a label can never stand in for a size.
	gapLarge = "billet-16vcpu-gap"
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
	proved    map[string]bool
	assigned  map[string]int
	fails     map[string]error
	openAfter map[string]time.Duration
	launchFor time.Duration
	offline   bool
	busy      bool
	refused   int
	// unwithdrawn is how many removals GitHub has yet to fail.
	unwithdrawn int
	// leases is each launch by its request, news a tier's next count of assigned jobs, and inspect,
	// when set, what GitHub says of a runner whose machine is up.
	leases  map[int64]gapEvent
	news    map[string]chan int
	inspect func() (RunnerState, error)

	last    []ClosedSession
	lastErr error
	saved   [][]ClosedSession
}

// The inspector is found by assertion, so a fake missing half of it would ask GitHub nothing.
var _ RunnerInspector = (*gapWorld)(nil)

const (
	namedByGitHub = "named-by-github-"
	gapRunnerID   = 7
)

type gapEvent struct {
	tier  string
	lease string
	at    time.Duration
	// gone is that a stop came after one that had already proved the machine gone.
	gone bool
}

func newGapWorld(t *testing.T) *gapWorld {
	t.Helper()

	small, large := tier(gapSmall), tier(gapLarge)
	small.VCPU, large.VCPU = 2, 16

	w := &gapWorld{fakeProvisioner: &fakeProvisioner{}, tiers: []config.Tier{large, small}, began: time.Now(),
		assigned: map[string]int{}, fails: map[string]error{}, leases: map[int64]gapEvent{}, news: map[string]chan int{}, up: map[string]bool{}, openAfter: map[string]time.Duration{}}
	w.newSession = func(label string) Session {
		time.Sleep(w.openAfter[label])

		session := &fakeSession{longPoll: 50 * time.Second, stats: &Statistics{TotalAssignedJobs: w.assigned[label]}}

		if news := w.news[label]; news != nil {
			id := int64(0)
			session.onGet = func() (*Message, error) {
				id++

				select {
				case n := <-news:
					return &Message{MessageID: id, Statistics: &Statistics{TotalAssignedJobs: n}}, nil
				case <-time.After(session.longPoll):
					return nil, ErrNoMessage
				}
			}
		}

		return session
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
	event := gapEvent{tier: lease.Tier, lease: lease.ID, at: time.Since(w.began)}
	w.started = append(w.started, event)
	w.leases[job.RequestID] = event
	fails, takes := w.fails[lease.Tier], w.launchFor
	w.mu.Unlock()

	time.Sleep(takes)

	if fails != nil {
		return fails
	}

	w.mu.Lock()
	w.up[namedByGitHub+lease.ID] = true
	w.mu.Unlock()

	return w.a.RegisterPoolRunner(ctx, alloc.PoolRunner{LeaseID: lease.ID, Tier: lease.Tier,
		LaunchRequestID: job.RequestID, RunnerName: namedByGitHub + lease.ID, RunnerID: gapRunnerID})
}

func (w *gapWorld) Destroy(_ context.Context, request int64) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	event := w.leases[request]
	event.at, event.gone = time.Since(w.began), w.proved[event.lease]
	w.stopped = append(w.stopped, event)

	if w.stuck {
		return errors.New("the machine is not proved gone")
	}

	if w.proved == nil {
		w.proved = map[string]bool{}
	}
	w.proved[event.lease] = true

	delete(w.up, namedByGitHub+event.lease)

	return nil
}

// InspectRunner knows a runner by the name and id GitHub gave it, and by no other.
func (w *gapWorld) InspectRunner(_ context.Context, name string, id int64) (RunnerState, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if id != gapRunnerID {
		return RunnerState{}, nil
	}

	if w.up[name] && w.inspect != nil {
		return w.inspect()
	}

	return RunnerState{Present: w.up[name], Online: w.up[name] && !w.offline}, nil
}

func (*gapWorld) WithdrawRunner(context.Context, int64) error { return nil }

func (w *gapWorld) RemoveRunner(_ context.Context, id int64, name string) (int64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.busy {
		w.refused++

		return 0, fmt.Errorf("remove %s: %w", name, ErrRunnerBusy)
	}
	if w.unwithdrawn > 0 {
		w.unwithdrawn--

		return 0, errors.New("HTTP 502")
	}

	return id, nil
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

var errNoMachine = errors.New("the machine would not start")

// rents makes the nth tier one only a rented machine can run, and mayRent one that may also.
func (w *gapWorld) rents(n int) { w.tiers[n].Provider = config.ProviderEC2 }

func (w *gapWorld) mayRent(n int) {
	w.tiers[n].Provider = ""
	w.tiers[n].Providers = []config.ProviderKind{config.ProviderFirecracker, config.ProviderEC2}
	w.tiers[n].Launch = map[config.ProviderKind]config.TierLaunch{
		config.ProviderFirecracker: {Image: "ubuntu-2404-x64"}, config.ProviderEC2: {Image: "ami-1"}}
}

// rentable registers a node that buys machines for any tier here, so that none is passed over for
// want of one.
func rentable(t *testing.T, a *alloc.Allocator) {
	t.Helper()

	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{Name: "cloud", Provider: config.ProviderEC2,
		VCPU: 64, Memory: 256 * config.GiB, EC2Shapes: []config.EC2InstanceType{
			{Type: "small", VCPU: 2, Memory: 8 * config.GiB}, {Type: "large", VCPU: 16, Memory: 32 * config.GiB},
		}}); err != nil {
		t.Fatal(err)
	}
}

// end is a job of a lease ending: its machine gone and its room back.
func (w *gapWorld) end(t *testing.T, leaseID string) {
	t.Helper()

	lease, err := w.a.Lease(t.Context(), leaseID)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.a.Release(t.Context(), leaseID, lease.Epoch, alloc.PhaseDone); err != nil {
		t.Fatal(err)
	}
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

// stoppedOnce holds the runners stopped to want, each once.
func (w *gapWorld) stoppedOnce(t *testing.T, want ...gapEvent) {
	t.Helper()

	// ONE MORE STOP OF A MACHINE ALREADY PROVED GONE IS THE HEARTBEAT'S, until #2688 ends it: a
	// pass between a retired runner's release and the listener letting go of it takes the lease for
	// lost, and has it destroyed again. Never of one not proved gone, and never a third.
	var got, wanted []string
	again := map[string]bool{}
	for _, e := range w.stops() {
		if e.gone && !again[e.lease] {
			again[e.lease] = true

			continue
		}
		got = append(got, e.lease)
	}
	for _, e := range want {
		wanted = append(wanted, e.lease)
	}

	slices.Sort(got)
	slices.Sort(wanted)

	if !slices.Equal(got, wanted) {
		t.Errorf("stopped %v, want %v, each once", got, wanted)
	}

	// AND ITS ROOM GIVEN BACK.
	for _, lease := range wanted {
		if held, err := w.a.Lease(t.Context(), lease); err == nil && !held.Phase.Terminal() || err != nil && !errors.Is(err, alloc.ErrLeaseNotFound) {
			t.Errorf("the lease of %s answers %+v, %v, want it ended", lease, held, err)
		}
	}
}

// publishesNoDemand holds both tiers to a published count of no work waiting: what a drain, the
// order and the scaler of rented hosts read. A count not published is not one of none.
func (w *gapWorld) publishesNoDemand(t *testing.T) {
	t.Helper()

	w.publishesNone(t, gapSmall, gapLarge)
}

func (w *gapWorld) publishesNone(t *testing.T, labels ...string) {
	t.Helper()

	reports, err := w.a.CapacityReports(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	for _, label := range labels {
		got := reports[label].Listener
		if got.Unstarted == nil || *got.Unstarted != 0 || got.Waiting != 0 || got.WaitingSince != "" || got.HostShortage {
			t.Errorf("%s publishes demand nobody has: %+v", label, got)
		}
	}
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

// owesNothing holds the last stop to a record of both sessions closed and nothing left to answer.
func (w *gapWorld) owesNothing(t *testing.T) {
	t.Helper()

	got := map[string]ClosedSession{}
	for _, c := range w.last {
		c.ClosedAt = time.Time{}
		got[c.Tier] = c
	}

	want := map[string]ClosedSession{gapLarge: {Tier: gapLarge, ScaleSetID: 1}, gapSmall: {Tier: gapSmall, ScaleSetID: 2}}
	if len(w.last) != 2 || !reflect.DeepEqual(got, want) {
		t.Errorf("the stop recorded %+v, want both sessions and nothing owed", w.last)
	}
}

// run starts the server and returns what stops and joins it.
func (w *gapWorld) run(t *testing.T, opts ...ControlPlaneOption) func() {
	t.Helper()

	if w.a == nil {
		w.a = newAllocator(t, alloc.Limits{MaxVCPU: 64, MaxMemory: 512 * config.GiB}, w.tiers)
		rentable(t, w.a)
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
		w.publishesNoDemand(t)

		passes(4*time.Second + gapInspectEvery)

		w.stoppedOnce(t, w.starts()...)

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

// NOR IS A JOB'S RUNNER THAT NEVER LISTENS, whose launch said only that its machine ran.
func TestAJobsRunnerNeverOnlineIsNotTheRecovery(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.assigned[gapLarge], w.offline = 1, true
		w.run(t)
		passes(5*time.Minute - time.Second)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapLarge}) {
			t.Fatalf("started %v, want the job's alone while its runner may still listen", got)
		}

		passes(10 * time.Second)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapLarge, gapSmall}) {
			t.Errorf("started %v, want the recovery's once the job's runner was not seen to", got)
		}
	})
}

// A RUNNER STARTED BEFORE THE LAST SESSION OPENED is not taken for the one that tier's jobs need,
// whether it was online by then, came online after, or was still being launched.
func TestARunnerStartedBeforeTheLastSessionIsNotTheRecovery(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		launchFor time.Duration
		offline   bool
	}{"online": {}, "online after": {offline: true}, "launched after": {launchFor: 100 * time.Second}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				w := newGapWorld(t)
				w.assigned[gapLarge] = 1
				w.openAfter[gapSmall] = 80 * time.Second
				w.launchFor, w.offline = c.launchFor, c.offline
				w.run(t)
				passes(82 * time.Second)

				w.mu.Lock()
				w.offline = false
				w.mu.Unlock()
				passes(10 * time.Minute)

				if got := w.startedTiers(); !slices.Equal(got, []string{gapLarge, gapSmall}) {
					t.Errorf("started %v, want the job's and then the recovery's", got)
				}
			})
		})
	}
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
		if got := w.stops(); len(got) != 0 || !w.charged(t, 0) {
			t.Errorf("a runner GitHub says is busy was stopped at %v, or lost its room", got)
		}
		if w.refused == 0 {
			t.Error("its removal was never asked for, so nothing was refused")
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
		"a launch that failed": {set: func(w *gapWorld) { w.fails[gapSmall] = errNoMachine },
			want: []string{gapSmall, gapLarge}},
		"rented and smaller":        {set: func(w *gapWorld) { w.rents(1) }, want: []string{gapLarge}},
		"may be rented and smaller": {set: func(w *gapWorld) { w.mayRent(1) }, want: []string{gapLarge}},
		"rented and smaller than one that may be": {set: func(w *gapWorld) {
			w.rents(1)
			w.mayRent(0)
		}, want: []string{gapLarge}},
		"all rented": {set: func(w *gapWorld) {
			w.rents(0)
			w.rents(1)
		}, want: []string{gapSmall}},
		"the same size with less memory": {set: func(w *gapWorld) {
			w.tiers[0].VCPU, w.tiers[0].Memory = 2, 8*config.GiB
		}, want: []string{gapSmall}},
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
			sealed, err := db.Seal(t.Context(), state.SealRequest{
				Provenance: state.ProvenanceOperator, Reason: "draining", Actor: "ops",
			})
			if err != nil {
				t.Fatal(err)
			}
			w.run(t)
			passes(30 * time.Minute)

			if got := w.starts(); len(got) != 0 {
				t.Errorf("a sealed deployment started %v", got)
			}
			if n := w.said("not escrowing"); n != 0 {
				t.Errorf("said %d times that a seal refused a purchase nobody needs", n)
			}
			if n := w.said("waits for it in the ordinary order"); n != 0 {
				t.Errorf("a sealed deployment queued for room %d times", n)
			}

			if _, err := db.Resume(t.Context(), state.ResumeRequest{
				Expect: sealed.Generation, Clears: state.ProvenanceOperator, Actor: "ops",
			}); err != nil {
				t.Fatal(err)
			}
			passes(2 * gapRetryEvery)

			if got := w.startedTiers(); !slices.Equal(got, []string{gapSmall}) {
				t.Errorf("started %v once it admits work again, want the recovery's runner", got)
			}
		})
	})

	t.Run("dry run", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			w := newGapWorld(t)
			stop := w.run(t, AdvertiseNothing())
			passes(10 * time.Minute)

			if got := w.starts(); len(got) != 0 {
				t.Errorf("a dry run started %v", got)
			}
			if n := w.said("jobs of this target may be waiting"); n != 0 {
				t.Errorf("a dry run spoke of a recovery %d times", n)
			}

			stop()

			if len(w.saved) != 0 {
				t.Errorf("a dry run recorded %v", w.saved)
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
			w.owesNothing(t)

			// SPELLED ANOTHER WAY IN ITS CONFIGURATION, as GitHub does not tell apart.
			respelled := Target{Config: config.GitHubTarget{Name: "acme", Org: "Acme"}, Provisioner: w}

			w.last = nil
			w.run(t, WithTargets(respelled), opts[1])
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

		if !slices.Equal(got, []string{gapLarge, gapSmall}) {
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
		w.stoppedOnce(t, w.starts()...)
	})
}

// A TARGET WITH NO ROOM IS ASKED AGAIN, not given up on: said once, and answered once a job's end
// makes room.
func TestAFullTargetIsAskedAgain(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.a = newAllocator(t, alloc.Limits{MaxVCPU: 16, MaxMemory: 512 * config.GiB}, w.tiers)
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
		if n := w.said("no tier has room to spare now"); n != 1 {
			t.Errorf("said %d times that it had no room, want once", n)
		}
		w.publishesNoDemand(t)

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
		w.a = newAllocator(t, alloc.Limits{MaxVCPU: 17, MaxMemory: 512 * config.GiB}, w.tiers)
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

// EVERY TIER TRIED AND FAILED IS SAID ONCE, with what to do, and at once: a tier with no session
// has none to be tried on.
func TestARecoveryThatFailedEverywhereSaysWhatToDo(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		smallOpens time.Duration
		want       []string
	}{
		"both with sessions": {want: []string{gapSmall, gapLarge}},
		"one with none yet":  {smallOpens: 3 * time.Hour, want: []string{gapLarge}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				w := newGapWorld(t)
				w.fails[gapSmall], w.fails[gapLarge] = errNoMachine, errNoMachine
				w.openAfter[gapSmall] = c.smallOpens
				w.run(t)
				passes(gapOpenPatience + time.Minute)

				for _, when := range []string{"at once", "an hour later"} {
					if got := w.startedTiers(); !slices.Equal(got, c.want) {
						t.Errorf("%s: started %v, want each tier with a session tried once", when, got)
					}
					if n := w.said("queue any one job in the organization to release them"); n != 1 {
						t.Errorf("%s: said what to do %d times, want once", when, n)
					}

					passes(time.Hour)
				}
			})
		})
	}
}

// SO IS ONE THAT FAILED WHERE NO HOST COULD TAKE THE REST, which are never tried.
func TestATierThatCanNeverBeTriedDoesNotHideAFailure(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		gone []int
		want []string
		said int
	}{
		"one of two":              {gone: []int{0}, want: []string{gapSmall}, said: 1},
		"both, so none was tried": {gone: []int{0, 1}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				w := newGapWorld(t)
				w.fails[gapSmall] = errNoMachine
				for _, n := range c.gone {
					w.tiers[n].Node = "a-host-that-is-gone"
				}
				w.run(t)
				passes(gapGivesWay)

				if n := w.said("nothing to release them"); n != 0 {
					t.Errorf("gave up %d times while a host might yet come back", n)
				}

				passes(time.Hour)

				if got := w.startedTiers(); !slices.Equal(got, c.want) {
					t.Errorf("started %v, want %v", got, c.want)
				}
				if n := w.said("nothing to release them"); n != c.said {
					t.Errorf("said %d times that a runner failed and nothing will release the jobs, want %d", n, c.said)
				}
			})
		})
	}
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
		// booting is how long a machine takes to start, and never whether none is ever online.
		booting time.Duration
		never   bool
		// inGap is a runner that comes online between the two.
		inGap bool
		// gone is a runner no longer registered when the second one looks, and unread one GitHub
		// answers nothing about for the second one's first twenty seconds.
		gone, unread bool
		// want is how many runners the two started together.
		want int
	}{
		"before a runner was started": {before: gapQuiet / 2, away: time.Second, want: 1},
		"its runner not online yet":   {before: 2 * gapQuiet, offline: true, away: time.Second, want: 1},
		"its runner online while none was open": {before: 2 * gapQuiet, offline: true, inGap: true,
			away: time.Second, want: 2},
		"its runner gone when it looks": {before: 2 * gapQuiet, offline: true, gone: true,
			away: time.Second, want: 2},
		"its runner offline once read": {before: 2 * gapQuiet, offline: true, unread: true,
			away: time.Second, want: 1},
		"its runner still booting": {before: gapQuiet + 5*time.Second, booting: 20 * time.Second, away: time.Second,
			offline: true, want: 1},
		"its runner never online":                {before: 2 * gapQuiet, offline: true, never: true, away: time.Second, want: 2},
		"its runner not online, and a gap anew":  {before: 2 * gapQuiet, offline: true, away: time.Minute, want: 2},
		"its runner online":                      {before: 2 * gapQuiet, away: time.Second, want: 1},
		"away long enough to be a gap anew":      {before: 2 * gapQuiet, away: time.Minute, want: 2},
		"no record of the stop, as after a kill": {before: 2 * gapQuiet, away: time.Second, killed: true, want: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				w := newGapWorld(t)
				w.a = w.steadyAllocator(t)
				w.offline, w.launchFor = c.offline, c.booting
				stop := w.run(t)
				passes(c.before)
				stop()

				if c.killed {
					w.last = nil
				}

				w.mu.Lock()
				w.offline = c.offline && !c.inGap
				if c.gone {
					clear(w.up)
				}
				w.mu.Unlock()
				passes(c.away)

				if c.unread {
					w.mu.Lock()
					w.inspect = func() (RunnerState, error) { return RunnerState{}, errors.New("github: 502") }
					w.mu.Unlock()
				}

				stop = w.run(t)
				passes(20 * time.Second)

				w.mu.Lock()
				w.inspect = nil
				w.mu.Unlock()
				passes(10 * time.Second)

				w.mu.Lock()
				w.offline = c.never
				w.mu.Unlock()

				if stopped := len(w.stops()); c.offline && !c.inGap && !c.gone && c.away < sessionGapProved && stopped != 0 {
					t.Errorf("the recovery's runner was retired before its minute")
				}

				passes(30 * time.Minute)

				if got := w.starts(); len(got) != c.want {
					t.Errorf("started %v, want %d", got, c.want)
				}
				w.stoppedOnce(t, w.starts()...)

				// ONE NOT COUNTED LEAVES ITS TIER TO BE ASKED AGAIN, the cheapest first as ever.
				if got := w.startedTiers(); !c.never && slices.Contains(got, gapLarge) {
					t.Errorf("started %v, want the smallest tier each time", got)
				}

				// A TIER WHOSE RUNNER CAME TO NOTHING IS NOT TRIED AGAIN by the next start either.
				if got := w.startedTiers(); c.never {
					if !slices.Equal(got, []string{gapSmall, gapLarge}) {
						t.Errorf("started %v, want the next tier after the runner that never came online", got)
					}

					return
				}

				stop()
				w.owesNothing(t)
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

		w.owesNothing(t)

		for _, c := range w.saved[0] {
			if !c.ClosedAt.Equal(stopped) {
				t.Errorf("recorded %+v, want %v", c, stopped)
			}
		}
	})
}

// A CLOSE THAT FAILED HAS NO TIME, so it proves no gap short.
func TestAFailedCloseIsRecordedWithNoTime(t *testing.T) {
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

		if len(w.saved) != 1 || len(w.saved[0]) != 2 {
			t.Fatalf("recorded %v, want both tiers once", w.saved)
		}

		for _, c := range w.saved[0] {
			if c.ClosedAt.IsZero() != (c.Tier == gapSmall) {
				t.Errorf("recorded %+v, want only %s without a time", c, gapSmall)
			}
		}
	})
}

// WHAT GITHUB SAYS OF THE RUNNER decides whether it listened.
func TestWhetherTheRecoveryRunnerListened(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		inspect func(asked int) (RunnerState, error)
		// want is the tiers started, and kept the least the first runner was kept for, and most the
		// longest where that is bounded.
		want       []string
		kept, most time.Duration
	}{
		"gone and never seen to listen": {want: []string{gapSmall, gapLarge}, kept: gapRunnerListens,
			most: 2 * gapRunnerListens, inspect: func(int) (RunnerState, error) {
				return RunnerState{}, nil
			}},
		"not found at first": {want: []string{gapSmall}, kept: 30*time.Second + gapRunnerListens,
			inspect: func(asked int) (RunnerState, error) {
				late := asked >= int(30*time.Second/gapInspectEvery)

				return RunnerState{Present: late, Online: late}, nil
			}},
		"not found, then offline for a while": {want: []string{gapSmall}, kept: 75*time.Second + gapRunnerListens,
			inspect: func(asked int) (RunnerState, error) {
				at := time.Duration(asked) * gapInspectEvery

				return RunnerState{Present: at > 30*time.Second, Online: at > 75*time.Second}, nil
			}},
		// ONE ABSENCE IS NOT A MINUTE OF IT, with nothing read since.
		"not found once, then unread, then online": {want: []string{gapSmall}, kept: 2*time.Minute + gapRunnerListens,
			inspect: func(asked int) (RunnerState, error) {
				switch at := time.Duration(asked) * gapInspectEvery; {
				case asked == 1:
					return RunnerState{}, nil
				case at < 2*time.Minute:
					return RunnerState{}, errors.New("github: 502")
				default:
					return RunnerState{Present: true, Online: true}, nil
				}
			}},
		"busy and not online": {want: []string{gapSmall}, kept: gapRunnerListens, inspect: func(int) (RunnerState, error) {
			return RunnerState{Present: true, Busy: true}, nil
		}},
		"unread for two minutes": {want: []string{gapSmall}, kept: 2*time.Minute + gapRunnerListens,
			inspect: func(asked int) (RunnerState, error) {
				if asked < int(2*time.Minute/gapInspectEvery) {
					return RunnerState{}, errors.New("github: 502")
				}

				return RunnerState{Present: true, Online: true}, nil
			}},
		"never read": {want: []string{gapSmall, gapLarge}, kept: gapRunnerPatience,
			inspect: func(int) (RunnerState, error) { return RunnerState{}, errors.New("github: 502") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				w := newGapWorld(t)
				asked := 0
				w.inspect = func() (RunnerState, error) {
					asked++

					return c.inspect(asked)
				}
				w.run(t)
				passes(time.Hour)

				if got := w.startedTiers(); !slices.Equal(got, c.want) {
					t.Fatalf("started %v, want %v", got, c.want)
				}
				w.stoppedOnce(t, w.starts()...)

				if kept := w.stops()[0].at - w.starts()[0].at; kept < c.kept-gapInspectEvery {
					t.Errorf("kept for %s, want at least %s", kept, c.kept)
				} else if c.most != 0 && kept > c.most {
					t.Errorf("kept for %s, want at most %s", kept, c.most)
				}
			})
		})
	}
}

// A TIER WHOSE SESSION WILL NOT OPEN HOLDS THE OTHERS THREE MINUTES, and is not itself asked.
func TestATierWithNoSessionDoesNotHoldTheRecovery(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.openAfter[gapSmall] = 10 * time.Minute
		w.fails[gapSmall] = errNoMachine
		w.run(t)
		passes(3*time.Minute - time.Second)

		if got := w.starts(); len(got) != 0 {
			t.Fatalf("started %v with a session still to open", got)
		}

		passes(2 * time.Second)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapLarge}) {
			t.Errorf("started %v, want the tier that has its session", got)
		}

		// AND THE LATE ONE IS RECOVERED WHEN IT OPENS, its set with no session until then.
		passes(20 * time.Minute)

		// Its own runner fails here, and the tier tried before it opened may be asked again.
		if got := w.startedTiers(); !slices.Equal(got, []string{gapLarge, gapSmall, gapLarge}) {
			t.Fatalf("started %v, want the late tier's and then the other's once more", got)
		}
		if at, most := w.starts()[1].at, 10*time.Minute+gapQuiet+5*time.Second; at > most {
			t.Errorf("the late tier's runner was started at %s, want it by %s", at, most)
		}
	})
}

// A JOB'S RUNNER THAT WOULD NOT START RELEASES NOTHING, and the quiet is counted from its end.
func TestAJobsFailedLaunchIsNotTheRecovery(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.assigned[gapLarge], w.fails[gapLarge], w.launchFor = 1, errNoMachine, 30*time.Second
		w.run(t)
		passes(39 * time.Second)

		if got := w.startedTiers(); slices.Contains(got, gapSmall) {
			t.Fatalf("started %v within ten seconds of the launch's end, want none for the recovery", got)
		}

		passes(3 * time.Minute)

		if got := w.startedTiers(); !slices.Contains(got, gapSmall) {
			t.Errorf("started %v, want the recovery's runner once the job's would not start", got)
		}
	})
}

// A LAUNCH NOBODY CAN ACCOUNT FOR keeps its room, and the next tier is tried.
func TestARecoveryLaunchInCustodyKeepsItsRoom(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.a = w.steadyAllocator(t)
		w.fails[gapSmall] = fmt.Errorf("no answer: %w", dispatch.ErrCustody)
		w.run(t)
		passes(time.Minute)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapSmall, gapLarge}) {
			t.Fatalf("started %v, want the next tier tried", got)
		}
		if !w.charged(t, 0) {
			t.Error("a launch nobody can account for gave its room back")
		}
	})
}

// A JOB'S IDLE RUNNER IS NOT TAKEN FOR THE SPARE ONE while the recovery's is kept beside it, and
// when that job goes, its runner is the surplus, never the recovery's.
func TestTheRecoveryRunnerNeverCostsAJobItsOwn(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.a = w.steadyAllocator(t)
		w.assigned[gapSmall] = 1
		stop := w.run(t)
		passes(5 * time.Minute)
		stop()

		// A LAUNCH LONGER THAN A POLL, so the pool reconciles while the recovery's is under way.
		w.last, w.launchFor = nil, 90*time.Second
		w.news[gapSmall] = make(chan int, 1)
		w.run(t)
		passes(gapQuiet + 80*time.Second)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapSmall, gapSmall}) {
			t.Fatalf("started %v, want the job's and the recovery's on one tier", got)
		}
		w.stoppedOnce(t)

		passes(20 * time.Second)
		w.news[gapSmall] <- 0
		passes(10 * time.Second)
		w.stoppedOnce(t, w.starts()[0])

		passes(10 * time.Minute)
		w.stoppedOnce(t, w.starts()...)
	})
}

// NOR IS THE RECOVERY'S TAKEN FOR A YOUNGER SPARE ONE, bought beside it for a job that then went.
func TestAJobsSpareRunnerGoesBeforeTheRecoverys(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.a = w.steadyAllocator(t)
		w.news[gapSmall] = make(chan int, 1)
		w.run(t)
		passes(gapQuiet + 5*time.Second)

		w.news[gapSmall] <- 2
		passes(5 * time.Second)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapSmall, gapSmall}) {
			t.Fatalf("started %v, want the recovery's and one more for the second job", got)
		}

		w.news[gapSmall] <- 0
		passes(5 * time.Second)
		w.stoppedOnce(t, w.starts()[1])
	})
}

// A LAUNCH THAT HANGS IS WAITED FOR FIVE MINUTES, not for as long as it hangs.
func TestAHungLaunchDoesNotHoldTheRecovery(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.assigned[gapLarge], w.launchFor = 1, 20*time.Minute
		w.run(t)
		passes(5*time.Minute - time.Second)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapLarge}) {
			t.Fatalf("started %v, want the job's alone while its launch may still end", got)
		}

		passes(5 * time.Second)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapLarge, gapSmall}) {
			t.Errorf("started %v, want the recovery's beside a launch that hangs", got)
		}

		// NOTHING MAY OUTLIVE THE BUBBLE, a launch included.
		passes(45 * time.Minute)
	})
}

// WHAT THE NEXT START IS TOLD: a gap is settled for the sessions that were open when the runner
// that listened was bought, never for one opened after, nor for a set whose session was away when it was closed.
func TestWhatACloseSaysIsOwed(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		covered int
		away    error
		want    bool
	}{
		"every session answered for": {covered: 2},
		"one opened after":           {covered: 1, want: true},
		"one being reopened":         {covered: 2, away: errors.New("gone"), want: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a"), tier("b")}, nil)
			r.sessionOpened("a", 1, time.Now(), func() {}, nil)
			r.sessionOpened("b", 2, time.Now(), func() {}, nil)
			r.answer(c.covered)

			var closed []ClosedSession
			l := &Listener{tier: "a", gap: r, recoverCause: c.away,
				gapClosed: func(s ClosedSession) { closed = append(closed, s) }}
			l.polled.until = time.Now()
			l.noteClosed(handoffSessionClosed)

			if len(closed) != 1 || closed[0].Owed != c.want {
				t.Errorf("the close said %+v, want one with owed %v", closed, c.want)
			}
		})
	}
}

// A SESSION THAT OPENS WHILE THE RUNNER BOOTS is owed a runner of its own, whatever that one does.
func TestASessionOpenedAfterThePurchaseIsOwed(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		online := inspectorFunc(func(string) (RunnerState, error) { return RunnerState{Present: true, Online: true}, nil })
		r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a"), tier("b")}, nil)
		r.sessionOpened("a", 1, time.Now(), func() {}, online)

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.run(ctx)
		}()
		defer func() {
			stop()
			<-done
		}()

		time.Sleep(gapOpenPatience + time.Second)

		if !r.claims("a") {
			t.Fatal("the one tier with a session was not asked")
		}
		r.buys("a", "ours")
		r.launchBegan("ours")

		if owed, runner := r.owes("a"); !owed || runner != "ours" {
			t.Errorf("the buyer's close says %v, %q, want its runner named", owed, runner)
		}
		if owed, runner := r.owes("b"); !owed || runner != "" {
			t.Errorf("another tier's close says %v, %q, want no runner of its own", owed, runner)
		}

		r.sessionOpened("b", 2, time.Now(), func() {}, online)
		r.launchOver("a", "ours", true)
		time.Sleep(2 * gapInspectEvery)

		if owed, _ := r.owes("b"); !owed {
			t.Error("a session opened after the purchase was settled by it")
		}

		time.Sleep(gapRunnerListens + gapQuiet + gapInspectEvery)

		if !r.wants("a") {
			t.Error("no runner was asked for the session that opened late")
		}
	})
}

// WHICH OF THE JOBS' RUNNERS LISTENED is asked of each in turn, for as long as it may still.
func TestWhichJobsRunnerIsTheRelease(t *testing.T) {
	t.Parallel()

	present := RunnerState{Present: true}
	online := RunnerState{Present: true, Online: true}

	for name, c := range map[string]struct {
		says func(runner string, ran time.Duration) (RunnerState, error)
		want bool
	}{
		"never online": {says: func(string, time.Duration) (RunnerState, error) { return present, nil }},
		"busy": {want: true, says: func(string, time.Duration) (RunnerState, error) {
			return RunnerState{Present: true, Busy: true}, nil
		}},
		"unread for ninety seconds": {want: true, says: func(_ string, ran time.Duration) (RunnerState, error) {
			if ran < 90*time.Second {
				return RunnerState{}, errors.New("github: 502")
			}

			return online, nil
		}},
		"not found at first": {want: true, says: func(_ string, ran time.Duration) (RunnerState, error) {
			if ran < 30*time.Second {
				return RunnerState{}, nil
			}

			return online, nil
		}},
		"gone for a minute": {says: func(_ string, ran time.Duration) (RunnerState, error) {
			if ran < 75*time.Second {
				return RunnerState{}, nil
			}

			return online, nil
		}},
		"the second of two": {want: true, says: func(runner string, _ time.Duration) (RunnerState, error) {
			if runner == provider.InstanceName("second") {
				return online, nil
			}

			return present, nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				began := time.Now()
				r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a")}, nil)
				r.sessionOpened("a", 1, began, func() {}, inspectorFunc(func(runner string) (RunnerState, error) {
					return c.says(runner, time.Since(began))
				}))

				for _, lease := range []string{"first", "second"} {
					r.launchBegan(lease)
					r.launchOver("a", lease, true)
				}

				for time.Since(began) < 9*time.Minute {
					r.wait(t.Context(), gapInspectEvery)
				}

				if owed, _ := r.owes("a"); owed == c.want {
					t.Errorf("owed %v, want %v", owed, !c.want)
				}
			})
		})
	}
}

// A SEALED STOP IS NO RESTART, and records nothing for one.
func TestASealedStopRecordsNoCloses(t *testing.T) {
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
		stop := w.run(t)
		passes(5 * time.Minute)

		if _, err := db.Seal(t.Context(), state.SealRequest{
			Provenance: state.ProvenanceOperator, Reason: "draining", Actor: "ops",
		}); err != nil {
			t.Fatal(err)
		}

		stop()

		if len(w.saved) != 0 {
			t.Errorf("a sealed stop recorded %v", w.saved)
		}
	})
}

// A PURCHASE UNDER WAY KEEPS ITS ASK, however long it takes: a runner bought once the ask was
// withdrawn would be nobody's to keep, and its start would be taken for the release.
func TestAnAskIsNotWithdrawnWhileItsRunnerIsBought(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		claim bool
		want  string
	}{"claimed": {claim: true, want: "late"}, "never claimed": {}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier(gapSmall)}, nil)
				r.sessionOpened(gapSmall, 1, time.Now(), func() {}, nil)

				got := make(chan string, 1)
				go func() {
					_, lease, _ := r.ask(t.Context(), gapSmall)
					got <- lease
				}()
				synctest.Wait()

				if c.claim && !r.claims(gapSmall) {
					t.Fatal("the tier asked could not claim its ask")
				}

				time.Sleep(gapAnswerPatience + 5*time.Second)

				if !c.claim && r.claims(gapSmall) {
					t.Error("an ask past its patience was still there to claim")
				}
				if c.claim {
					r.buys(gapSmall, "late")
				}

				if lease := <-got; lease != c.want || r.keeps() != c.want {
					t.Errorf("the ask answered %q, keeping %q, want %q", lease, r.keeps(), c.want)
				}
			})
		})
	}
}

// inspectorFunc is GitHub's word on a runner by name.
type inspectorFunc func(name string) (RunnerState, error)

func (f inspectorFunc) InspectRunner(_ context.Context, name string, _ int64) (RunnerState, error) {
	return f(name)
}

func (f inspectorFunc) WithdrawRunner(context.Context, int64) error {
	return errors.New("nothing here withdraws a runner")
}

// A RELEASE WHILE THE LAST TIER'S RUNNER FAILS ENDS THE RECOVERY, which must neither ask again
// nor go round for ever.
func TestAReleaseWhileTheLastTryFails(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		r := newGapRecovery(slog.New(slog.NewTextHandler(&log, nil)), "acme", []config.Tier{tier(gapSmall)}, nil)
		r.sessionOpened(gapSmall, 1, time.Now(), func() {}, inspectorFunc(func(name string) (RunnerState, error) {
			return RunnerState{Present: true, Online: name == provider.InstanceName("a job's")}, nil
		}))

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.run(t.Context())
		}()

		time.Sleep(gapQuiet + time.Second)

		if !r.claims(gapSmall) {
			t.Fatal("the one tier was not asked")
		}
		r.buys(gapSmall, "ours")
		r.launchBegan("ours")
		r.launchBegan("a job's")
		r.launchOver(gapSmall, "a job's", true)
		time.Sleep(gapInspectEvery + time.Second)

		if owed, _ := r.owes(gapSmall); owed {
			t.Error("a target whose job's runner listens still owes")
		}

		r.launchOver(gapSmall, "ours", false)
		<-done

		if strings.Contains(log.String(), "nothing to release them") {
			t.Errorf("a target that was released is said to have nothing to release it:\n%s", log.String())
		}
	})
}

// A RUNNER STARTED FOR A JOB AFTER EVERY TIER FAILED is the release too, so the next start owes
// nothing.
func TestAReleaseAfterEveryTryFailed(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier(gapSmall)}, nil)
		var listens atomic.Bool
		r.sessionOpened(gapSmall, 1, time.Now(), func() {}, inspectorFunc(func(name string) (RunnerState, error) {
			return RunnerState{Present: true, Online: listens.Load() && name == provider.InstanceName("a job's")}, nil
		}))

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.run(t.Context())
		}()

		time.Sleep(gapQuiet + time.Second)

		if !r.claims(gapSmall) {
			t.Fatal("the one tier was not asked")
		}
		r.buys(gapSmall, "ours")
		r.launchBegan("ours")
		r.launchOver(gapSmall, "ours", false)
		time.Sleep(time.Minute)

		if owed, _ := r.owes(gapSmall); !owed {
			t.Fatal("a target nothing released owes nothing")
		}

		r.launchBegan("a job's")
		r.launchOver(gapSmall, "a job's", true)
		time.Sleep(2 * gapInspectEvery)

		// ITS MACHINE RAN and it has yet to listen, so a stop now would leave the gap unanswered.
		if owed, runner := r.owes(gapSmall); !owed || runner != "" {
			t.Errorf("a target whose job's runner is not online owes %v, %q, want owed and no runner", owed, runner)
		}

		listens.Store(true)
		<-done

		if owed, _ := r.owes(gapSmall); owed {
			t.Error("a released target still owes")
		}
	})
}

// A BACKLOG THAT NEVER ENDS ON ANOTHER TARGET delays the recovery and cannot starve it, under
// either policy that keeps an order (the ceiling binds here, so hold holds no host): after ten
// minutes without room to spare its tier waits in the ordinary order, whose every purchase sends
// the buyer to the back.
func TestAnotherTargetsBacklogCannotStarveTheRecovery(t *testing.T) {
	t.Parallel()

	for _, policy := range []config.AdmissionOrder{config.AdmissionFair, config.AdmissionHold} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				w := newGapWorld(t)
				w.tiers[0].Target, w.tiers[1].Target = "busy", "quiet"
				w.tiers[0].VCPU, w.tiers[0].Memory = 2, w.tiers[1].Memory
				// ROOM FOR TWO, AND TWO TIERS OF THE OTHER TARGET that each want thirty for jobs of three
				// minutes, so one always waits: a tier that holds all the room waits for none.
				second := w.tiers[0]
				second.Label = gapLarge + "-second"
				w.tiers = append(w.tiers, second)
				w.assigned[second.Label] = 30
				// AND TWO OF THE QUIET ONE'S, the first of which fails, so the second waits as long again.
				other := w.tiers[1]
				other.Label = "z" + gapSmall
				w.tiers = append(w.tiers, other)
				w.fails[gapSmall] = errNoMachine
				w.a = newAllocator(t, alloc.Limits{MaxVCPU: 4, MaxMemory: 512 * config.GiB}, w.tiers,
					alloc.WithLeaseTTL(24*time.Hour))
				w.assigned[gapLarge] = 30
				w.run(t, WithAdmissionOrder(policy), WithTargets(
					Target{Config: config.GitHubTarget{Name: "busy", Org: "busy"}, Provisioner: w},
					Target{Config: config.GitHubTarget{Name: "quiet", Org: "quiet"}, Provisioner: w}))

				ours := func() []gapEvent {
					var out []gapEvent
					for _, e := range w.starts() {
						if strings.HasSuffix(e.tier, gapSmall) {
							out = append(out, e)
						}
					}

					return out
				}

				ended := map[string]bool{}
				for range 2 * 60 * 4 {
					for _, e := range w.starts() {
						if !strings.HasSuffix(e.tier, gapSmall) && !ended[e.lease] && time.Since(w.began)-e.at >= 3*time.Minute {
							ended[e.lease] = true
							w.end(t, e.lease)
						}
					}
					passes(15 * time.Second)

					if got := ours(); len(got) > 1 {
						break
					}
					w.publishesNone(t, gapSmall, other.Label)
				}

				got := ours()
				if len(got) != 2 || got[0].tier != gapSmall || got[1].tier != other.Label {
					t.Fatalf("started %v in %s against the backlog, want one try of each tier", got, time.Since(w.began))
				}

				// TEN MINUTES, THEN A TURN behind each rival's jobs of three: 20 at most as measured here.
				const most = 2*gapGivesWay + 3*time.Minute
				last := time.Duration(0)
				for _, e := range got {
					if waited := e.at - last; waited < gapGivesWay || waited > most {
						t.Errorf("%s started after %s without room, want between %s and %s", e.tier, waited,
							gapGivesWay, most)
					}
					last = e.at
				}
				if n := w.said("waits for it in the ordinary order"); n != 2 {
					t.Errorf("said %d times that a tier took a place in the order, want once a try", n)
				}
				if len(ended) < 4 {
					t.Errorf("only %d of the backlog's jobs ended, so there was no backlog to wait behind", len(ended))
				}
			})
		})
	}
}

// UNDER fill THE WAIT HAS NO TURN TO END IT, so an operator is told, and again each hour.
func TestFillSaysItGivesTheRecoveryNoTurn(t *testing.T) {
	t.Parallel()

	for policy, want := range map[config.AdmissionOrder]int{config.AdmissionFill: 3, config.AdmissionFair: 0} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				w := newGapWorld(t)
				w.a = newAllocator(t, alloc.Limits{MaxVCPU: 16, MaxMemory: 512 * config.GiB}, w.tiers,
					alloc.WithLeaseTTL(24*time.Hour))
				if _, err := w.a.Escrow(t.Context(), gapLarge, 1); err != nil {
					t.Fatal(err)
				}
				w.run(t, WithAdmissionOrder(policy))
				passes(2*time.Hour + 30*time.Minute)

				if got := w.starts(); len(got) != 0 {
					t.Fatalf("started %v with no room", got)
				}
				if n := w.said("admission_order fill gives"); n != want {
					t.Errorf("said %d times that fill gives no turn, want %d", n, want)
				}
			})
		})
	}
}

// ONE PLACE AT A TIME, the first tier's that room could serve.
func TestWhichTierTakesThePlace(t *testing.T) {
	t.Parallel()

	r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a"), tier("b"), tier("c")}, nil)
	woken := map[string]int{}
	for _, label := range []string{"a", "b", "c"} {
		r.sessionOpened(label, 1, time.Now(), func() { woken[label]++ }, nil)
	}
	r.declines("a", false)
	r.declines("b", true)
	r.declines("c", true)

	if got, began := r.takesPlace(map[string]bool{}); got != "b" || !began || !r.placed("b") {
		t.Errorf("the place went to %q (%v), want the first tier that could grow", got, began)
	}
	if got, began := r.takesPlace(map[string]bool{}); got != "b" || began {
		t.Errorf("the place moved to %q (%v) with nothing changed", got, began)
	}
	if got, _ := r.takesPlace(map[string]bool{"b": true}); got != "c" || r.placed("b") {
		t.Errorf("the place went to %q, want the next tier after one tried", got)
	}

	// EACH THAT LOSES IT IS WOKEN, to take its record out of the order.
	if !maps.Equal(woken, map[string]int{"b": 1}) {
		t.Errorf("woke %v when the place moved, want the tier that had it", woken)
	}

	r.leavesPlace()

	if r.placed("c") || !maps.Equal(woken, map[string]int{"b": 1, "c": 1}) {
		t.Errorf("a place given up is still held, or its tier was not woken: %v", woken)
	}

	r.takesPlace(map[string]bool{"b": true})
	r.asked = "c"

	if !r.claims("c") {
		t.Fatal("the tier asked could not claim its ask")
	}
	r.buys("c", "ours")

	if r.placed("c") {
		t.Error("a tier that bought still waits for a runner")
	}
}

// A TIER NO LONGER ASKED CLAIMS NOTHING, and takes nothing from the one that is.
func TestALateClaimLeavesTheOneUnderWay(t *testing.T) {
	t.Parallel()

	r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a"), tier("b")}, nil)
	r.asked = "a"

	if !r.claims("a") || r.claims("b") {
		t.Fatal("want the tier asked to claim, and it alone")
	}

	r.declines("b", true)

	if r.buying != "a" || r.asked != "a" {
		t.Errorf("another tier's answer ended a purchase under way: buying %q, asked %q", r.buying, r.asked)
	}
}

// A TIER THAT ANSWERS NOTHING LOSES THE PLACE, and one that still waits for room keeps it.
func TestAPlacedTierThatStopsAnswering(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		answers bool
		want    string
		woken   int
	}{"answers": {answers: true, want: "a", woken: 1}, "silent": {want: "b", woken: 2}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				woken := map[string]int{}
				r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a"), tier("b")}, nil)
				for _, label := range []string{"a", "b"} {
					r.sessionOpened(label, 1, time.Now(), func() {
						woken[label]++

						if c.answers {
							go r.declines(label, true)
						}
					}, nil)
					r.declines(label, true)
				}
				r.takesPlace(nil)

				asked := time.Now()
				if _, lease, ok := r.ask(t.Context(), "a"); lease != "" || !ok {
					t.Fatalf("the ask answered %q, %v", lease, ok)
				}
				// IT KEEPS THE ASK while it waits, to buy as soon as its turn comes.
				if took := time.Since(asked); took != gapAnswerPatience {
					t.Errorf("the ask lasted %s, want %s", took, gapAnswerPatience)
				}
				// ITS RECORD IN THE ORDER holds others back until it is woken to a place it lost.
				if r.placed("a") != c.answers || woken["a"] != c.woken || woken["b"] != 0 {
					t.Errorf("a's place is kept: %v, and woke %v, want %v and a %d times", r.placed("a"), woken, c.answers, c.woken)
				}
				if got, _ := r.takesPlace(nil); got != c.want {
					t.Errorf("the place is %q's, want %q's", got, c.want)
				}
			})
		})
	}
}

// LAUNCHES THAT COME TO NOTHING ARE WAITED FOR FIVE MINUTES IN ALL, so they do not stretch the ten
// for which the recovery gives way.
func TestOtherLaunchesDoNotStretchTheWait(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a")}, nil)
		r.sessionOpened("a", 1, time.Now(), func() { go r.declines("a", true) }, nil)
		r.launchBegan("hangs")

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.run(ctx)
		}()
		defer func() {
			stop()
			<-done
		}()

		time.Sleep(gapQuietPatience + gapGivesWay - gapInspectEvery)

		if r.placed("a") {
			t.Fatal("the tier took a place before ten minutes without room")
		}

		time.Sleep(gapRetryEvery)

		if !r.placed("a") {
			t.Error("the tier has no place ten minutes after it was first refused room")
		}
	})
}

// OUT OF ITS TURN IT BUYS ONLY WHAT LEAVES ROOM for the one ahead, which waits for four of the
// host's cores.
func TestTheRecoveryLeavesRoomForTheOneAhead(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		cores, want int
		// gap is that another recovery waits ahead, which one with no place buys past too.
		gap bool
	}{
		"room for both": {cores: 6, want: 1}, "room for one": {cores: 5},
		"room for both recoveries": {cores: 6, want: 1, gap: true}, "room for one recovery": {cores: 5, gap: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ahead, ours := tierOf("ahead-tier", 4), tierOf("our-tier", 2)
			ahead.Memory, ours.Memory = config.GiB, config.GiB

			log, listeners := fairListeners(t, []config.Tier{ahead, ours},
				alloc.Limits{MaxVCPU: 32, MaxMemory: 64 * config.GiB}, []alloc.NodeRegistration{host("host", c.cores)})
			l := listeners[1]
			l.gap = newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{ours}, nil)
			l.gap.sessionOpened(ours.Label, 1, time.Now(), func() {}, nil)
			l.gap.asked, l.gap.place = ours.Label, ours.Label
			waitingInOrder(l.order, waiterAt{ahead.Label, listeners[0].admission(t.Context())})

			if c.gap {
				l.gap.place = ""
				waiter := l.order.waiting[ahead.Label]
				waiter.gap = true
				l.order.waiting[ahead.Label] = waiter
			}

			admission := l.admission(t.Context())
			if l.order.mayBuy(ours.Label, admission) {
				t.Fatal("it is this tier's turn, so nothing is left for anyone")
			}

			if bought, err := l.buyForGap(t.Context(), false, admission); err != nil || bought != (c.want == 1) {
				t.Errorf("bought %v, %v, want %v", bought, err, c.want == 1)
			}
			if got := startedTiers(log)[ours.Label]; got != c.want {
				t.Errorf("started %d, want %d", got, c.want)
			}
		})
	}
}

// A PLACED TIER IS ASKED WHATEVER ELSE RUNS, since its place holds room back from others.
func TestAPlacedTierIsAskedWhileALaunchHangs(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a")}, nil)
		r.sessionOpened("a", 1, time.Now(), func() { go r.declines("a", true) }, nil)

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.run(ctx)
		}()
		defer func() {
			stop()
			<-done
		}()

		time.Sleep(gapGivesWay + 2*gapRetryEvery)

		if !r.placed("a") {
			t.Fatal("the tier took no place after ten minutes without room")
		}

		r.launchBegan("hangs")

		for range 4 {
			time.Sleep(gapAnswerPatience)

			if !r.wants("a") {
				t.Fatal("the placed tier was not asked while another launch hung")
			}
		}
	})
}

// A RELEASE ENDS THE PLACE, which would go on holding room back for a runner nobody needs.
func TestAReleaseGivesUpThePlace(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a")}, nil)
		r.sessionOpened("a", 1, time.Now(), func() { go r.declines("a", true) },
			inspectorFunc(func(string) (RunnerState, error) { return RunnerState{Present: true, Online: true}, nil }))

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.run(t.Context())
		}()

		time.Sleep(gapGivesWay + 2*gapRetryEvery)

		if !r.placed("a") {
			t.Fatal("the tier took no place after ten minutes without room")
		}

		r.launchBegan("a job's")
		r.launchOver("a", "a job's", true)
		<-done

		if r.placed("a") {
			t.Error("a target that was released still waits for a runner")
		}
	})
}

// AN ANSWER ABOUT A RUNNER THAT CAME WHILE A SESSION OPENED is no release of that session's jobs.
func TestASessionOpenedWhileGitHubAnswersIsOwed(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a"), tier("b")}, nil)
		r.sessionOpened("a", 1, time.Now(), func() {}, inspectorFunc(func(string) (RunnerState, error) {
			r.sessionOpened("b", 2, time.Now(), func() {}, nil)

			return RunnerState{Present: true, Online: true}, nil
		}))
		r.launchBegan("a job's")
		r.launchOver("a", "a job's", true)
		r.look(t.Context())

		if r.opened() != 2 {
			t.Fatal("the job's runner was not looked at, so no session opened meanwhile")
		}
		if owed, _ := r.owes("b"); !owed {
			t.Error("a session that opened while GitHub answered was settled by a runner older than it")
		}
	})
}

// A WAIT FOR THE RECOVERY IS NO JOB'S: not said to be one, given way to by no recovery, and not
// where a job that arrives on the tier begins from.
func TestTheRecoverysWaitIsNoJobs(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	q := newAdmissionQueue(config.AdmissionFair)
	q.now = func() time.Time { return now }
	where := alloc.TierAdmission{VCPU: 2, Memory: config.GiB, CanGrow: true, Nodes: []string{"a"}}
	where.At = now
	view := map[string]alloc.TierAdmission{"ours": where, "other": where}

	q.waitsForGap("ours", where)

	if !q.mayBuy("other", where) {
		t.Error("the recovery's wait holds the line before its patience is spent")
	}

	if _, _, ok := q.waitingSince("ours"); ok {
		t.Error("the recovery's wait is published as a tier's")
	}
	if q.wanted("other", view) {
		t.Error("a recovery gives way to another's place")
	}

	now = now.Add(LinePatience + time.Second)
	where.At = now

	if q.mayBuy("other", where) {
		t.Error("the recovery's wait holds nothing in the line")
	}

	began := now
	q.waits("ours", where)

	if since, _, ok := q.waitingSince("ours"); !ok || !since.Equal(began) {
		t.Errorf("the job's wait dates from %v (%v), want when it arrived, %v", since, ok, began)
	}
	if !q.wanted("other", view) {
		t.Error("a recovery does not give way to a job's wait")
	}
}

// NEITHER KIND OF WAIT TAKES THE OTHER'S PLACE, by whichever way the tier comes to it.
func TestAWaitOfTheOtherKindBeginsAnew(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		before, after func(q *admissionQueue, where alloc.TierAdmission)
		published     bool
	}{
		"a job's": {before: gapWaits, after: jobWaits, published: true},
		"a job's with its launches full": {before: gapWaits, published: true,
			after: func(q *admissionQueue, where alloc.TierAdmission) { q.waitsOnLaunches("ours", where) }},
		"the recovery's": {before: jobWaits, after: gapWaits},
	} {
		for _, stepsOut := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, stepping out %v", name, stepsOut), func(t *testing.T) {
				t.Parallel()

				now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
				q := newAdmissionQueue(config.AdmissionFair)
				q.now = func() time.Time { return now }
				where := alloc.TierAdmission{VCPU: 2, Memory: config.GiB, CanGrow: true, Nodes: []string{"a"}, At: now}

				c.before(q, where)
				if stepsOut {
					q.steppedOut("ours")
				}

				now = now.Add(LinePatience + time.Second)
				where.At = now
				c.after(q, where)

				if got := q.waiting["ours"]; !got.since.Equal(now) || got.refused.Before(now) && !got.refused.IsZero() {
					t.Errorf("the wait dates from %v, refused %v, want both from %v", got.since, got.refused, now)
				}
				if _, _, ok := q.waitingSince("ours"); ok != c.published {
					t.Errorf("published %v, want %v", ok, c.published)
				}
			})
		}
	}

	// ONE THAT STEPS OUT AND COMES BACK AS IT WAS keeps its first refusal.
	first := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	q := newAdmissionQueue(config.AdmissionFair)
	gapWaits(q, alloc.TierAdmission{CanGrow: true, At: first})
	q.steppedOut("ours")
	gapWaits(q, alloc.TierAdmission{CanGrow: true, At: first.Add(time.Minute)})

	if got := q.waiting["ours"].refused; !got.Equal(first) {
		t.Errorf("the recovery's wait was refused first at %v, want %v", got, first)
	}
}

func gapWaits(q *admissionQueue, where alloc.TierAdmission) { q.waitsForGap("ours", where) }

func jobWaits(q *admissionQueue, where alloc.TierAdmission) { q.waits("ours", where) }

// WHAT WAITS FOR THE ROOM is a waiter that could use it now, under either policy of the order.
func TestWhoTheRecoveryGivesWayTo(t *testing.T) {
	t.Parallel()

	on := func(host string) alloc.TierAdmission {
		return alloc.TierAdmission{VCPU: 2, Memory: config.GiB, CanGrow: true, Nodes: []string{host}}
	}
	full := on("a")
	full.CanGrow = false

	for name, c := range map[string]struct {
		waiter alloc.TierAdmission
		after  func(q *admissionQueue)
		want   bool
	}{
		// WHATEVER HOLDS IT UP: ten minutes bound the way given, so nothing is judged of the waiter.
		"whose launches fail": {waiter: on("a"), want: true,
			after: func(q *admissionQueue) { q.launchResult("waiter", true) }},
		"whose listener stalled": {waiter: on("a"), want: true, after: func(q *admissionQueue) {
			later := time.Now().Add(WaiterAllowance + time.Second)
			q.now = func() time.Time { return later }
		}},
		"last refused for the ceiling": {waiter: on("b"), want: true, after: func(q *admissionQueue) {
			q.waits("waiter", alloc.TierAdmission{CanGrow: true, CeilingBound: true})
		}},
		"on the same host":        {waiter: on("a"), want: true},
		"on another host":         {waiter: on("b")},
		"one that could not grow": {waiter: full},
	} {
		for _, policy := range []config.AdmissionOrder{config.AdmissionHold, config.AdmissionFill} {
			t.Run(name+" under "+string(policy), func(t *testing.T) {
				t.Parallel()

				q := newAdmissionQueue(policy)
				// AS A LISTENER RECORDS IT UNDER fill, which reads no hosts for itself.
				q.waits("waiter", alloc.TierAdmission{CanGrow: true})
				if c.after != nil {
					c.after(q)
				}

				if got := q.wanted("ours", map[string]alloc.TierAdmission{"ours": on("a"), "waiter": c.waiter}); got != c.want {
					t.Errorf("wanted = %v, want %v", got, c.want)
				}
			})
		}
	}
}

// THE BOUNDS ARE MEASURED OR SAID TO OPERATORS, so moving one is a decision, not an edit.
func TestTheRecoverysBounds(t *testing.T) {
	t.Parallel()

	for name, c := range map[string][2]time.Duration{
		"the longest gap measured to strand nothing": {sessionGapProved, 45 * time.Second},
		"the quiet before it":                        {gapQuiet, 10 * time.Second},
		"how long that quiet is waited for":          {gapQuietPatience, 5 * time.Minute},
		"how long its runner listens":                {gapRunnerListens, time.Minute},
		"how long its runner may take":               {gapRunnerPatience, 10 * time.Minute},
		"how often a full target is asked":           {gapRetryEvery, time.Minute},
		"how long a session is waited for":           {gapOpenPatience, 3 * time.Minute},
		"how long it gives way":                      {gapGivesWay, 10 * time.Minute},
		"how long a tier has to answer":              {gapAnswerPatience, 90 * time.Second},
		"how long GitHub may hold a poll":            {gapPollHeld, 55 * time.Second},
	} {
		if c[0] != c[1] {
			t.Errorf("%s is %s, want %s", name, c[0], c[1])
		}
	}
}

// THE TIER WITH THE PLACE BUYS WHICHEVER IS ASKED, since it holds others back from the room.
func TestThePlacedTierBuysWhileAnotherIsAsked(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a"), tier("b"), tier("c")}, nil)
		for _, label := range []string{"a", "b", "c"} {
			r.sessionOpened(label, 1, time.Now(), func() {}, nil)
			r.declines(label, true)
		}

		if got, _ := r.takesPlace(nil); got != "a" {
			t.Fatalf("the place went to %q, want the first tier", got)
		}
		if r.wants("a") {
			t.Fatal("the placed tier may buy with no ask out, which nothing would then follow")
		}

		go func() {
			time.Sleep(gapAnswerPatience / 2)

			if r.claims("c") || !r.claims("a") || r.claims("b") || r.claims("a") {
				t.Error("want the placed tier to claim while another is asked, and it once and alone")
			}

			// THE ONE ASKED ANSWERS LATE, which ends no purchase of another's.
			r.declines("b", true)
			synctest.Wait()
			r.buys("a", "ours")
		}()

		if buyer, lease, ok := r.ask(t.Context(), "b"); buyer != "a" || lease != "ours" || !ok {
			t.Errorf("the ask answered %q with %q, %v, want the placed tier's purchase", buyer, lease, ok)
		}
	})
}

// A PLACE JUST TAKEN IS ASKED AT ONCE, not after the rest of a minute it would hold others back for.
func TestATierIsAskedAsItTakesThePlace(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a")}, nil)
		r.sessionOpened("a", 1, time.Now(), func() { go r.declines("a", true) }, nil)

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.run(ctx)
		}()
		defer func() {
			stop()
			<-done
		}()

		for !r.placed("a") {
			time.Sleep(time.Second)

			if time.Since(r.moved) > 2*gapGivesWay {
				t.Fatal("the tier never took the place")
			}
		}

		time.Sleep(3 * time.Second)

		if !r.wants("a") {
			t.Error("the tier holds a place in the order and may not buy")
		}
	})
}

// A TIER THAT CANNOT SERVE THE PLACE LEAVES THE ORDER WITH IT, and one whose place another tier's
// purchase ended is woken to.
func TestAPlaceThatEndsLeavesTheOrder(t *testing.T) {
	t.Parallel()

	r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a"), tier("b")}, nil)
	woken := map[string]int{}

	for _, label := range []string{"a", "b"} {
		r.sessionOpened(label, 1, time.Now(), func() { woken[label]++ }, nil)
		r.declines(label, true)
	}

	r.takesPlace(nil)
	r.asked = "b"

	if !r.claims("b") {
		t.Fatal("the tier asked could not claim its ask")
	}
	r.buys("b", "ours")

	if r.placed("a") || !maps.Equal(woken, map[string]int{"a": 1}) {
		t.Errorf("woke %v, want the tier whose place the purchase ended, once", woken)
	}

	r.takesPlace(nil)
	r.declines("a", false)

	if r.placed("a") {
		t.Error("a tier no room could serve keeps its place")
	}
}

// NOR DOES A PASS LEAVE ITS RECORD BEHIND once the place is another's or no one's.
func TestTheRecoverysWaitEndsWithItsPlace(t *testing.T) {
	t.Parallel()

	for name, counted := range map[string]bool{"a tier with a count": true, "one GitHub gave none": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ours := tierOf("our-tier", 4)
			ours.Memory = config.GiB
			_, listeners := fairListeners(t, []config.Tier{ours},
				alloc.Limits{MaxVCPU: 32, MaxMemory: 64 * config.GiB}, []alloc.NodeRegistration{host("host", 6)})
			l := listeners[0]
			l.gap = newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{ours}, nil)
			l.gap.sessionOpened(ours.Label, 1, time.Now(), func() {}, nil)
			l.order.waitsForGap(ours.Label, l.admission(t.Context()))

			var err error
			if counted {
				err = l.reconcilePool(t.Context(), 0)
			} else {
				err = l.answerGapUncounted(t.Context())
			}

			if err != nil {
				t.Fatal(err)
			}
			if _, waits := l.order.waiting[ours.Label]; waits {
				t.Error("the tier holds the line for a recovery that gave its place up")
			}
		})
	}
}

// A JOB THAT ARRIVES ON THE PLACED TIER IS NOT BOUGHT FOR IN THE RECOVERY'S TURN, which began before
// the tier behind it began to wait.
func TestAJobDoesNotSpendTheRecoverysTurn(t *testing.T) {
	t.Parallel()

	for name, buy := range map[string]func(*Listener) error{
		"counted":  func(l *Listener) error { return l.reconcilePool(t.Context(), 1) },
		"assigned": func(l *Listener) error { return l.backAssignment(t.Context(), 7) },
		"offered":  func(l *Listener) error { return l.buyForOffers(t.Context(), 1) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ours, behind := tierOf("our-tier", 4), tierOf("tier-behind", 4)
			ours.Memory, behind.Memory = config.GiB, config.GiB

			log, listeners := fairListeners(t, []config.Tier{ours, behind},
				alloc.Limits{MaxVCPU: 32, MaxMemory: 64 * config.GiB}, []alloc.NodeRegistration{host("host", 6)})
			l := listeners[0]
			waitingInOrder(l.order, waiterAt{ours.Label, l.admission(t.Context())},
				waiterAt{behind.Label, listeners[1].admission(t.Context())})
			waiter := l.order.waiting[ours.Label]
			waiter.gap = true
			l.order.waiting[ours.Label] = waiter

			if !l.order.mayBuy(ours.Label, l.admission(t.Context())) {
				t.Fatal("the recovery's turn has not come, so nothing could spend it")
			}
			if err := buy(l); err != nil {
				t.Fatal(err)
			}

			l.mu.Lock()
			held := len(l.held)
			l.mu.Unlock()

			if got := startedTiers(log)[ours.Label]; got != 0 || held != 0 {
				t.Errorf("started %d and holds %d for a job in the recovery's turn, want the tier behind to go first",
					got, held)
			}
		})
	}
}

// A SESSION THAT OPENS WITH NO COUNT OF JOBS is asked for the runner all the same, as jobs nobody
// announces bring no message with one.
func TestATierWithNoCountIsRecovered(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.newSession = func(string) Session { return &fakeSession{longPoll: 50 * time.Second} }
		w.run(t)
		passes(10 * time.Minute)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapSmall}) {
			t.Errorf("started %v, want the recovery's one runner", got)
		}
		// NOR DOES IT KEEP IT, with no message to say that it is one too many.
		w.stoppedOnce(t, w.starts()...)
	})
}

// ITS RUNNER IS RETIRED THOUGH THE FIRST TRY FAILED, by empty polls alone.
func TestATierWithNoCountRetiresItsRunnerUntilItIsGone(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.unwithdrawn = 2
		w.newSession = func(string) Session { return &fakeSession{longPoll: 50 * time.Second} }
		w.run(t)
		passes(10 * time.Minute)

		if w.unwithdrawn != 0 {
			t.Fatal("GitHub failed no removal, so nothing was tried again")
		}
		w.stoppedOnce(t, w.starts()...)
	})
}

// A STOP IN THE MINUTE ITS RUNNER LISTENS leaves the next start to retire it, twice over, though the
// gap is answered and no session says how many jobs there are.
func TestARunnerThatAnsweredIsRetiredByTheNextStart(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.a = w.steadyAllocator(t)
		w.newSession = func(string) Session { return &fakeSession{longPoll: 50 * time.Second} }

		stop := w.run(t)
		for began := time.Now(); len(w.starts()) == 0; time.Sleep(time.Second) {
			if time.Since(began) > 10*time.Minute {
				t.Fatal("the recovery started nothing")
			}
		}
		passes(gapRunnerListens / 2)
		stop()

		ours := w.starts()[0]

		at := slices.IndexFunc(w.last, func(c ClosedSession) bool { return c.Tier == ours.tier })
		if at < 0 || w.last[at].Owed || !slices.Equal(w.last[at].GivenBack, []string{ours.lease}) || len(w.stops()) != 0 {
			t.Fatalf("the stop left %+v with %v stopped, want the gap answered and its runner named", w.last, w.stops())
		}

		// A STOP BEFORE IT IS RETIRED hands it on again.
		w.mu.Lock()
		w.unwithdrawn = 1000
		w.mu.Unlock()
		stop = w.run(t)
		passes(2 * time.Minute)
		stop()

		w.mu.Lock()
		w.unwithdrawn = 0
		w.mu.Unlock()
		w.run(t)
		passes(5 * time.Minute)

		w.stoppedOnce(t, ours)
		if got := w.starts(); len(got) != 1 {
			t.Errorf("started %v, want the one", got)
		}
	})
}

// THOUGH ITS SESSION'S CLOSE FAILED, or it had none, a stop hands on what is still to retire, and only
// a proved close is dated.
func TestAStopWhoseCloseFailedHandsOnItsRunners(t *testing.T) {
	t.Parallel()

	for outcome, dated := range map[string]bool{
		handoffSessionClosed: true, handoffSessionLeft: false, handoffSessionNone: false,
	} {
		var got []ClosedSession

		r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a")}, nil)
		r.buys("a", "ours")
		r.giveBack("a")

		l := NewListener(nil, "a", nil)
		withSessionGapWatch(r, func(c ClosedSession) { got = append(got, c) })(l)
		l.polled.until = time.Now()
		l.noteClosed(outcome)

		if len(got) != 1 || !slices.Equal(got[0].GivenBack, []string{"ours"}) || got[0].ClosedAt.IsZero() == dated {
			t.Errorf("a session %s leaves %+v, want its runner named, and dated: %v", outcome, got, dated)
		}

		got = nil
		l.leadershipLost = func() bool { return true }
		l.noteClosed(outcome)
		if len(got) != 0 {
			t.Errorf("a replaced controller left %+v, want nothing", got)
		}
	}
}

// EVERY RUNNER OF THE RECOVERY'S IS LEFT TO THE NEXT START until it is gone, not only the last, and
// under the tier that bought it.
func TestAStopLeavesEveryRunnerNotRetired(t *testing.T) {
	t.Parallel()

	tiers := []config.Tier{tier("a"), tier("b")}
	r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", tiers,
		[]ClosedSession{{Tier: "a", GivenBack: []string{"1", "2", "3", "4", "5"}}})
	r.buys("a", "ours")

	if got := r.leaves("a").GivenBack; !slices.Equal(got, []string{"1", "2", "3", "4", "5", "ours"}) {
		t.Errorf("a stop leaves %v, want all six in order", got)
	}
	if got := r.leaves("b").GivenBack; len(got) != 0 {
		t.Errorf("the other tier leaves %v, want none", got)
	}

	r.retired("a job's")
	for _, before := range []string{"1", "2", "3", "4", "5"} {
		r.retired(before)
	}
	if got := r.leaves("a").GivenBack; !slices.Equal(got, []string{"ours"}) {
		t.Errorf("once the rest are gone a stop leaves %v, want the last", got)
	}
	r.retired("ours")
	if got := r.leaves("a").GivenBack; len(got) != 0 || r.gaveBack("") {
		t.Errorf("once all are gone a stop leaves %v, want none", got)
	}
}

// A LAUNCH OF THE RECOVERY'S IS NEVER COUNTED AS A JOB'S, though it was forgotten before it was over
// and another bought since: one counted off would hide a job's launch under way.
func TestARecoverysForgottenLaunchCountsForNothing(t *testing.T) {
	t.Parallel()

	r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a"), tier("b")}, nil)
	r.launchBegan("a job's")
	r.buys("a", "hung")
	r.launchBegan("hung")
	r.buys("b", "next")
	r.retired("hung")
	r.launchOver("a", "hung", false)

	if r.begun != 1 {
		t.Errorf("%d launches are counted under way, want the job's", r.begun)
	}

	r.launchOver("a", "a job's", true)
	if r.begun != 0 {
		t.Errorf("%d launches are counted under way once it ended, want none", r.begun)
	}
}

// A RUNNER THAT FAILS WHILE THE CONTROL PLANE STOPS is no tier tried, or a target of one tier would
// begin its next start with none left to ask.
func TestAStartThatFailsDuringTheStopIsTriedAgain(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.a = w.steadyAllocator(t)
		w.tiers = w.tiers[1:]
		w.fails[gapSmall], w.launchFor = errNoMachine, 5*time.Second

		stop := w.run(t)
		for began := time.Now(); len(w.starts()) == 0; time.Sleep(time.Second) {
			if time.Since(began) > 10*time.Minute {
				t.Fatal("the recovery started nothing")
			}
		}
		stop()

		w.mu.Lock()
		delete(w.fails, gapSmall)
		w.mu.Unlock()

		passes(time.Second)
		w.run(t)
		passes(5 * time.Minute)

		if got := w.startedTiers(); !slices.Equal(got, []string{gapSmall, gapSmall}) {
			t.Errorf("started %v, want the tier asked again", got)
		}
	})
}

// A SHORT STOP IN THE MIDDLE KEEPS WHAT WAS TRIED, and one after every tier failed does not, since
// whoever mended what failed them restarts.
func TestAShortStopKeepsWhatWasTried(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		alsoFails    bool
		before, away time.Duration
		want         []string
	}{
		"one tier failed": {before: 30 * time.Second, away: time.Second, want: []string{gapSmall, gapLarge}},
		// ANOTHER GAP, which what failed in the last says nothing of.
		"one tier failed, and a long stop": {before: 30 * time.Second, away: 2 * sessionGapProved,
			want: []string{gapSmall, gapLarge, gapSmall, gapLarge}},
		"every tier failed": {alsoFails: true, before: 30 * time.Minute, away: time.Second,
			want: []string{gapSmall, gapLarge, gapSmall}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				w := newGapWorld(t)
				w.a = w.steadyAllocator(t)
				w.fails[gapSmall] = errNoMachine
				if c.alsoFails {
					w.fails[gapLarge] = errNoMachine
				} else {
					w.offline = true
				}

				stop := w.run(t)
				passes(c.before)
				stop()
				passes(c.away)

				w.mu.Lock()
				delete(w.fails, gapLarge)
				if c.alsoFails {
					delete(w.fails, gapSmall)
				} else {
					// THE SECOND TIER'S RUNNER IS LOST TOO, so what is asked next is told by what was tried.
					w.inspect = func() (RunnerState, error) { return RunnerState{Present: true}, nil }
				}
				w.mu.Unlock()

				w.run(t)
				passes(20 * time.Minute)

				if got := w.startedTiers(); !slices.Equal(got, c.want) {
					t.Errorf("started %v, want %v", got, c.want)
				}
			})
		})
	}
}

// A RUNNER THAT WAS ONLINE IS NOT SAID TO HAVE FAILED, though what it released is not known.
func TestAResumedRunnerSeenOnlineIsNotAFailure(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer

		ctx, stop := context.WithCancel(t.Context())
		now := time.Now()
		r := newGapRecovery(slog.New(slog.NewTextHandler(&log, nil)), "acme", []config.Tier{tier("a")},
			[]ClosedSession{{Tier: "a", ScaleSetID: 1, ClosedAt: now.Add(-time.Second), Owed: true, Runner: "last"}})
		r.sessionOpened("a", 1, now, func() { go r.declines("a", false) },
			inspectorFunc(func(string) (RunnerState, error) { return RunnerState{Present: true, Online: true}, nil }))

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.run(ctx)
		}()
		time.Sleep(3 * gapGivesWay)
		stop()
		<-done

		if said := log.String(); strings.Contains(said, "level=ERROR") || !strings.Contains(said, "no tier has room") {
			t.Errorf("said %q, want the wait for room and no failure", said)
		}
	})
}

// A STOP WAITS FOR NO ANSWER OF GITHUB'S, not even one no context reaches, as one that waits for the
// vendored client's mutex does; and no second question is asked beside it.
func TestAStopDoesNotWaitForAnInspection(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var asked atomic.Int32

		let := make(chan struct{})
		ctx, stop := context.WithCancel(t.Context())
		r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a")}, nil)
		r.sessionOpened("a", 1, time.Now(), func() { go r.declines("a", true) },
			inspectorFunc(func(string) (RunnerState, error) {
				asked.Add(1)
				<-let

				return RunnerState{}, nil
			}))
		r.launchBegan("a job's")
		r.launchOver("a", "a job's", true)

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.run(ctx)
		}()
		time.Sleep(3 * time.Minute)

		stopped := time.Now()
		stop()
		<-done

		if took := time.Since(stopped); took != 0 || asked.Load() != 1 {
			t.Errorf("the stop took %s with %d questions out, want none and one", took, asked.Load())
		}
		close(let)
	})
}

// ONE TIER'S FAILURE IS NO PLANNED STOP, and closes none of the others' sessions.
func TestAnotherTiersFailureClosesNoSession(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := newGapWorld(t)
		w.a = newAllocator(t, alloc.Limits{MaxVCPU: 64, MaxMemory: 512 * config.GiB}, w.tiers)

		healthy := &fakeSession{longPoll: 50 * time.Second, stats: &Statistics{}}
		w.newSession = func(label string) Session {
			if label == gapSmall {
				return healthy
			}

			return &fakeSession{stats: &Statistics{}, onGet: func() (*Message, error) {
				time.Sleep(time.Minute)

				return nil, ErrUntrustworthySession
			}}
		}

		err := New(w.a, w, w.tiers, "owner", slog.New(slog.NewTextHandler(w, nil)), WithNodeRunner(w),
			WithStopHandoff(), WithSessionGapRecovery(w)).Run(t.Context())
		if !errors.Is(err, ErrUntrustworthySession) {
			t.Fatalf("Run = %v, want the failed tier's error", err)
		}
		if healthy.closes() != 0 || len(w.saved) != 0 {
			t.Errorf("closed the healthy session %d times and recorded %v, want neither", healthy.closes(), w.saved)
		}
	})
}

// GITHUB IS ASKED BY WHAT IT NAMED THE RUNNER, which may not be what it was asked to.
func TestTheRecoveryAsksByTheJournaledRunner(t *testing.T) {
	t.Parallel()

	r := &holderRunner{}
	l := holderListener(t, r)
	member := retiredMember(t, l, r.a)

	var asked []string
	i := journaledInspector{a: r.a, RunnerInspector: inspectorFunc(func(name string) (RunnerState, error) {
		asked = append(asked, name)

		return RunnerState{}, nil
	})}

	for _, name := range []string{provider.InstanceName(member.LeaseID), provider.InstanceName("not-journaled")} {
		if _, err := i.InspectRunner(t.Context(), name, 0); err != nil {
			t.Fatal(err)
		}
	}

	if want := []string{member.RunnerName, provider.InstanceName("not-journaled")}; !slices.Equal(asked, want) ||
		member.RunnerName == provider.InstanceName(member.LeaseID) {
		t.Errorf("asked about %v, want %v, the first named by GitHub", asked, want)
	}
}

// A TIER THAT LOOKED WHILE ANOTHER WAS BUYING is woken to its ask once that purchase came to nothing,
// and one that had answered is not waited for.
func TestAPurchaseThatFailedLeavesTheAskOpen(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		answered bool
		woken    int
		lasts    time.Duration
	}{"looked": {woken: 2, lasts: time.Second}, "answered": {answered: true, woken: 1, lasts: time.Second}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				woken := 0
				r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a"), tier("b")}, nil)
				r.sessionOpened("a", 1, time.Now(), func() {}, nil)
				r.sessionOpened("b", 1, time.Now(), func() {
					woken++
					if woken == 2 {
						go r.declines("b", true)
					}
				}, nil)
				r.declines("a", true)
				r.takesPlace(nil)

				go func() {
					synctest.Wait()

					if !r.claims("a") {
						t.Error("the placed tier could not claim the ask")
					}
					if c.answered {
						r.declines("b", true)
					}
					time.Sleep(time.Second)
					r.declines("a", true)
				}()

				began := time.Now()
				if _, lease, ok := r.ask(t.Context(), "b"); lease != "" || !ok {
					t.Fatalf("the ask answered %q, %v", lease, ok)
				}
				if took := time.Since(began); took != c.lasts || woken != c.woken {
					t.Errorf("the ask lasted %s and woke its tier %d times, want %s and %d", took, woken, c.lasts, c.woken)
				}
			})
		})
	}
}

// WHAT FAILED IS THE TIER THAT BOUGHT, though another was asked, which has still to be.
func TestAPlacedTiersFailureIsItsOwn(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var asksA, asksB atomic.Int32

		ctx, stop := context.WithCancel(t.Context())
		r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a"), tier("b")}, nil)
		r.sessionOpened("a", 1, time.Now(), func() {
			asksA.Add(1)

			go r.declines("a", true)
		}, nil)
		r.sessionOpened("b", 1, time.Now(), func() {
			asksB.Add(1)

			go func() {
				if r.placed("a") && r.claims("a") {
					r.buys("a", "ours")
					r.launchOver("a", "ours", false)

					return
				}

				r.declines("b", true)
			}()
		}, nil)

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.run(ctx)
		}()
		defer func() {
			stop()
			<-done
		}()

		for began := time.Now(); !r.hasTried("a") && !r.hasTried("b"); time.Sleep(time.Second) {
			if time.Since(began) > 2*gapGivesWay {
				t.Fatal("the placed tier never bought")
			}
		}
		synctest.Wait()

		if !r.hasTried("a") || r.hasTried("b") {
			t.Errorf("tried a: %v, b: %v, want the one that bought", r.hasTried("a"), r.hasTried("b"))
		}

		wasA, wasB := asksA.Load(), asksB.Load()
		time.Sleep(3 * gapRetryEvery)

		// a is woken once more, as its runner is given back.
		if gotA, gotB := asksA.Load()-wasA, asksB.Load()-wasB; gotA > 1 || gotB == 0 {
			t.Errorf("then asked a %d times and b %d, want b alone", gotA, gotB)
		}
	})
}

// WHAT THE LAST STOP SAID WAS TRIED IS SAID AGAIN by the next, and so is a resumed runner that failed.
func TestWhatWasTriedOutlivesTwoShortStops(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		closed := time.Now().Add(-time.Second)
		r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a"), tier("b"), tier("c")},
			[]ClosedSession{
				{Tier: "a", ScaleSetID: 1, ClosedAt: closed, Owed: true, Runner: "last"},
				{Tier: "b", ScaleSetID: 1, ClosedAt: closed, Owed: true, Tried: true},
				{Tier: "c", ScaleSetID: 1, ClosedAt: closed, Owed: true},
			})
		for _, label := range []string{"a", "b", "c"} {
			r.sessionOpened(label, 1, time.Now(), func() { go r.declines(label, false) },
				inspectorFunc(func(string) (RunnerState, error) { return RunnerState{Present: true}, nil }))
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.run(ctx)
		}()
		time.Sleep(gapRunnerPatience + 2*time.Minute)

		if !r.hasTried("a") || !r.hasTried("b") || r.hasTried("c") {
			t.Errorf("tried a: %v, b: %v, c: %v, want the first two", r.hasTried("a"), r.hasTried("b"), r.hasTried("c"))
		}
		stop()
		<-done
	})
}

// A PLACED TIER WITH WORK OF ITS OWN leaves the order with its place, and one with no count of jobs
// waits its turn there as any does.
func TestThePlacedTiersRecordInTheOrder(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		pass  func(l *Listener) error
		waits bool
	}{
		"work of its own": {pass: func(l *Listener) error {
			_, err := l.buyForGap(t.Context(), true, l.admission(t.Context()))

			return err
		}},
		"no count": {waits: true, pass: func(l *Listener) error { return l.answerGapUncounted(t.Context()) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ours, ahead := tierOf("our-tier", 4), tierOf("tier-ahead", 4)
			ours.Memory, ahead.Memory = config.GiB, config.GiB
			log, listeners := fairListeners(t, []config.Tier{ours, ahead},
				alloc.Limits{MaxVCPU: 32, MaxMemory: 64 * config.GiB}, []alloc.NodeRegistration{host("host", 6)})
			l := listeners[0]
			l.gap = newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{ours}, nil)
			l.gap.sessionOpened(ours.Label, 1, time.Now(), func() {}, nil)
			l.gap.asked, l.gap.place = ours.Label, ours.Label
			waitingInOrder(l.order, waiterAt{ahead.Label, listeners[1].admission(t.Context())})
			if !c.waits {
				l.order.waitsForGap(ours.Label, l.admission(t.Context()))
			}

			if err := c.pass(l); err != nil {
				t.Fatal(err)
			}

			waiter, waits := l.order.waiting[ours.Label]
			if waits != c.waits || waiter.gap != c.waits || l.gap.placed(ours.Label) != c.waits {
				t.Errorf("waits: %v (%+v), placed: %v, want %v", waits, waiter, l.gap.placed(ours.Label), c.waits)
			}
			if got := startedTiers(log)[ours.Label]; got != 0 {
				t.Errorf("started %d ahead of the tier that waited first", got)
			}
		})
	}
}

// ANOTHER TIER'S ANSWER IS NOT THE ASKED ONE'S, which has still to look.
func TestThePlacedTiersAnswerLeavesTheAskOpen(t *testing.T) {
	t.Parallel()

	r := newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a"), tier("b")}, nil)
	r.asked, r.place = "a", "b"
	r.declines("b", true)

	if r.asked != "a" {
		t.Errorf("asked %q, want the ask of the tier that has not answered kept", r.asked)
	}

	r.declines("a", true)

	if r.asked != "" {
		t.Errorf("asked %q once it answered, want none", r.asked)
	}
}

// ONLY THE RECOVERY'S OWN RUNNERS ARE GIVEN BACK, and never the one it still keeps or one of a job's.
func TestOnlyARunnerGivenBackIsRetired(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, []config.Tier{tier("a")})
	l := NewListener(a, "a", &fakeSession{}, WithRunner(&holderRunner{a: a}))
	if err := l.reconcilePool(t.Context(), 3); err != nil {
		t.Fatal(err)
	}

	runners, err := a.PoolRunners(t.Context(), "a")
	if err != nil || len(runners) != 3 {
		t.Fatalf("the pool holds %v, %v, want three", runners, err)
	}

	back, kept, jobs := runners[0].LeaseID, runners[1].LeaseID, runners[2].LeaseID
	l.gap = newGapRecovery(slog.New(slog.DiscardHandler), "acme", []config.Tier{tier("a")}, nil)
	l.gap.own[back], l.gap.own[kept] = "a", "a"
	l.gap.bought, l.gap.buyer, l.gap.kept = kept, "a", true

	l.retireGivenBack(t.Context())

	left, err := a.PoolRunners(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}

	got := make([]string, 0, len(left))
	for i := range left {
		got = append(got, left[i].LeaseID)
	}

	want := []string{kept, jobs}
	slices.Sort(got)
	slices.Sort(want)

	if !slices.Equal(got, want) {
		t.Errorf("the pool holds %v, want %v", got, want)
	}
}

// WHAT WAITS UNREAD IS NOT ROOM TO COME, so a tier that could not read it takes no place.
func TestAnUnreadOrderPromisesNoRoom(t *testing.T) {
	t.Parallel()

	a := newAllocator(t, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, []config.Tier{tier("a")})
	l := NewListener(a, "a", &fakeSession{})
	ctx, stop := context.WithCancel(t.Context())

	if _, ok, grows := l.gapTurn(ctx, alloc.TierAdmission{}); !ok || !grows {
		t.Fatalf("an empty deployment answers %v, room %v, want both", ok, grows)
	}
	stop()

	if _, ok, grows := l.gapTurn(ctx, alloc.TierAdmission{}); ok || grows {
		t.Errorf("an unread order answers %v, room %v, want neither", ok, grows)
	}
}

// GITHUB'S NAMES DIFFER IN NO WAY BY THEIR CASE, so one recorded in another is the same target.
func TestAServedTargetIsFoundInAnyCase(t *testing.T) {
	t.Parallel()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := db.RecordScaleSet(t.Context(), state.ScaleSetRecord{Target: "AcMe", RunnerGroup: "billet", Label: "a", ID: 1}); err != nil {
		t.Fatal(err)
	}

	s := &Server{gapStore: newGapWorld(t), completionStore: db}
	if got := s.servedTargets(t.Context()); len(got) != 1 || !got["acme"] {
		t.Errorf("served %v, want acme", got)
	}
}

// A RECOVERY THAT IS OVER FORGETS WHAT IT TRIED, so a stop in the next one does not record it.
func TestTheNextRecoveryBeginsWithNothingTried(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		r := newGapRecovery(slog.New(slog.DiscardHandler), "acme",
			[]config.Tier{tier("a"), tier("b"), tier("c")}, nil)
		opens := func(label string, starts bool) {
			r.sessionOpened(label, 1, time.Now(), func() {
				go func() {
					if r.claims(label) {
						r.buys(label, "of-"+label)
						r.launchBegan("of-" + label)
						r.launchOver(label, "of-"+label, starts)
					}
				}()
			}, inspectorFunc(func(string) (RunnerState, error) { return RunnerState{Present: true, Online: true}, nil }))
		}
		opens("a", false)
		opens("b", true)

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.run(ctx)
		}()
		time.Sleep(gapOpenPatience + 3*time.Minute)

		if !r.hasTried("a") {
			t.Fatal("the first tier's failure is not recorded, so nothing here could be forgotten")
		}

		opens("c", true)
		time.Sleep(gapQuiet / 2)

		if r.hasTried("a") {
			t.Error("what the last recovery tried is still recorded in the next")
		}
		stop()
		<-done
	})
}

// A RECOVERY'S WAIT THAT ENDED IS NOT TAKEN UP by the next one, though it had stepped out of the line.
func TestANewRecoverysWaitKeepsNothingOfTheLast(t *testing.T) {
	t.Parallel()

	first := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	q := newAdmissionQueue(config.AdmissionFair)
	gapWaits(q, alloc.TierAdmission{CanGrow: true, At: first})
	q.steppedOut("ours")
	q.leavesGap("ours")
	gapWaits(q, alloc.TierAdmission{CanGrow: true, At: first.Add(time.Hour)})

	if got := q.waiting["ours"].refused; !got.Equal(first.Add(time.Hour)) {
		t.Errorf("the next recovery's wait was refused first at %v, want its own first refusal", got)
	}
}

func (r *gapRecovery) hasTried(tier string) bool { return r.leaves(tier).Tried }

func (r *gapRecovery) owes(tier string) (bool, string) {
	left := r.leaves(tier)

	return left.Owed, left.Runner
}
