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
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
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
	// finds are names it finds and its list leaves out, as one launched since the list was taken.
	finds map[string]bool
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
	says, hang, finds := h.says[name], h.hangs[name], h.finds[name]
	h.mu.Unlock()

	if hang != nil {
		<-hang
	}

	if says != nil {
		return nil, false, says
	}

	if finds {
		return &provider.Instance{ID: name, Name: name, Running: true}, true, nil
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
	// quarantineUnread, computesUnread and leaseUnread fail the other reads alone.
	quarantineUnread, computesUnread, leaseUnread error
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
	if l.quarantineUnread != nil {
		return nil, l.quarantineUnread
	}

	ids, err := l.Allocator.QuarantinedLeaseIDs(ctx, node)
	if l.afterRead != nil {
		l.afterRead()
	}

	return ids, err
}

func (l *reportingLedger) OpenWorkspaceComputeIDs(context.Context, string) (map[string]workspace.Kind, error) {
	return l.computes, l.computesUnread
}

func (l *reportingLedger) Lease(ctx context.Context, leaseID string) (*alloc.Lease, error) {
	if l.leaseUnread != nil {
		return nil, l.leaseUnread
	}

	return l.Allocator.Lease(ctx, leaseID)
}

// count is how many reports were taken, so a test reads the one its own look made.
func (l *reportingLedger) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()

	return len(l.reported)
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
		says  error
		finds bool
		here  bool
	}{
		"its guest may still run": {says: errJailGone, here: true},
		"it is found":             {finds: true, here: true},
		"it is not there":         {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, ledger, r, lease := leftBehind(t, config.ProviderDocker)
			compute := strings.Repeat("a", workspace.IDLength)
			ledger.computes = map[string]workspace.Kind{compute: workspace.KindWorkspace}
			p.say(provider.InstanceName(lease.ID), tc.says)
			p.say(provider.InstanceName(compute), tc.says)
			p.finds = map[string]bool{provider.InstanceName(lease.ID): tc.finds, provider.InstanceName(compute): tc.finds}

			var want []string
			if tc.here {
				want = slices.Sorted(slices.Values([]string{lease.ID, compute}))
			}

			for what, run := range map[string]func(context.Context) error{"a recovery": r.Recover, "a sweep": r.Sweep} {
				before := ledger.count()

				if err := run(t.Context()); err != nil {
					t.Fatalf("%s: %v", what, err)
				}

				if n := ledger.count(); n != before+1 {
					t.Fatalf("%s made %d reports, want one", what, n-before)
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

			// WHAT A DRAIN AND THE IDLE POWER POLICY ASK, of one found too, which nothing here holds.
			if r.Holding() != tc.here || r.Idle() == tc.here {
				t.Errorf("the node says holding %v and idle %v with a guest still here %v", r.Holding(), r.Idle(), tc.here)
			}

			// AND ONLY WHAT IS NOT PROVED GONE IS COUNTED AS THAT.
			untold := tc.says != nil

			if s := r.InventoryState(); !s.Known || s.Unreported != 0 ||
				untold && s.Untold != len(want) || !untold && s.Untold != 0 {
				t.Errorf("the node's state is %+v, want %d reported here, untold %v, and nothing unreported", s, len(want), untold)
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
	if _, ok := charged[lease.ID]; err != nil || !ok {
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

	// WHAT WAS CHARGED WHEN IT LAST COULD BE READ IS STILL ASKED ABOUT, whichever read fails now, so the host
	// is not called idle over a control plane that stopped answering.
	for what, fail := range map[string]*error{
		"the launched set": &ledger.unread, "the quarantined set": &ledger.quarantineUnread,
		"the workspace computes": &ledger.computesUnread,
	} {
		*fail = errors.New(what + " could not be read")
		before := ledger.count()

		if err := r.Sweep(t.Context()); err != nil {
			t.Fatalf("Sweep: %v", err)
		}

		if ledger.count() != before {
			t.Errorf("%s unread, and a report was sent", what)
		}

		if s := r.InventoryState(); s.Untold != 1 || s.Unreported == 0 || !r.Holding() {
			t.Errorf("%s unread: the node's state is %+v and holding %v, want its guest still waited for", what, s, r.Holding())
		}

		*fail = nil
	}
}

// A CACHE SESSION IS CLOSED ON ITS COMPUTE'S ABSENCE, which neither a list that leaves out a guest that may
// run nor charges nobody could read is (#2574); and one is closed once the guest is gone.
func TestACacheSessionOutlivesAListItsGuestIsNotIn(t *testing.T) {
	t.Parallel()

	service, _, _ := testCacheService(t, provider.TrustTrusted)
	p, ledger, r, lease := leftBehind(t, config.ProviderDocker, WithCacheService(service))
	name := provider.InstanceName(lease.ID)

	credentials, err := service.Prepare(name, provider.TrustTrusted)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	open := func() bool {
		service.mu.Lock()
		defer service.mu.Unlock()

		session := service.byToken[credentials.Token]

		return session != nil && !session.closing.Load()
	}

	if !open() {
		t.Fatal("no session is open, so this proves nothing")
	}

	p.say(name, errJailGone)

	ledger.unread = errors.New("the control plane did not answer")
	if err := r.Recover(t.Context()); err == nil || !open() {
		t.Errorf("a recovery that read no charges answered %v, session open %v; want its error and the session", err, open())
	}

	ledger.unread = nil
	if err := r.Recover(t.Context()); err != nil || !open() {
		t.Errorf("a recovery of a guest that may run answered %v, session open %v; want the session kept", err, open())
	}

	p.say(name, nil)

	if err := r.Recover(t.Context()); err != nil || open() {
		t.Errorf("a recovery once the guest is gone answered %v, session open %v; want it closed", err, open())
	}
}

// AND A HOME IS LET GO OF ON THE SAME ACCOUNT, for a compute the ledger no longer charges whose guest may run.
func TestAHomeOutlivesAListItsGuestIsNotIn(t *testing.T) {
	t.Parallel()

	homes := &recordingHomes{}
	records := filepath.Join(t.TempDir(), "homes")
	p, _, r, _ := leftBehind(t, config.ProviderDocker,
		WithHomes(map[string]HomeAttacher{config.HomesCephFS: homes}, records))
	compute := strings.Repeat("c", workspace.IDLength)
	req := agentauth.HomeRequest{Backend: config.HomesCephFS, Owner: agentauth.Owner{Org: 42, User: 7}}

	if err := r.recordHome(compute, req, "cephfs homes/billet"); err != nil {
		t.Fatal(err)
	}

	p.passed = map[string]error{provider.InstanceName(compute): errJailGone}

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if _, detached := homes.seen(); len(detached) != 0 {
		t.Errorf("a sweep let go of %v, the home of a guest that may run", detached)
	}

	p.passed = nil

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if _, detached := homes.seen(); len(detached) != 1 {
		t.Errorf("a sweep let go of %v once the guest was gone, want its home", detached)
	}
}

// A ROUND ENDS WITHIN ITS BUDGET HOWEVER MANY QUESTIONS HANG, and every one of them stays reported.
func TestARoundOfHangingFindsEnds(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := leftBehind(t, config.ProviderDocker)
	r.unlistedAskBound = 100 * time.Millisecond

	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })

	ledger.computes = map[string]workspace.Kind{}
	want := []string{lease.ID}
	p.hangs = map[string]chan struct{}{provider.InstanceName(lease.ID): hang}

	for _, c := range "abcdef0" {
		id := strings.Repeat(string(c), workspace.IDLength)
		ledger.computes[id] = workspace.KindWorkspace
		p.hangs[provider.InstanceName(id)] = hang
		want = append(want, id)
	}

	slices.Sort(want)

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if got := ledger.last(t); !slices.Equal(got, want) {
		t.Errorf("reported %v, want every one of %v", got, want)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	// THREE OF THEIR BOUNDS IS THE ROUND'S, so the rest are never asked.
	if len(p.asked) >= len(want) {
		t.Errorf("asked about %d of %d computes, each to its own bound, want the round to end first", len(p.asked), len(want))
	}
}

// A FIND THAT HANGS COSTS ITS OWN COMPUTE'S CAPACITY AND NO OTHER'S, and is not asked again beside itself.
func TestAFindThatHangsHoldsOnlyItsOwnCompute(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := leftBehind(t, config.ProviderDocker)
	// LONG ENOUGH FOR THE OTHER'S ANSWER on a loaded machine; only the one that hangs waits it out.
	r.unlistedAskBound = 2 * time.Second

	gone := assignedLease(t, ledger.Allocator)
	if err := ledger.Bind(t.Context(), gone.ID, gone.Epoch, r.node); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	if err := ledger.Advance(t.Context(), gone.ID, gone.Epoch, alloc.PhaseLaunching); err != nil {
		t.Fatalf("Advance: %v", err)
	}

	hung := provider.InstanceName(lease.ID)
	release := make(chan struct{})
	letGo := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo)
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

	letGo()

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

	p, ledger, r, lease := leftBehind(t, config.ProviderDocker)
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

	// WHOSE IT IS UNREAD IS NOT NOTHING HERE EITHER.
	ledger.leaseUnread = errors.New("the control plane did not answer")
	if err := r.Destroy(t.Context(), lease.RequestID+1000); !errors.Is(err, ledger.leaseUnread) {
		t.Errorf("a destroy with the lease unread answered %v, want could-not-tell", err)
	}

	ledger.leaseUnread = nil
	p.say(name, nil)
	p.finds = map[string]bool{name: true}

	if err := r.Destroy(t.Context(), lease.RequestID); err == nil {
		t.Error("a destroy of a guest the backend has and this process does not hold answered done")
	}

	p.finds = nil

	if err := r.Destroy(t.Context(), lease.RequestID); err != nil {
		t.Errorf("a destroy once the guest is gone answered %v", err)
	}
}

// RULES COME OFF ONLY A GUEST PROVED GONE (#2574): egress is told of each guest it holds rules of whether
// it runs, its backend asked about one no list shows, whatever the ledger charges.
func TestEgressKeepsTheRulesOfAGuestNoListShows(t *testing.T) {
	t.Parallel()

	eg := &fakeEgressHost{booked: []string{"billet-runs", "billet-found", "billet-gone"}}
	p, ledger, r, _ := leftBehind(t, config.ProviderDocker, WithEgress(eg, false))
	p.say("billet-runs", errJailGone)
	p.finds = map[string]bool{"billet-found": true}
	ledger.unread = errors.New("the control plane did not answer")

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if len(eg.reconciled) != 1 || !eg.reconciled[0]["billet-runs"] ||
		!eg.reconciled[0]["billet-found"] || eg.reconciled[0]["billet-gone"] {
		t.Errorf("egress was told %v runs, want billet-runs and billet-found, and not billet-gone", eg.reconciled)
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

	// ONE IT DID READ, beside them.
	live := strings.Repeat("d", workspace.IDLength)
	ledger.computes = map[string]workspace.Kind{live: workspace.KindWorkspace}
	p.live = map[string]*provider.Instance{provider.InstanceName(live): stillHere(provider.InstanceName(live))}

	want := slices.Sorted(slices.Values([]string{lease.ID, uncharged, live}))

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

	// AND AGAIN, for a wait that lasts hours.
	r.unlisted.said = r.now().Add(-unlistedSaidEvery)

	if err := r.Tend(t.Context()); err != nil || strings.Count(logged.String(), "\n") != 2 {
		t.Errorf("Tend = %v and said %q, want it named again after %s", err, logged.String(), unlistedSaidEvery)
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
	p.finds = map[string]bool{name: true}

	if err := r.Tend(t.Context()); err != nil || !r.Holding() {
		t.Errorf("Tend = %v and holding %v of a guest its backend has", err, r.Holding())
	}

	p.finds = nil

	if err := r.Tend(t.Context()); err != nil || r.Holding() {
		t.Errorf("Tend = %v and holding %v once the guest has ended", err, r.Holding())
	}
}

// A JOB NO LIST SHOWED THAT IS LISTED AGAIN IS TAKEN UP (#2574), as once its chroot base is mounted again,
// which is what an operator is told to do: its lease is still open, so nothing else here holds it. Until it
// is taken up it is waited for, and a destroy of it is could-not-tell.
func TestAJobListedAgainIsTakenUp(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := leftBehind(t, config.ProviderDocker)
	name := provider.InstanceName(lease.ID)
	p.say(name, errJailGone)

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	// ITS JAIL IS BACK, and the ledger does not answer for its lease yet.
	p.say(name, nil)
	p.live = map[string]*provider.Instance{name: stillHere(name)}
	ledger.leaseUnread = errors.New("the control plane did not answer")

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if !r.Holding() || r.HoldsInCustodyForTest(lease.ID) {
		t.Errorf("holding %v and in custody %v, want it waited for and not taken up yet", r.Holding(),
			r.HoldsInCustodyForTest(lease.ID))
	}

	if s := r.InventoryState(); s.Untold != 0 {
		t.Errorf("%d computes are said not proved gone, of one its host lists", s.Untold)
	}

	ledger.leaseUnread = nil

	if err := r.Destroy(t.Context(), lease.RequestID); !errors.Is(err, errUnheld) {
		t.Errorf("a destroy of it answered %v, want could-not-tell", err)
	}

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if !r.HoldsInCustodyForTest(lease.ID) || r.unheld(lease.ID) || len(p.destroyed) != 0 {
		t.Errorf("in custody %v, still unheld %v, destroyed %v; want it held and left to run",
			r.HoldsInCustodyForTest(lease.ID), r.unheld(lease.ID), p.destroyed)
	}

	// ITS JAIL GOES AGAIN UNDER THE PROCESS THAT HOLDS IT, and it stays counted between two sweeps.
	p.live = nil
	p.say(name, errJailGone)

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if err := r.Tend(t.Context()); err != nil {
		t.Logf("Tend: %v", err)
	}

	if s := r.InventoryState(); s.Untold != 1 || !r.HoldsInCustodyForTest(lease.ID) {
		t.Errorf("%d computes are said not proved gone and in custody %v, want the one that is held here", s.Untold,
			r.HoldsInCustodyForTest(lease.ID))
	}

	// AND A DRAIN ENDS once it is back and has stopped.
	p.say(name, nil)
	p.live = map[string]*provider.Instance{name: {ID: name, Name: name, Ended: true}}

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if err := r.Tend(t.Context()); err != nil || r.Holding() {
		t.Errorf("Tend = %v and holding %v once the job has ended", err, r.Holding())
	}
}

// AN ASKER THAT RUNS OUT OF TIME LEAVES THE QUESTION TO THE OTHERS, and an answer that is here is taken.
func TestAnAskerOutOfTimeEndsNoQuestion(t *testing.T) {
	t.Parallel()

	p, _, r, lease := leftBehind(t, config.ProviderDocker)
	name := provider.InstanceName(lease.ID)

	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		p.hangs = map[string]chan struct{}{name: hold}

		short, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		if _, _, err := r.askUnlisted(short, name); !errors.Is(err, errUnlistedNoAnswer) {
			t.Errorf("an asker out of time was answered %v", err)
		}

		answered := make(chan error, 1)
		go func() {
			_, _, err := r.askUnlisted(t.Context(), name)
			answered <- err
		}()

		synctest.Wait()

		if len(answered) != 0 {
			t.Fatalf("another asker was answered %v with the question's own time not up", <-answered)
		}

		close(hold)

		if err := <-answered; err != nil {
			t.Errorf("another asker was answered %v, want the backend's answer", err)
		}
	})
}

// ONLY SUCH A JOB: one that is listed with its lease open and was never missing is its launch's.
func TestAListedOpenLeaseIsNotTakenUp(t *testing.T) {
	t.Parallel()

	p, _, r, lease := leftBehind(t, config.ProviderDocker)
	name := provider.InstanceName(lease.ID)
	p.live = map[string]*provider.Instance{name: stillHere(name)}

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if r.HoldsInCustodyForTest(lease.ID) {
		t.Error("a sweep took up a job it had never missed")
	}
}

// A SWEEP READS A COPY OF WHAT WAS UNACCOUNTED FOR, since a drain tends on another goroutine and forgets
// one its backend says is gone: a map read as another goroutine writes it ends the process. The drain's
// tend runs here between the sweep's unlock and its read, so a map the two share has lost the job by
// then, and the sweep, whose list shows that job, would no longer hold a drain for it.
func TestATendInTheMiddleOfASweepTakesNothingFromIt(t *testing.T) {
	t.Parallel()

	_, _, r, lease := leftBehind(t, config.ProviderDocker)
	r.unlisted.untold = map[string]error{lease.ID: errUnheld}

	// WHAT THE LIST COULD NOT PROVE ENDED IS SAID AFTER THE UNLOCK and before the read.
	met, tended := false, false
	r.log = slog.New(&onRecord{Handler: slog.DiscardHandler, run: func() {
		if met {
			return
		}
		met = true

		done := make(chan error, 1)
		go func() { done <- r.Tend(t.Context()) }()

		if err := <-done; err != nil {
			t.Errorf("Tend: %v", err)
		}

		tended = !r.unheld(lease.ID)
	}})

	listed := []*provider.Instance{{ID: "one", Name: provider.InstanceName(lease.ID), Running: true}}
	unproved := map[string]error{provider.InstanceName(strings.Repeat("b", len(lease.ID))): errJailGone}

	if _, _, err := r.accounted(t.Context(), listed, unproved); err != nil {
		t.Fatalf("accounted: %v", err)
	}

	if !tended {
		t.Fatal("the drain's tend did not forget the job in the middle of the sweep, so nothing met")
	}

	if !r.unheld(lease.ID) {
		t.Error("the sweep lost a job its list shows to a tend that ran as it read")
	}
}

// onRecord runs run at each record and keeps none.
type onRecord struct {
	slog.Handler
	run func()
}

func (h *onRecord) Enabled(context.Context, slog.Level) bool { return true }

func (h *onRecord) Handle(context.Context, slog.Record) error {
	h.run()

	return nil
}

// A WORKSPACE NO LIST SHOWS IS REPORTED AND NOT WAITED FOR (ADR-017): it outlives this process as one its
// list shows does, and a drain that waited for it would wait until its owner ended it.
func TestADrainDoesNotWaitForAWorkspaceNoListShows(t *testing.T) {
	t.Parallel()

	p, ledger, r, _ := leftBehind(t, config.ProviderDocker)
	compute := strings.Repeat("a", workspace.IDLength)
	ledger.computes = map[string]workspace.Kind{compute: workspace.KindWorkspace}
	p.say(provider.InstanceName(compute), errJailGone)

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if got := ledger.last(t); !slices.Equal(got, []string{compute}) || r.InventoryState().Untold != 1 {
		t.Fatalf("reported %v with %d untold, want the workspace's compute", got, r.InventoryState().Untold)
	}

	if r.Holding() {
		t.Error("a drain waits for a workspace, which only its owner ends")
	}
}

// THE HOST'S RULES AROUND WORKSPACES ARE KEPT FOR ONE NO LIST SHOWS, whose backend is given its name.
func TestAWorkspaceNoListShowsIsKept(t *testing.T) {
	t.Parallel()

	p, ledger, r, _ := leftBehind(t, config.ProviderDocker)
	keeper := &unseenKeeper{jaillessHost: p}
	r.provider = keeper

	compute := strings.Repeat("a", workspace.IDLength)
	ledger.computes = map[string]workspace.Kind{compute: workspace.KindWorkspace}
	p.say(provider.InstanceName(compute), errJailGone)

	for what, run := range map[string]func(context.Context) error{"a sweep": r.Sweep, "a recovery": r.Recover} {
		keeper.kept = nil

		if err := run(t.Context()); err != nil {
			t.Fatalf("%s: %v", what, err)
		}

		if !slices.Equal(keeper.kept, []string{provider.InstanceName(compute)}) {
			t.Errorf("%s kept %v, want the workspace no list shows", what, keeper.kept)
		}
	}
}

// unseenKeeper is a jaillessHost that keeps workspaces.
type unseenKeeper struct {
	*jaillessHost
	kept []string
}

func (h *unseenKeeper) KeepWorkspaces(_ context.Context, running []*provider.Instance) {
	for _, inst := range running {
		h.kept = append(h.kept, inst.Name)
	}
}

// TWO ASKERS OF ONE COMPUTE GET ONE ANSWER, neither told there is none while the other's is on its way: a
// drain asks as it waits, and the control plane may ask then too.
func TestTwoAskersShareOneAnswer(t *testing.T) {
	t.Parallel()

	p, _, r, lease := leftBehind(t, config.ProviderDocker)
	name := provider.InstanceName(lease.ID)

	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		p.hangs = map[string]chan struct{}{name: hold}

		answers := make(chan error, 2)
		for range 2 {
			go func() {
				_, _, err := r.askUnlisted(t.Context(), name)
				answers <- err
			}()
		}

		synctest.Wait()

		if len(answers) != 0 {
			t.Fatalf("an asker was answered %v while the backend had said nothing", <-answers)
		}

		close(hold)

		for range 2 {
			if err := <-answers; err != nil {
				t.Errorf("an asker was answered %v, want the backend's answer", err)
			}
		}
	})

	if len(p.asked) != 1 {
		t.Errorf("the backend was asked %d times, want once", len(p.asked))
	}
}

// NOR IS ANYTHING WAITED FOR WHILE WHAT IS CHARGED HAS NEVER BEEN READ: it may be a workspace's, and no
// recovery has succeeded, so the stop that ends then is not recorded as a drain.
func TestNothingUnknownIsWaitedForBeforeTheChargesAreRead(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := leftBehind(t, config.ProviderDocker)
	p.passed = map[string]error{provider.InstanceName(lease.ID): errJailGone}
	ledger.unread = errors.New("the control plane did not answer")

	if err := r.Recover(t.Context()); err == nil || r.InventoryState().Untold != 1 {
		t.Fatalf("a recovery that read no charges answered %v with %d untold", err, r.InventoryState().Untold)
	}

	if r.Holding() || r.Idle() {
		t.Errorf("holding %v and idle %v, want neither", r.Holding(), r.Idle())
	}

	ledger.unread = nil

	if err := r.Recover(t.Context()); err != nil || !r.Holding() {
		t.Errorf("Recover = %v and holding %v, want the job waited for once it is known to be one", err, r.Holding())
	}
}

// A QUESTION THAT NEVER RETURNS IS WAITED FOR UNTIL ITS OWN TIME IS UP, by an asker with no deadline too, as
// a destroy the control plane asked is, and by the next one not at all.
func TestAHungQuestionHoldsNoAskerPastItsTime(t *testing.T) {
	t.Parallel()

	p, _, r, lease := leftBehind(t, config.ProviderDocker)
	name := provider.InstanceName(lease.ID)

	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		defer close(hold)

		p.hangs = map[string]chan struct{}{name: hold}

		for _, want := range []time.Duration{unlistedAskTimeout, 0} {
			began := time.Now()
			answered := make(chan error, 1)

			go func() {
				_, _, err := r.askUnlisted(t.Context(), name)
				answered <- err
			}()

			time.Sleep(want)
			synctest.Wait()

			if len(answered) != 1 {
				t.Fatalf("an asker still waits %s after it asked, want its answer by %s", time.Since(began), want)
			}

			if err := <-answered; !errors.Is(err, errUnlistedNoAnswer) {
				t.Errorf("an asker was answered %v, want none in time", err)
			}
		}
	})
}
