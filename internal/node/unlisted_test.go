package node

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspace"
)

var errJailGone = errors.New("its jail is gone and its cgroup still holds a process")

// jaillessHost is a backend that lists only what fakeProvider holds and answers a find of a name in says
// with what it says, as Firecracker does of a VMM whose jail was taken from under it.
type jaillessHost struct {
	*fakeProvider

	mu   sync.Mutex
	says map[string]error
	// hangs are names whose find returns only once the channel is closed, whatever its context says.
	hangs map[string]chan struct{}
	asked []string
	// passed is what its List answers for beside what it could not prove ended.
	passed map[string]error
}

func (h *jaillessHost) List(ctx context.Context) ([]*provider.Instance, error) {
	instances, err := h.fakeProvider.List(ctx)
	if err == nil && len(h.passed) > 0 {
		err = &provider.UnprovedError{Why: h.passed}
	}

	return instances, err
}

func (h *jaillessHost) Find(ctx context.Context, name string) (*provider.Instance, bool, error) {
	h.mu.Lock()
	h.asked = append(h.asked, name)
	says, hang := h.says[name], h.hangs[name]
	h.mu.Unlock()

	if hang != nil {
		<-hang
	}

	if says != nil {
		return nil, false, says
	}

	return h.fakeProvider.Find(ctx, name)
}

func (h *jaillessHost) say(name string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.says == nil {
		h.says = map[string]error{}
	}

	h.says[name] = err
}

func (h *jaillessHost) askedOf(name string) int {
	h.mu.Lock()
	defer h.mu.Unlock()

	n := 0
	for _, a := range h.asked {
		if a == name {
			n++
		}
	}

	return n
}

// reportingLedger records every inventory reported, and fails or watches the reads of what is charged.
type reportingLedger struct {
	*alloc.Allocator

	mu       sync.Mutex
	reported [][]string
	unread   error
	// afterRead runs once the launched or the quarantined leases were read, whichever is read first.
	afterRead func()
	computes  map[string]workspace.Kind
}

func (l *reportingLedger) Reconcile(ctx context.Context, node string, running []string, at time.Time) (int, error) {
	l.mu.Lock()
	l.reported = append(l.reported, slices.Sorted(slices.Values(running)))
	l.mu.Unlock()

	return l.Allocator.Reconcile(ctx, node, running, at)
}

func (l *reportingLedger) LaunchedLeaseIDs(ctx context.Context, node string) (map[string]bool, error) {
	if l.unread != nil {
		return nil, l.unread
	}

	ids, err := l.Allocator.LaunchedLeaseIDs(ctx, node)
	if l.afterRead != nil {
		l.afterRead()
	}

	return ids, err
}

func (l *reportingLedger) QuarantinedLeaseIDs(ctx context.Context, node string) (map[string]bool, error) {
	ids, err := l.Allocator.QuarantinedLeaseIDs(ctx, node)
	if l.afterRead != nil {
		l.afterRead()
	}

	return ids, err
}

func (l *reportingLedger) OpenWorkspaceComputeIDs(context.Context, string) (map[string]workspace.Kind, error) {
	return l.computes, nil
}

func (l *reportingLedger) last(t *testing.T) []string {
	t.Helper()

	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.reported) == 0 {
		t.Fatal("nothing was reported")
	}

	return l.reported[len(l.reported)-1]
}

// leftBehind is a host with a job an earlier process launched, and the runner of the process after it.
func leftBehind(t *testing.T, kind config.ProviderKind, opts ...Option) (*jaillessHost, *reportingLedger, *Runner, *alloc.Lease) {
	t.Helper()

	p := &jaillessHost{fakeProvider: &fakeProvider{kind: kind}}

	a, host := newAllocatorWithHost(t)
	if kind == config.ProviderEC2 {
		a, host = newAllocatorWithEC2Host(t)
	}

	ledger := &reportingLedger{Allocator: a}

	lease := assignedLease(t, a)
	if err := a.Bind(t.Context(), lease.ID, lease.Epoch, host); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	for _, phase := range []alloc.Phase{alloc.PhaseLaunching, alloc.PhaseOnline} {
		if err := a.Advance(t.Context(), lease.ID, lease.Epoch, phase); err != nil {
			t.Fatalf("Advance: %v", err)
		}
	}

	return p, ledger, New(ledger, host, &fakeJIT{setID: 7}, p, nil, opts...), lease
}

// WHAT THE LEDGER CHARGES THIS HOST AND ITS LIST LEAVES OUT IS REPORTED UNLESS PROVED GONE (#2574): only
// "not there" leaves it out, whether a sweep, a recovery or a barrier asks, and it is never adopted.
func TestAComputeNoListShowsIsReportedUnlessProvedGone(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		says error
		here bool
	}{
		"its guest may still run": {says: errJailGone, here: true},
		"it is not there":         {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, ledger, r, lease := leftBehind(t, config.ProviderDocker)
			compute := strings.Repeat("a", workspace.IDLength)
			ledger.computes = map[string]workspace.Kind{compute: workspace.KindWorkspace}
			p.say(provider.InstanceName(lease.ID), tc.says)
			p.say(provider.InstanceName(compute), tc.says)

			var want []string
			if tc.here {
				want = slices.Sorted(slices.Values([]string{lease.ID, compute}))
			}

			for what, run := range map[string]func(context.Context) error{"a recovery": r.Recover, "a sweep": r.Sweep} {
				if err := run(t.Context()); err != nil {
					t.Fatalf("%s: %v", what, err)
				}

				if got := ledger.last(t); !slices.Equal(got, want) {
					t.Errorf("%s reported %v, want %v", what, got, want)
				}
			}

			got, err := r.Inventory(t.Context())
			slices.Sort(got)

			if err != nil || !slices.Equal(got, want) {
				t.Errorf("a barrier is told %v, %v, want %v", got, err, want)
			}

			if len(r.CustodyLeases()) != 0 {
				t.Errorf("the node took custody of %v, a guest it can neither watch nor stop", r.CustodyLeases())
			}

			// WHAT A DRAIN AND THE IDLE POWER POLICY ASK.
			if r.Holding() != tc.here || r.Idle() == tc.here {
				t.Errorf("the node says holding %v and idle %v with a guest still here %v", r.Holding(), r.Idle(), tc.here)
			}

			if s := r.InventoryState(); !s.Known || s.Untold != len(want) || s.Unreported != 0 {
				t.Errorf("the node's state is %+v, want %d untold and nothing unreported", s, len(want))
			}
		})
	}
}

// A LEASE QUARANTINED BETWEEN THE TWO READS IS IN ONE OF THEM: the launched set is read first.
func TestALeaseQuarantinedWhileChargesAreReadIsStillAskedAbout(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := leftBehind(t, config.ProviderDocker)
	p.say(provider.InstanceName(lease.ID), errJailGone)

	// BETWEEN THE TWO, whichever is read first: the other order finds it in neither.
	ledger.afterRead = sync.OnceFunc(func() {
		if err := ledger.ExpireForTest(t.Context(), lease.ID); err != nil {
			t.Errorf("ExpireForTest: %v", err)
		}

		if _, err := ledger.Reap(t.Context()); err != nil {
			t.Errorf("Reap: %v", err)
		}
	})

	charged, err := r.chargedHere(t.Context())
	if err != nil || !charged[lease.ID] {
		t.Fatalf("the ledger charges %v, %v, want %s in it", charged, err, lease.ID)
	}

	held, err := ledger.Allocator.QuarantinedLeaseIDs(t.Context(), r.node)
	if err != nil || !held[lease.ID] {
		t.Fatalf("the lease was not quarantined meanwhile (%v, %v), so this proves nothing", held, err)
	}

	// AND THE NEXT ROUND FINDS IT AMONG THE QUARANTINED.
	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if got := ledger.last(t); !slices.Equal(got, []string{lease.ID}) {
		t.Errorf("the sweep reported %v, want the quarantined lease", got)
	}
}

// NOTHING IS REPORTED WHILE WHAT IS CHARGED CANNOT BE READ (#2574), and nothing of a compute the list
// leaves out is let go of; it is counted, and forgotten once one is taken.
func TestAHostThatCannotReadItsChargesReportsNothing(t *testing.T) {
	t.Parallel()

	checkpoints := t.TempDir()
	p, ledger, r, lease := leftBehind(t, config.ProviderDocker, WithUsageCheckpoints(checkpoints))
	p.say(provider.InstanceName(lease.ID), errJailGone)

	kept := filepath.Join(checkpoints, provider.InstanceName(lease.ID)+checkpointSuffix)
	if err := os.WriteFile(kept, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	ledger.unread = errors.New("the control plane did not answer")

	if err := r.Recover(t.Context()); !errors.Is(err, ledger.unread) {
		t.Fatalf("Recover = %v, want the read that failed", err)
	}

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if len(ledger.reported) != 0 {
		t.Errorf("reported %v with no word of what is charged", ledger.reported)
	}

	if _, err := r.Inventory(t.Context()); !errors.Is(err, ledger.unread) {
		t.Errorf("a barrier is answered %v, want the read that failed", err)
	}

	if _, err := os.Stat(kept); err != nil {
		t.Errorf("the checkpoint of a compute nobody accounted for went: %v", err)
	}

	if s := r.InventoryState(); s.Unreported != 2 {
		t.Errorf("%d rounds went unreported, want 2", s.Unreported)
	}

	ledger.unread = nil

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if s := r.InventoryState(); s.Unreported != 0 || s.Untold != 1 {
		t.Errorf("the node's state is %+v once its report was taken", s)
	}

	if _, err := os.Stat(kept); err != nil {
		t.Errorf("the checkpoint of a compute that may still run went: %v", err)
	}
}

// A FIND THAT HANGS COSTS ITS OWN COMPUTE'S CAPACITY AND NO OTHER'S, and is not asked again beside itself.
func TestAFindThatHangsHoldsOnlyItsOwnCompute(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := leftBehind(t, config.ProviderDocker)
	r.unlistedAskBound = 50 * time.Millisecond

	gone := assignedLease(t, ledger.Allocator)
	if err := ledger.Bind(t.Context(), gone.ID, gone.Epoch, r.node); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	if err := ledger.Advance(t.Context(), gone.ID, gone.Epoch, alloc.PhaseLaunching); err != nil {
		t.Fatalf("Advance: %v", err)
	}

	hung := provider.InstanceName(lease.ID)
	release := make(chan struct{})
	p.hangs = map[string]chan struct{}{hung: release}

	for range 2 {
		if err := r.Sweep(t.Context()); err != nil {
			t.Fatalf("Sweep: %v", err)
		}

		if got := ledger.last(t); !slices.Equal(got, []string{lease.ID}) {
			t.Errorf("reported %v, want only the compute whose find hangs", got)
		}
	}

	if n := p.askedOf(hung); n != 1 {
		t.Errorf("asked %d times about a compute whose first find has not returned, want 1", n)
	}

	close(release)

	deadline := time.Now().Add(10 * time.Second)
	for {
		if err := r.Sweep(t.Context()); err != nil {
			t.Fatalf("Sweep: %v", err)
		}

		if len(ledger.last(t)) == 0 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("still reporting %v once its find answered that it is gone", ledger.last(t))
		}
	}
}

// A CLOUD'S LIST IS ITS ACCOUNT'S OWN RECORD: nothing more is asked of it, or of the ledger.
func TestACloudsListIsNotAskedAboutAgain(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := leftBehind(t, config.ProviderEC2)
	p.say(provider.InstanceName(lease.ID), errJailGone)
	ledger.unread = errors.New("not to be asked")

	if _, err := r.Inventory(t.Context()); err != nil {
		t.Fatalf("Inventory: %v", err)
	}

	if n := p.askedOf(provider.InstanceName(lease.ID)); n != 0 {
		t.Errorf("a cloud was asked %d times about a lease its list leaves out", n)
	}
}

// A LAUNCH UNDER WAY HERE IS STILL HERE, whatever its backend has made of it, and no question is asked.
func TestALaunchUnderWayIsReportedWithoutAQuestion(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := leftBehind(t, config.ProviderDocker)

	r.mu.Lock()
	if r.launching == nil {
		r.launching = map[string]*custody{}
	}
	r.launching[lease.ID] = &custody{}
	r.mu.Unlock()

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if got := ledger.last(t); !slices.Equal(got, []string{lease.ID}) {
		t.Errorf("reported %v, want the launch under way", got)
	}

	if n := p.askedOf(provider.InstanceName(lease.ID)); n != 0 {
		t.Errorf("asked %d times about a launch of this process's own", n)
	}
}

// A COMPLETION RELEASES NOTHING OF A GUEST THAT MAY STILL RUN HERE UNLISTED (#2574): its lease is reported
// as this node's, so "nothing here" would free it. Another request's is answered as ever, and its own is
// once its guest is gone.
func TestADestroyOfAnUnlistedComputeIsNotDoneUntilItIsGone(t *testing.T) {
	t.Parallel()

	p, _, r, lease := leftBehind(t, config.ProviderDocker)
	name := provider.InstanceName(lease.ID)
	p.say(name, errJailGone)

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if err := r.Destroy(t.Context(), lease.RequestID); !errors.Is(err, errJailGone) {
		t.Errorf("a destroy of a guest that may still run answered %v, want why it is not done", err)
	}

	if err := r.Destroy(t.Context(), lease.RequestID+1000); err != nil {
		t.Errorf("a destroy of another request answered %v, want nothing here", err)
	}

	p.say(name, nil)

	if err := r.Destroy(t.Context(), lease.RequestID); err != nil {
		t.Errorf("a destroy once the guest is gone answered %v", err)
	}
}

// RULES COME OFF ONLY A GUEST PROVED GONE (#2574): egress is told of each guest it holds rules of whether
// it runs, its backend asked about one no list shows, whatever the ledger charges.
func TestEgressKeepsTheRulesOfAGuestNoListShows(t *testing.T) {
	t.Parallel()

	eg := &fakeEgressHost{booked: []string{"billet-runs", "billet-gone"}}
	p, ledger, r, _ := leftBehind(t, config.ProviderDocker, WithEgress(eg, false))
	p.say("billet-runs", errJailGone)
	ledger.unread = errors.New("the control plane did not answer")

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if len(eg.reconciled) != 1 || !eg.reconciled[0]["billet-runs"] || eg.reconciled[0]["billet-gone"] {
		t.Errorf("egress was told %v runs, want billet-runs and not billet-gone", eg.reconciled)
	}
}

// WHAT THE LIST PASSED OVER IS REPORTED, CHARGED OR NOT (#2574), at a registration too, and what it did
// read is still judged: a host is refused for a guest of another name's whether or not its jail is there.
func TestWhatAListCouldNotProveEndedIsReported(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := leftBehind(t, config.ProviderDocker)
	uncharged := strings.Repeat("b", workspace.IDLength)
	p.passed = map[string]error{
		provider.InstanceName(lease.ID): errJailGone, provider.InstanceName(uncharged): errJailGone,
	}

	want := slices.Sorted(slices.Values([]string{lease.ID, uncharged}))

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if got := ledger.last(t); !slices.Equal(got, want) {
		t.Errorf("a sweep reported %v, want %v", got, want)
	}

	for what, ask := range map[string]func(context.Context) ([]string, error){
		"a registration": r.Instances, "a barrier": r.Inventory,
	} {
		got, err := ask(t.Context())
		slices.Sort(got)

		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s is told %v, %v, want %v", what, got, err, want)
		}
	}

	if n := p.askedOf(provider.InstanceName(lease.ID)); n != 0 {
		t.Errorf("asked %d times about what the list just answered for", n)
	}
}

// A DRAIN WAITS FOR A GUEST NO LIST SHOWS AND ENDS ONCE IT HAS, with no sweep running: Tend asks again.
// A process another replaced waits for none, however often it still looks.
func TestADrainWaitsForAGuestNoListShows(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := leftBehind(t, config.ProviderDocker)
	name := provider.InstanceName(lease.ID)
	p.say(name, errJailGone)

	look := func() {
		t.Helper()

		if err := r.Sweep(t.Context()); err != nil {
			t.Fatalf("Sweep: %v", err)
		}
	}

	look()

	// NAMED AS IT WAITS, WITH WHY, and not at every ask: an upgrade's drain has nobody watching it.
	var logged strings.Builder
	r.log = slog.New(slog.NewTextHandler(&logged, nil))

	for range 2 {
		if err := r.Tend(t.Context()); err != nil || !r.Holding() {
			t.Fatalf("Tend = %v and holding %v, want a guest that may still run waited for", err, r.Holding())
		}
	}

	if said := logged.String(); strings.Count(said, "\n") != 1 || !strings.Contains(said, name) ||
		!strings.Contains(said, errJailGone.Error()) {
		t.Errorf("a drain waiting for it says %q, want it named once with why", said)
	}

	r.Superseded()

	if r.Holding() {
		t.Error("a replaced process waits for a guest it never held")
	}

	ledger.unread = errTestSuperseded{}
	look()

	if r.Holding() {
		t.Error("a replaced process took the wait up again at its next look")
	}

	ledger.unread = nil
	look()

	if !r.Holding() {
		t.Fatal("the guest is not waited for, so its end proves nothing")
	}

	p.say(name, nil)

	if err := r.Tend(t.Context()); err != nil || r.Holding() {
		t.Errorf("Tend = %v and holding %v once the guest has ended", err, r.Holding())
	}
}
