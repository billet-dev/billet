package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspace"
)

var errJailGone = fmt.Errorf("its jail is gone and its cgroup still holds a process: %w", provider.ErrMayRun)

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
	// lists runs before its List answers.
	lists func() error
}

func (h *jaillessHost) List(ctx context.Context) ([]*provider.Instance, error) {
	h.mu.Lock()
	lists := h.lists
	h.mu.Unlock()

	if lists != nil {
		if err := lists(); err != nil {
			return nil, err
		}

		// ANSWERED HOWEVER LATE, as a backend that heeds no context does.
		ctx = context.WithoutCancel(ctx)
	}

	instances, err := h.fakeProvider.List(ctx)
	if err == nil && len(h.passed) > 0 {
		err = &provider.UnprovedError{Why: h.passed}
	}

	return instances, err
}

// listing has the backend run what it is given before it lists.
func (h *jaillessHost) listing(run func() error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.lists = run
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

// hang makes every find of name wait for until, and nil ends that for those asked from then on.
func (h *jaillessHost) hang(name string, until chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.hangs == nil {
		h.hangs = map[string]chan struct{}{}
	}

	h.hangs[name] = until
}

// found has the backend answer that it has name when it is asked for it, whatever its list says.
func (h *jaillessHost) found(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.finds == nil {
		h.finds = map[string]bool{}
	}

	h.finds[name] = true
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
	// beforeLease runs as a lease is asked for, and afterLease once it was read.
	beforeLease, afterLease func()
	computes                map[string]workspace.Kind
	// pair is leases it answers for beside the ledger's, which refuses a request its second.
	pair map[string]*alloc.Lease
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
	if l.beforeLease != nil {
		l.beforeLease()
	}

	if l.leaseUnread != nil {
		return nil, l.leaseUnread
	}

	if lease := l.pair[leaseID]; lease != nil {
		return lease, nil
	}

	lease, err := l.Allocator.Lease(ctx, leaseID)
	if l.afterLease != nil {
		l.afterLease()
	}

	return lease, err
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
// "not there" leaves it out, whether a sweep, a recovery or a barrier asks. Only a job that is found by its name is
// taken into custody (#2655), never a workspace.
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

			var held []string
			if tc.finds {
				held = []string{lease.ID}
			}

			if got := r.CustodyLeases(); !slices.Equal(got, held) {
				t.Errorf("the node took custody of %v, want %v", got, held)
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

	// A LIST THAT NAMES IT NO MORE SAYS NOTHING OF IT: its host is asked.
	p.passed = nil
	p.say(provider.InstanceName(compute), errListBroke)

	if err := errors.Join(r.Sweep(t.Context()), r.Tend(t.Context())); err != nil {
		t.Fatalf("Sweep and Tend: %v", err)
	}

	if _, detached := homes.seen(); len(detached) != 0 {
		t.Errorf("a sweep let go of %v before its host said that it is not there", detached)
	}

	p.say(provider.InstanceName(compute), nil)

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

	// MORE THAN ARE LET OUT AT ONCE, each round's bound long over before the last could be asked.
	for i := range 4 * maxRoundOut {
		id := fmt.Sprintf("%0*x", workspace.IDLength, i)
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

// A FIND THAT HANGS COSTS ITS OWN COMPUTE'S CAPACITY AND NO OTHER'S. Each sweep asks anew once
// the last question's time is up (#2655).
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

	if n := p.askedOf(hung); n != 2 {
		t.Errorf("asked %d times in two sweeps about a compute whose find does not return, want 2", n)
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

	p, _, r, lease := leftBehind(t, config.ProviderDocker)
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

		if _, err := r.askUnlisted(short, name); !errors.Is(err, errUnlistedNoAnswer) {
			t.Errorf("an asker out of time was answered %v", err)
		}

		answered := make(chan error, 1)
		go func() {
			_, err := r.askUnlisted(t.Context(), name)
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

// AN ANSWER OF BEFORE A LIST SHOWED THE JOB TAKES NOTHING FROM IT (#2655): a drain's question, asked while the
// sweep reads its list, comes back "gone" after the list showed the job running.
func TestAnAnswerFromBeforeTheListTakesNothing(t *testing.T) {
	t.Parallel()

	p, _, r, lease := leftBehind(t, config.ProviderDocker)
	name := provider.InstanceName(lease.ID)
	p.say(name, errJailGone)

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	p.say(name, nil)

	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		p.hang(name, hold)

		answered := make(chan error, 1)
		go func() {
			_, err := r.askUnlisted(t.Context(), name)
			answered <- err
		}()
		synctest.Wait()

		listed := []*provider.Instance{{ID: "one", Name: name, Running: true}}
		if _, err := r.accounted(t.Context(), listed, nil); err != nil {
			t.Fatalf("accounted: %v", err)
		}

		close(hold)

		if err := <-answered; !errors.Is(err, errMoved) {
			t.Errorf("the old question answered %v, want could-not-tell", err)
		}
	})

	if !r.unheld(lease.ID) || !r.Holding() {
		t.Errorf("here again %v and holding %v, want the job its list shows waited for", r.unheld(lease.ID), r.Holding())
	}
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

// WHO ASKS WHILE A QUESTION IS UNDER WAY IS ANSWERED BY THE NEXT (#2655), which they share: the one under way
// may answer of before what they ask about.
func TestAskersShareOnlyAQuestionBegunSince(t *testing.T) {
	t.Parallel()

	p, _, r, lease := leftBehind(t, config.ProviderDocker)
	name := provider.InstanceName(lease.ID)

	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		p.hang(name, hold)

		type answer struct {
			found bool
			err   error
		}

		ask := func(into chan answer) {
			found, err := r.askUnlisted(t.Context(), name)
			into <- answer{found, err}
		}

		first, since := make(chan answer, 1), make(chan answer, 2)
		go ask(first)
		synctest.Wait()

		go ask(since)
		go ask(since)
		synctest.Wait()

		if len(first)+len(since) != 0 {
			t.Fatal("an asker was answered while the backend had said nothing")
		}

		// IT STARTS NOW, after the first question was asked: the first still answers of before.
		p.hang(name, nil)
		p.found(name)
		close(hold)

		if a := <-first; a.err != nil {
			t.Errorf("the first asker was answered %v", a.err)
		}

		for range 2 {
			if a := <-since; a.err != nil || !a.found {
				t.Errorf("one who asked since was answered found %v, %v, want the backend's answer of now", a.found, a.err)
			}
		}
	})

	if n := p.askedOf(name); n != 2 {
		t.Errorf("the backend was asked %d times, want once for the first and once for the two after it", n)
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
// a destroy the control plane asked is; and the next one is asked all the same, up to maxHung of them.
func TestAHungQuestionHoldsNoAskerPastItsTime(t *testing.T) {
	t.Parallel()

	p, _, r, lease := leftBehind(t, config.ProviderDocker)
	name := provider.InstanceName(lease.ID)

	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		p.hang(name, hold)

		ask := func() (time.Duration, error) {
			began := time.Now()
			_, err := r.askUnlisted(t.Context(), name)

			return time.Since(began), err
		}

		for i := range maxHung {
			if took, err := ask(); !errors.Is(err, errUnlistedNoAnswer) || took != unlistedAskTimeout {
				t.Fatalf("asker %d was answered %v after %s, want none after %s", i, err, took, unlistedAskTimeout)
			}

			if n := p.askedOf(name); n != i+1 {
				t.Fatalf("the backend was asked %d times by asker %d, want a question of its own", n, i)
			}
		}

		if took, err := ask(); !errors.Is(err, errUnlistedNoAnswer) || took != 0 || p.askedOf(name) != maxHung {
			t.Errorf("with %d out it answered %v after %s and asked %d times", maxHung, err, took, p.askedOf(name))
		}

		p.hang(name, nil)
		close(hold)
		synctest.Wait()

		if _, err := ask(); err != nil || p.askedOf(name) != maxHung+1 {
			t.Errorf("once they returned it answered %v, asked %d times", err, p.askedOf(name))
		}

		r.mu.Lock()
		defer r.mu.Unlock()

		if len(r.unlisted.asking) != 0 {
			t.Errorf("%d names are kept with nothing asked of them", len(r.unlisted.asking))
		}
	})
}

// lost is a job this node has lost sight of, by a recovery of leftBehind's.
func lost(t *testing.T, opts ...Option) (*jaillessHost, *reportingLedger, *Runner, *alloc.Lease) {
	t.Helper()

	p, ledger, r, lease := leftBehind(t, config.ProviderDocker, opts...)
	p.say(provider.InstanceName(lease.ID), errJailGone)

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if !r.Holding() {
		t.Fatal("a job nothing proves gone is not waited for")
	}

	return p, ledger, r, lease
}

// "GONE" DOES NOT FORGET THAT A JOB HAD BEEN MISSING (#2655): a list that shows it after that has it taken up,
// where a job with no record is left as its launch's.
func TestAJobListedAfterItWasSaidGoneIsTakenUp(t *testing.T) {
	t.Parallel()

	p, _, r, lease := lost(t)
	name := provider.InstanceName(lease.ID)
	p.say(name, nil)

	if err := r.Tend(t.Context()); err != nil || r.Holding() {
		t.Fatalf("Tend = %v and holding %v, want it proved gone", err, r.Holding())
	}

	p.live = map[string]*provider.Instance{name: stillHere(name)}

	if err := r.Sweep(t.Context()); err != nil || !r.HoldsInCustodyForTest(lease.ID) {
		t.Errorf("Sweep = %v and in custody %v, want the job held", err, r.HoldsInCustodyForTest(lease.ID))
	}
}

// A DESTROY IS NEVER ANSWERED BY A QUESTION BEGUN BEFORE IT CAME (#2655): the job starts showing in between.
func TestADestroyAsksForItself(t *testing.T) {
	t.Parallel()

	p, _, r, lease := lost(t)
	name := provider.InstanceName(lease.ID)
	p.say(name, nil)

	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		p.hang(name, hold)

		tended := make(chan error, 1)
		go func() { tended <- r.Tend(t.Context()) }()
		synctest.Wait()

		if p.askedOf(name) != 2 {
			t.Fatal("no question is under way, so the destroy proves nothing")
		}

		p.hang(name, nil)
		p.found(name)

		// TEND HOLDS WHAT A DESTROY WAITS FOR, so what the destroy asks is asked beside it.
		destroyed := make(chan error, 1)
		go func() { destroyed <- r.unlistedRequest(t.Context(), lease.RequestID) }()
		synctest.Wait()

		if len(destroyed) != 0 {
			t.Fatalf("a destroy was answered %v by nothing", <-destroyed)
		}

		close(hold)

		if err := <-destroyed; err == nil {
			t.Error("a destroy answered done on a question of before it came, with the job running")
		}

		if err := <-tended; err != nil {
			t.Errorf("Tend: %v", err)
		}
	})
}

// A DESTROY IS DONE ONLY ONCE EVERY RECORD WITH ITS NUMBER IS GONE.
func TestADestroyAsksAboutEveryRecordWithItsNumber(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := lost(t)
	other := strings.Repeat("c", len(lease.ID))
	ledger.pair = map[string]*alloc.Lease{other: {ID: other, RequestID: lease.RequestID, Node: r.node}}
	p.say(provider.InstanceName(other), errJailGone)
	r.missed(other, errJailGone)

	for _, gone := range []string{lease.ID, other} {
		if err := r.Destroy(t.Context(), lease.RequestID); !errors.Is(err, errJailGone) {
			t.Errorf("before %s was gone a destroy answered %v, want could-not-tell", gone, err)
		}

		p.say(provider.InstanceName(gone), nil)
	}

	if err := r.Destroy(t.Context(), lease.RequestID); err != nil {
		t.Errorf("with both gone a destroy answered %v", err)
	}
}

// A JOB FOUND ONLY BY ITS NAME IS TAKEN UP (#2655), with nothing in the list beside it, and never one whose lease
// ended or another node is charged for.
func TestAJobFoundOnlyByItsNameIsTakenUp(t *testing.T) {
	t.Parallel()

	p, _, r, lease := lost(t)
	name := provider.InstanceName(lease.ID)
	p.say(name, nil)
	p.found(name)

	if err := r.Sweep(t.Context()); err != nil || !r.HoldsInCustodyForTest(lease.ID) || len(p.destroyed) != 0 {
		t.Errorf("Sweep = %v, in custody %v, destroyed %v; want it held and left to run", err,
			r.HoldsInCustodyForTest(lease.ID), p.destroyed)
	}
}

// A WORKSPACE LOST SIGHT OF ONCE AND LISTED AGAIN IS FORGOTTEN, and no workspace that cannot be read refuses the
// destroy of a job.
func TestAWorkspaceListedAgainIsForgotten(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := leftBehind(t, config.ProviderDocker)
	compute := strings.Repeat("a", workspace.IDLength)
	name := provider.InstanceName(compute)
	ledger.computes = map[string]workspace.Kind{compute: workspace.KindWorkspace}
	p.found(name)

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if r.unlisted.records[compute] == nil {
		t.Fatal("the workspace was never lost sight of")
	}

	if err := r.Sweep(t.Context()); err != nil || r.unlisted.records[compute] == nil {
		t.Errorf("Sweep = %v; a workspace found by its name alone was taken up as a job", err)
	}

	// THE JOB'S OWN RECORD GOES, so the workspace's alone could refuse.
	r.forgetUntold(lease.ID)
	ledger.leaseUnread = errors.New("the control plane did not answer")

	if err := r.Destroy(t.Context(), lease.RequestID); err != nil {
		t.Errorf("a workspace refused the destroy of a job: %v", err)
	}

	p.live = map[string]*provider.Instance{name: stillHere(name)}

	if err := r.Sweep(t.Context()); err != nil || r.unlisted.records[compute] != nil {
		t.Errorf("Sweep = %v and the record is kept %v, want it gone", err, r.unlisted.records[compute] != nil)
	}
}

// NOTHING IS TAKEN UP THAT THE LEDGER CHARGES TO ANOTHER NAME (#2655), as on a host that was renamed.
func TestAnotherNamesJobIsNotTakenUp(t *testing.T) {
	t.Parallel()

	p, ledger, _, lease := leftBehind(t, config.ProviderDocker)
	name := provider.InstanceName(lease.ID)
	renamed := New(ledger, "renamed", &fakeJIT{setID: 7}, p, nil)

	// ITS LIST COULD NOT PROVE IT ENDED, so it is lost sight of whoever is charged; then it is listed.
	p.passed = map[string]error{name: errJailGone}
	if err := renamed.Sweep(t.Context()); err != nil {
		t.Logf("Sweep: %v", err)
	}

	p.passed, p.live = nil, map[string]*provider.Instance{name: stillHere(name)}
	if err := renamed.Sweep(t.Context()); err == nil {
		t.Error("the control plane accepted another node's job from a renamed host")
	}

	if err := renamed.takeUp(t.Context(), lease.ID, stillHere(name), false); err == nil {
		t.Error("a renamed host took up a job charged to its old name")
	}

	if renamed.HoldsInCustodyForTest(lease.ID) || len(p.destroyed) != 0 {
		t.Errorf("in custody %v, destroyed %v; want it left alone", renamed.HoldsInCustodyForTest(lease.ID), p.destroyed)
	}
}

// CHARGES THAT CANNOT BE READ TAKE NO RECORD AWAY, however often, AND HOLD NO DRAIN BY THEMSELVES.
func TestUnreadChargesNeitherForgetNorHold(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := lost(t)
	ledger.unread = errors.New("the control plane did not answer")

	for range 2 {
		reports := ledger.count()

		if err := r.Sweep(t.Context()); err != nil || ledger.count() != reports {
			t.Errorf("a sweep that read no charges ended %v and made %d reports, want none", err, ledger.count()-reports)
		}

		if !r.Holding() {
			t.Fatal("a job was forgotten because what is charged could not be read")
		}
	}

	p.say(provider.InstanceName(lease.ID), nil)

	if err := r.Tend(t.Context()); err != nil || r.Holding() {
		t.Errorf("Tend = %v and holding %v, want no wait once it is gone, with the control plane away", err, r.Holding())
	}
}

// A LEASE THE LEDGER NO LONGER CHARGES HERE IS FORGOTTEN, but not one lost sight of since the charges were read, nor one
// whose machine may still run by its host's own word.
func TestOnlyWhatTheLedgerWasAskedAboutIsForgotten(t *testing.T) {
	t.Parallel()

	_, ledger, r, lease := lost(t)

	late, runs := strings.Repeat("d", len(lease.ID)), strings.Repeat("f", len(lease.ID))
	ledger.afterRead = func() { r.missed(late, errListBroke) }
	r.missed(strings.Repeat("e", len(lease.ID)), errListBroke)
	r.missed(runs, errJailGone)

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if len(r.unlisted.records) != 3 || r.unlisted.records[lease.ID] == nil || r.unlisted.records[late] == nil ||
		r.unlisted.records[runs] == nil {
		t.Errorf("%d records are kept, want the one still charged, the one lost since and the one that may still run",
			len(r.unlisted.records))
	}
}

// A REPLACED PROCESS RECORDS NOTHING, at its next look too, and goes on holding the job it holds.
func TestAReplacedProcessRecordsNothing(t *testing.T) {
	t.Parallel()

	_, _, r, lease := lost(t)
	r.running[lease.RequestID+1] = stillHere("billet-held")
	r.runningLease[lease.RequestID+1] = &alloc.Lease{ID: "held"}

	r.Superseded()

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if r.InventoryState().Untold != 0 || !r.HoldsInCustodyForTest("held") || !r.Holding() {
		t.Errorf("%d lost, holding its own job %v; want none recorded and its own held", r.InventoryState().Untold,
			r.HoldsInCustodyForTest("held"))
	}
}

// WHAT A LIST SHOWS IS WAITED FOR BEFORE THE CHARGES ARE READ (#2655), and while they cannot be, though those last read
// do not name it.
func TestWhatAListShowsIsRecordedWhateverTheChargesSay(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := leftBehind(t, config.ProviderDocker)

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	other := strings.Repeat("d", len(lease.ID))
	name := provider.InstanceName(other)
	r.missed(other, errJailGone)

	p.live = map[string]*provider.Instance{name: stillHere(name)}
	ledger.unread = errors.New("the control plane did not answer")

	if err := r.Sweep(t.Context()); err == nil {
		t.Error("a sweep that could not read what is charged succeeded over a job it lists")
	}

	if len(p.destroyAttempts) != 0 {
		t.Errorf("destroyed %v with the charges unread, want nothing", p.destroyAttempts)
	}

	if !r.unheld(other) || !r.Holding() {
		t.Errorf("here %v and holding %v, want a job its list shows waited for", r.unheld(other), r.Holding())
	}

	ledger.unread = nil

	var before bool
	ledger.afterRead = sync.OnceFunc(func() { before = r.unheld(lease.ID) })
	p.live[provider.InstanceName(lease.ID)] = stillHere(provider.InstanceName(lease.ID))

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if !before {
		t.Error("the job was not recorded when the charges were asked for")
	}
}

// AN ANSWER THAT COMES AT ITS BOUND IS LATE (#2655), whichever goroutine runs first.
func TestAnAnswerAtItsBoundIsLate(t *testing.T) {
	t.Parallel()

	for range 20 {
		p, _, r, lease := lost(t)
		name := provider.InstanceName(lease.ID)
		p.say(name, nil)

		synctest.Test(t, func(t *testing.T) {
			hold := make(chan struct{})
			p.hang(name, hold)

			time.AfterFunc(unlistedAskTimeout, func() { close(hold) })

			if _, err := r.askUnlisted(t.Context(), name); !errors.Is(err, errUnlistedNoAnswer) {
				t.Fatalf("an answer at its bound was taken: %v", err)
			}

			held := make(chan struct{})
			p.hang(name, held)
			time.AfterFunc(heldAskTimeout, func() { close(held) })

			if _, _, err := r.findHeld(t.Context(), name); !errors.Is(err, errUnlistedNoAnswer) {
				t.Fatalf("an answer about a held job at its bound was taken: %v", err)
			}
		})

		if !r.Holding() {
			t.Fatal("a late answer proved the job gone")
		}
	}
}

// A HELD JOB WHOSE FIND NEVER RETURNS HOLDS UP NO TEND PAST ITS TIME (#2655), and stays held.
func TestAHeldJobsHungFindEndsWithItsTime(t *testing.T) {
	t.Parallel()

	p, _, r, lease := lost(t)
	name := provider.InstanceName(lease.ID)
	p.say(name, nil)
	p.live = map[string]*provider.Instance{name: stillHere(name)}

	if err := r.Sweep(t.Context()); err != nil || !r.HoldsInCustodyForTest(lease.ID) {
		t.Fatalf("Sweep = %v and in custody %v, want the job held", err, r.HoldsInCustodyForTest(lease.ID))
	}

	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		p.hang(name, hold)

		began := time.Now()

		if err := r.Tend(t.Context()); !errors.Is(err, errUnlistedNoAnswer) || time.Since(began) != heldAskTimeout {
			t.Errorf("Tend = %v after %s, want no answer after %s", err, time.Since(began), heldAskTimeout)
		}

		close(hold)
	})

	if !r.HoldsInCustodyForTest(lease.ID) {
		t.Error("a job was let go because its backend did not answer")
	}
}

// AN EXIT CLAIM WHOSE ANSWER WAS NOT READ KEEPS THE JOB'S RECORD (#2655): the claim may have landed, and then nobody
// else holds the job.
func TestAnUnreadExitClaimKeepsTheRecord(t *testing.T) {
	h := newHandoverHost(t)
	ledger := &claimingLedger{recordingLedger: h.rec, moves: true, err: errors.New("the claim was not answered")}

	first, _ := h.process(t)
	h.launch(t, first)
	h.rec.heldElsewhere.Store(true)

	r := New(ledger, h.host, &fakeJIT{setID: 7}, h.p, nil)
	r.missed(h.lease.ID, errJailGone)

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if len(ledger.claims()) != 1 {
		t.Fatalf("%d exit claims were made, want one, or this proves nothing", len(ledger.claims()))
	}

	if !r.unheld(h.lease.ID) || !r.Holding() {
		t.Errorf("here %v and holding %v, want the job still recorded", r.unheld(h.lease.ID), r.Holding())
	}

	ledger.mu.Lock()
	ledger.err = nil
	ledger.mu.Unlock()

	if err := r.Sweep(t.Context()); err != nil || !r.HoldsInCustodyForTest(h.lease.ID) {
		t.Errorf("the next Sweep = %v and in custody %v, want the job held", err, r.HoldsInCustodyForTest(h.lease.ID))
	}
}

// A ROUND THAT RUNS OUT OF TIME LEAVES NOTHING SAID GONE (#2655), nor does one whose list fails: a start an earlier
// process sent may have landed since the job was proved gone.
func TestOnlyAWholeRoundLeavesAJobGone(t *testing.T) {
	t.Parallel()

	for _, listed := range []bool{true, false} {
		t.Run(fmt.Sprintf("its list answered %v", listed), func(t *testing.T) {
			t.Parallel()

			p, ledger, r, lease := leftBehind(t, config.ProviderDocker)
			name := provider.InstanceName(lease.ID)

			if err := r.Recover(t.Context()); err != nil || r.Holding() {
				t.Fatalf("Recover = %v and holding %v, want it proved gone", err, r.Holding())
			}

			p.found(name)
			asked := p.askedOf(name)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			if listed {
				ledger.afterRead = cancel
			} else {
				p.listErr = errors.New("the backend broke")
			}

			if err := r.Sweep(ctx); err == nil && !listed {
				t.Fatal("a sweep whose list failed succeeded")
			}

			if n := p.askedOf(name); n != asked {
				t.Fatalf("the job was asked about %d times by a round that had no time for it", n-asked)
			}

			if !r.Holding() {
				t.Error("a drain ended on what an earlier round proved")
			}

			// AND THE NEXT LOOK SETTLES IT.
			p.listErr, ledger.afterRead = nil, nil
			delete(p.finds, name)

			if err := r.Tend(t.Context()); err != nil || r.Holding() {
				t.Errorf("Tend = %v and holding %v, want it proved gone again", err, r.Holding())
			}
		})
	}
}

// WHAT IS ASKED ABOUT A HELD JOB IS ITS OWN (#2655): neither a round's questions that never returned nor a record made
// meanwhile keep the hold from ending once the job has.
func TestAHeldJobsQuestionIsItsOwn(t *testing.T) {
	t.Parallel()

	p, _, r, lease := lost(t)
	name := provider.InstanceName(lease.ID)
	p.say(name, nil)
	p.live = map[string]*provider.Instance{name: stillHere(name)}

	if err := r.Sweep(t.Context()); err != nil || !r.HoldsInCustodyForTest(lease.ID) {
		t.Fatalf("Sweep = %v and in custody %v, want the job held", err, r.HoldsInCustodyForTest(lease.ID))
	}

	synctest.Test(t, func(t *testing.T) {
		never := make(chan struct{})
		p.hang(name, never)

		for range maxHung {
			if _, err := r.askUnlisted(t.Context(), name); !errors.Is(err, errUnlistedNoAnswer) {
				t.Fatalf("a question that hangs was answered %v", err)
			}
		}

		ended := make(chan struct{})
		p.hang(name, ended)
		p.live = nil

		tended := make(chan error, 1)
		go func() { tended <- r.Tend(t.Context()) }()
		synctest.Wait()

		r.missed(lease.ID, errListBroke)
		close(ended)

		if err := <-tended; err != nil {
			t.Errorf("Tend: %v", err)
		}

		if r.HoldsInCustodyForTest(lease.ID) {
			t.Error("a job proved gone is held for what else was asked of it")
		}

		close(never)
	})
}

// NO MORE THAN maxHung QUESTIONS ABOUT ONE HELD JOB ARE OUT, and it is asked about again once they return.
func TestAHeldJobsHungQuestionsAreBounded(t *testing.T) {
	t.Parallel()

	p, _, r, lease := lost(t)
	name := provider.InstanceName(lease.ID)
	p.say(name, nil)

	synctest.Test(t, func(t *testing.T) {
		never := make(chan struct{})
		p.hang(name, never)
		asked := p.askedOf(name)

		for range maxHung + 1 {
			if _, _, err := r.findHeld(t.Context(), name); !errors.Is(err, errUnlistedNoAnswer) {
				t.Fatalf("a question that hangs was answered %v", err)
			}
		}

		if n := p.askedOf(name) - asked; n != maxHung {
			t.Errorf("%d questions are out, want %d", n, maxHung)
		}

		p.hang(name, nil)
		close(never)
		synctest.Wait()

		if _, found, err := r.findHeld(t.Context(), name); err != nil || found || len(r.unlisted.heldOut) != 0 {
			t.Errorf("once they returned it answered found %v, %v, with %v counted", found, err, r.unlisted.heldOut)
		}
	})
}

// AN ANSWER ASKED FOR BEFORE A ROUND BEGAN PROVES NOTHING IN IT (#2655): a round that then has no time for its own
// question leaves the job missing, not gone on the old one's.
func TestAnAnswerFromBeforeTheRoundIsNotItsProof(t *testing.T) {
	t.Parallel()

	for _, gone := range []bool{true, false} {
		t.Run(fmt.Sprintf("said gone before %v", gone), func(t *testing.T) {
			t.Parallel()
			answeredFromBeforeTheRound(t, gone)
		})
	}
}

func answeredFromBeforeTheRound(t *testing.T, gone bool) {
	t.Helper()

	p, _, r, lease := lost(t)
	name := provider.InstanceName(lease.ID)
	p.say(name, nil)

	if gone {
		if err := r.Tend(t.Context()); err != nil || r.Holding() {
			t.Fatalf("Tend = %v and holding %v, want it proved gone", err, r.Holding())
		}
	}

	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		p.hang(name, hold)

		answered := make(chan error, 1)
		go func() {
			_, err := r.askUnlisted(t.Context(), name)
			answered <- err
		}()
		synctest.Wait()

		if _, _, err := r.list(t.Context()); err != nil {
			t.Fatalf("list: %v", err)
		}

		close(hold)

		if err := <-answered; !errors.Is(err, errMoved) {
			t.Errorf("the question from before the round answered %v, want could-not-tell", err)
		}
	})

	if !r.Holding() {
		t.Error("a drain ended on an answer from before the round")
	}
}

// AN ANSWER NOBODY WAITS FOR IS NO PROOF, nor is a question whose askers all left before it was begun asked at all.
func TestAnAnswerNobodyWaitsForProvesNothing(t *testing.T) {
	t.Parallel()

	p, _, r, lease := lost(t)
	name := provider.InstanceName(lease.ID)
	p.say(name, nil)

	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		p.hang(name, hold)
		asked := p.askedOf(name)

		ctx, leave := context.WithCancel(t.Context())
		answered := make(chan error, 2)

		for range 2 {
			go func() {
				_, err := r.askUnlisted(ctx, name)
				answered <- err
			}()
			synctest.Wait()
		}

		leave()

		for range 2 {
			if err := <-answered; !errors.Is(err, errUnlistedNoAnswer) {
				t.Errorf("an asker who left was answered %v", err)
			}
		}

		close(hold)
		synctest.Wait()

		if n := p.askedOf(name) - asked; n != 1 {
			t.Errorf("the backend was asked %d times, want nothing asked for nobody", n)
		}

		if !r.Holding() {
			t.Error("a drain ended on an answer nobody waited for")
		}

		// AND WHO WAITS IS ANSWERED, and believed.
		if found, err := r.askUnlisted(t.Context(), name); err != nil || found || r.Holding() {
			t.Errorf("the next asker was answered found %v, %v and holding %v, want it proved gone", found, err, r.Holding())
		}

		if len(r.unlisted.asking) != 0 {
			t.Errorf("%d names are kept with nothing asked of them", len(r.unlisted.asking))
		}
	})
}

// NOR DONE WITH A START OF ITS REQUEST UNDER WAY, or its job running, by the time it is answered.
func TestADestroyIsNotDoneOverAStart(t *testing.T) {
	t.Parallel()

	_, _, r, lease := leftBehind(t, config.ProviderDocker)

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if err := r.Destroy(t.Context(), lease.RequestID); err != nil {
		t.Fatalf("a destroy with nothing here answered %v", err)
	}

	stop := r.holdWhileLaunching(&alloc.Lease{ID: lease.ID}, provider.InstanceName(lease.ID), lease.RequestID)

	if err := r.Destroy(t.Context(), lease.RequestID); !errors.Is(err, errStartedSince) {
		t.Errorf("a destroy over a start answered %v, want could-not-tell", err)
	}

	stop()

	// IT STARTED BETWEEN what the destroy read of this process and its answer.
	r.running[lease.RequestID] = stillHere(provider.InstanceName(lease.ID))

	if err := r.unlistedRequest(t.Context(), lease.RequestID); !errors.Is(err, errStartedSince) {
		t.Errorf("a destroy over a job that started meanwhile answered %v, want could-not-tell", err)
	}

	// OR ITS LAUNCH FAILED BETWEEN THEM, and what it may have left is held.
	delete(r.running, lease.RequestID)
	r.hold(lease, provider.InstanceName(lease.ID), lease.RequestID)

	if err := r.unlistedRequest(t.Context(), lease.RequestID); !errors.Is(err, errStartedSince) {
		t.Errorf("a destroy over what a failed launch may have left answered %v, want could-not-tell", err)
	}
}

// A LEASE CHARGED TO ANOTHER NODE IS NOT PROVED GONE BY ITS ABSENCE HERE.
func TestADestroyProvesNothingOfAnotherNodesLease(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := lost(t)
	other := strings.Repeat("c", len(lease.ID))
	ledger.pair = map[string]*alloc.Lease{other: {ID: other, RequestID: lease.RequestID, Node: "elsewhere"}}
	r.missed(other, errJailGone)
	p.say(provider.InstanceName(lease.ID), nil)

	if err := r.Destroy(t.Context(), lease.RequestID); err == nil || !strings.Contains(err.Error(), `"elsewhere"`) {
		t.Errorf("a destroy answered %v, want could-not-tell for the lease of another node", err)
	}
}

// WHAT IS LEARNT WHILE A DESTROY ASKS COUNTS (#2655): one lease of the request, proved gone, shows again while the
// other is asked about, or another job is lost sight of.
func TestADestroyCountsWhatIsLearntMeanwhile(t *testing.T) {
	t.Parallel()

	for _, shown := range []bool{true, false} {
		t.Run(fmt.Sprintf("its own is shown %v", shown), func(t *testing.T) {
			t.Parallel()

			p, ledger, r, lease := lost(t)
			other := strings.Repeat("c", len(lease.ID))
			ledger.pair = map[string]*alloc.Lease{other: {ID: other, RequestID: lease.RequestID, Node: r.node}}
			r.missed(other, errJailGone)

			synctest.Test(t, func(t *testing.T) {
				ids := []string{lease.ID, other}
				holds := map[string]chan struct{}{}
				asked := map[string]int{}

				for _, id := range ids {
					name := provider.InstanceName(id)
					holds[id], asked[id] = make(chan struct{}), p.askedOf(name)
					p.say(name, nil)
					p.hang(name, holds[id])
				}

				answered := make(chan error, 1)
				go func() { answered <- r.unlistedRequest(t.Context(), lease.RequestID) }()
				synctest.Wait()

				first, second := ids[0], ids[1]
				if p.askedOf(provider.InstanceName(first)) == asked[first] {
					first, second = second, first
				}

				close(holds[first])
				synctest.Wait()

				if p.askedOf(provider.InstanceName(second)) == asked[second] {
					t.Fatal("the second is not being asked about, so nothing is learnt meanwhile")
				}

				if shown {
					r.seen(first)
				} else {
					r.missed(strings.Repeat("d", len(lease.ID)), errJailGone)
				}

				close(holds[second])

				if err := <-answered; !errors.Is(err, errMoved) {
					t.Errorf("the destroy answered %v, want could-not-tell", err)
				}
			})
		})
	}
}

// A LAUNCH IS KNOWN BY ITS JOB'S REQUEST, which its lease may not carry yet.
func TestALaunchIsKnownByItsJobsRequest(t *testing.T) {
	t.Parallel()

	a, host := newAllocatorWithHost(t)
	p := &fakeProvider{kind: config.ProviderDocker, launchDelay: time.Second, enteredLaunch: make(chan struct{}, 1)}
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	r.recovered.Store(true)

	lease := assignedLease(t, a)
	request := lease.RequestID
	unassigned := *lease
	unassigned.RequestID = 0

	launched := make(chan error, 1)
	go func() {
		launched <- r.Launch(t.Context(), &unassigned, dockerSpec(), Job{RequestID: request, Event: "push"})
	}()

	<-p.enteredLaunch

	if err := r.Destroy(t.Context(), request); !errors.Is(err, errStartedSince) {
		t.Errorf("a destroy beside its request's launch answered %v, want could-not-tell", err)
	}

	if err := <-launched; err != nil {
		t.Fatalf("Launch: %v", err)
	}
}

// A SWEEP PUTS NO NEW ENTRY OVER ONE THERE ALREADY (#2655), which may be a teardown's.
func TestASweepTakesUpOnlyWhatIsStillUnheld(t *testing.T) {
	t.Parallel()

	_, ledger, r, lease := lost(t)
	r.seen(lease.ID)

	// AS ITS LEASE IS READ, after everything the sweep looked at and before it takes the job up.
	var before *custody
	ledger.afterLease = sync.OnceFunc(func() {
		r.hold(lease, provider.InstanceName(lease.ID), lease.RequestID)

		r.mu.Lock()
		before = r.custody[lease.ID]
		r.mu.Unlock()
	})

	if err := r.takeUp(t.Context(), lease.ID, stillHere(provider.InstanceName(lease.ID)), false); err != nil {
		t.Errorf("takeUp = %v, want it left to its holder", err)
	}

	if before == nil || r.custody[lease.ID] != before || !before.discard {
		t.Error("a teardown was replaced by a job left to run")
	}
}

// WHERE ITS BACKEND GIVES NO ANSWER A JOB'S LEASE SAYS WHETHER IT IS OVER (#2655), or it would hold a drain for ever on
// a host that lists nothing either. Not where the backend says that a machine may still run, and a ledger that cannot be
// read says nothing and is asked once a tend.
func TestAJobNothingAnswersForEndsWithItsLease(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		says error
		// shown says a list shows it while its lease is read.
		hangs, open, dumb, shown bool
		// ran says that the backend said before that a machine may still run.
		ran, over bool
	}{
		"the backend cannot be asked":           {says: errListBroke, over: true},
		"the backend does not answer":           {hangs: true, over: true},
		"a machine may still run":               {says: errJailGone},
		"a machine may still run, and then":     {says: errListBroke, ran: true},
		"it is shown again meanwhile":           {says: errListBroke, shown: true},
		"its lease is open":                     {says: errListBroke, open: true},
		"its lease cannot be read":              {says: errListBroke, dumb: true},
		"nothing answers and its lease is open": {hangs: true, open: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, ledger, r, lease := lost(t)
			reads := 0

			ids := []string{strings.Repeat("d", len(lease.ID)), strings.Repeat("e", len(lease.ID))}
			if tc.open {
				ids = []string{lease.ID}
			} else {
				r.forgetUntold(lease.ID)
			}

			if tc.dumb {
				ledger.leaseUnread = errors.New("the control plane did not answer")
			}

			ledger.beforeLease = func() {
				reads++

				for _, id := range ids {
					if tc.shown {
						r.seen(id)
					}
				}
			}

			synctest.Test(t, func(t *testing.T) {
				until := make(chan struct{})
				defer close(until)

				for _, id := range ids {
					r.missed(id, errNotAsked)
					p.say(provider.InstanceName(id), tc.says)

					if tc.ran {
						r.missed(id, errJailGone)
						r.newRound()
					}

					if tc.hangs {
						p.hang(provider.InstanceName(id), until)
					}
				}

				r.tendUntold(t.Context())
			})

			for _, id := range ids {
				if kept := r.unlisted.records[id] != nil; kept == tc.over {
					t.Errorf("a job is waited for %v, want %v", kept, !tc.over)
				}
			}

			if tc.dumb && reads != 1 {
				t.Errorf("a ledger that cannot be read was asked %d times in one tend, want once", reads)
			}
		})
	}
}

// A LIST THAT NEVER RETURNS HOLDS NO DRAIN PAST ITS TIME (#2655): the reading has failed and says so, the next is
// asked anew, and what the late one leaves out changes nothing.
func TestAListThatNeverReturnsHoldsNoDrain(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := leftBehind(t, config.ProviderDocker)
	name := provider.InstanceName(lease.ID)

	if err := r.Recover(t.Context()); err != nil || r.Holding() {
		t.Fatalf("Recover = %v and holding %v, want nothing here", err, r.Holding())
	}

	synctest.Test(t, func(t *testing.T) {
		never := make(chan struct{})
		asked := 0
		p.listing(func() error { asked++; <-never; return nil })

		reports := ledger.count()

		for i := range maxLists {
			swept := make(chan error, 1)
			began := time.Now()
			go func() { swept <- r.Sweep(t.Context()) }()
			synctest.Wait()

			if err := <-swept; !errors.Is(err, errListNoAnswer) || time.Since(began) != listTimeout {
				t.Fatalf("Sweep = %v after %s, want it failed after %s", err, time.Since(began), listTimeout)
			}

			// ITS ROUND PROVED NOTHING, and the time that passed did not either: the job is asked for by name, which needs no
			// list, and only that answer ends the wait.
			held := r.Holding()
			p.say(name, errListBroke)

			if err := r.Tend(t.Context()); err != nil || !held || !r.Holding() {
				t.Fatalf("Tend = %v, holding %v and then %v, want the job waited for until its host answers", err, held, r.Holding())
			}

			p.say(name, nil)

			if err := r.Tend(t.Context()); err != nil || r.Holding() || asked != i+1 {
				t.Fatalf("Tend = %v, holding %v with %d lists asked, want no wait and a list of its own", err, r.Holding(), asked)
			}
		}

		if err := r.Sweep(t.Context()); !errors.Is(err, errListsOut) || asked != maxLists {
			t.Errorf("Sweep = %v with %d asked, want none past %d", err, asked, maxLists)
		}

		if ledger.count() != reports {
			t.Error("a reading that failed was reported to the control plane")
		}

		p.listing(nil)
		p.live = map[string]*provider.Instance{name: stillHere(name)}
		close(never)
		synctest.Wait()

		// WHAT IT SHOWS IS A SIGN, however late, and what it leaves out is no report.
		if !r.unheld(lease.ID) || !r.Holding() || ledger.count() != reports {
			t.Error("a job that a late list shows is not waited for, or that list was reported")
		}

		if err := r.Sweep(t.Context()); err != nil || ledger.count() != reports+1 {
			t.Errorf("the next Sweep = %v, want it read and reported", err)
		}
	})
}

// A LIST THAT FAILS ENDS ITS READING, and the next one runs.
func TestAFailedListLeavesNoReadingOpen(t *testing.T) {
	t.Parallel()

	p, _, r, _ := leftBehind(t, config.ProviderDocker)

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	broke := errors.New("the backend broke")
	p.listing(func() error { return broke })

	if err := r.Sweep(t.Context()); !errors.Is(err, broke) {
		t.Errorf("Sweep = %v, want it failed", err)
	}

	if err := r.Tend(t.Context()); err != nil || r.Holding() {
		t.Errorf("Tend = %v and holding %v, want nothing waited for", err, r.Holding())
	}

	p.listing(nil)

	if err := r.Sweep(t.Context()); err != nil {
		t.Errorf("the next Sweep = %v", err)
	}
}

// WHAT A DRAIN WAITS FOR IS NAMED, with what is known of each and since when it is so.
func TestADrainNamesWhatItWaitsFor(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	p, ledger, r, lease := lost(t, clockOf(func() time.Time { return now }))
	name := provider.InstanceName(lease.ID)

	now = now.Add(time.Hour)

	if got, want := r.Awaited(), lease.ID+" missing since 2026-12-28T09:00:00Z"; len(got) != 1 || got[0] != want {
		t.Errorf("a drain waits for %q, want %q", got, want)
	}

	p.say(name, nil)
	p.live = map[string]*provider.Instance{name: stillHere(name)}
	ledger.leaseUnread = errors.New("the control plane did not answer")

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	want := lease.ID + " here again and not held yet, lost sight of at 2026-12-28T09:00:00Z"
	if got := r.Awaited(); len(got) != 1 || got[0] != want {
		t.Errorf("a drain waits for %q, want %q", got, want)
	}

	ledger.leaseUnread = nil

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if got := r.Awaited(); len(got) != 1 || got[0] != fmt.Sprintf("%s (request %d) held here", lease.ID, lease.RequestID) {
		t.Errorf("a drain waits for %q, want the job it holds", got)
	}
}

// NOTHING IS RECOVERED WITHOUT ONE GOOD LIST, ONE GOOD READING OF THE CHARGES AND THE LIST ACCEPTED (#2655), so a
// stop before then is no drain; and a machine the list shows is named meanwhile, though it holds nothing.
func TestARecoveryNeedsAListAndItsCharges(t *testing.T) {
	t.Parallel()

	broke := errors.New("no answer")

	for name, tc := range map[string]struct {
		breaks func(*jaillessHost, *reportingLedger)
		mends  func(*jaillessHost, *reportingLedger)
		named  bool
	}{
		"no list": {
			breaks: func(p *jaillessHost, _ *reportingLedger) { p.listing(func() error { return broke }) },
			mends:  func(p *jaillessHost, _ *reportingLedger) { p.listing(nil) },
		},
		"no charges": {
			breaks: func(_ *jaillessHost, l *reportingLedger) { l.unread = broke },
			mends:  func(_ *jaillessHost, l *reportingLedger) { l.unread = nil },
			named:  true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, ledger, r, lease := leftBehind(t, config.ProviderDocker)
			machine := provider.InstanceName(lease.ID)
			p.live = map[string]*provider.Instance{machine: stillHere(machine)}

			// A WORKSPACE'S IS NEVER HELD, so only the list's acceptance says that it is placed.
			compute := strings.Repeat("a", workspace.IDLength)
			shown := provider.InstanceName(compute)
			ledger.computes = map[string]workspace.Kind{compute: workspace.KindWorkspace}
			p.live[shown] = stillHere(shown)
			tc.breaks(p, ledger)

			if err := r.Recover(t.Context()); !errors.Is(err, broke) || r.Holding() {
				t.Fatalf("Recover = %v and holding %v, want it failed and nothing waited for", err, r.Holding())
			}

			if waits := r.Awaited(); len(waits) != 0 {
				t.Errorf("it waits for %q, which holds nothing", waits)
			}

			got := strings.Join(r.Unplaced(), "\n")
			for _, name := range []string{machine, shown} {
				if strings.Contains(got, name+" is or may be here") != tc.named {
					t.Errorf("a stop then names %q, want %s in it: %v", got, name, tc.named)
				}
			}

			tc.mends(p, ledger)

			if err := r.Recover(t.Context()); err != nil {
				t.Fatalf("Recover: %v", err)
			}

			got = strings.Join(append(r.Awaited(), r.Unplaced()...), "\n")
			if want := fmt.Sprintf("%s (request %d) held here", lease.ID, lease.RequestID); got != want {
				t.Errorf("once it recovered it names %q, want the job it holds alone", got)
			}
		})
	}
}

// A RENAMED HOST REFUSED FOR ITS LIST NAMES WHAT IT RUNS, at its registration and at a recovery, and holds none of what
// it shows; one it could not prove ended is waited for once the charges were read, as any that may still run is.
func TestARefusedHostNamesWhatItRuns(t *testing.T) {
	t.Parallel()

	p, ledger, _, lease := leftBehind(t, config.ProviderDocker)
	name := provider.InstanceName(lease.ID)
	p.live = map[string]*provider.Instance{name: stillHere(name)}

	// ONE ITS HOST COULD NOT PROVE ENDED IS NAMED TOO, which the list itself does not show.
	unproved := provider.InstanceName(strings.Repeat("e", 32))
	p.passed = map[string]error{unproved: errJailGone}

	named := func(r *Runner) bool {
		got := r.Unplaced()

		return len(got) == 2 && strings.Contains(strings.Join(got, "\n"), name+" is or may be here") &&
			strings.Contains(strings.Join(got, "\n"), unproved+" is or may be here") && !r.holds(lease.ID)
	}

	registering := New(ledger, "renamed", &fakeJIT{setID: 7}, p, nil)
	if _, err := registering.Instances(t.Context()); err != nil || !named(registering) {
		t.Errorf("after its registration's list (%v) it names %q", err, registering.Unplaced())
	}

	recovering := New(ledger, "renamed", &fakeJIT{setID: 7}, p, nil)
	if err := recovering.Recover(t.Context()); err == nil || !named(recovering) {
		t.Errorf("after a recovery that ended %v it names %q", err, recovering.Unplaced())
	}
}

// NO MORE LISTS ARE OUT THAN maxLists, asked for at once too.
func TestListsAskedAtOnceAreBounded(t *testing.T) {
	t.Parallel()

	p, _, r, _ := leftBehind(t, config.ProviderDocker)

	synctest.Test(t, func(t *testing.T) {
		var asked, refused atomic.Int32

		never := make(chan struct{})
		p.listing(func() error { asked.Add(1); <-never; return nil })

		var wg sync.WaitGroup
		for range maxLists + 3 {
			wg.Go(func() {
				_, err := r.listInTime(t.Context(), 0, nil)
				if errors.Is(err, errListsOut) {
					refused.Add(1)
				} else if !errors.Is(err, errListNoAnswer) {
					t.Errorf("a list was answered %v", err)
				}
			})
		}

		wg.Wait()

		if n, no := asked.Load(), refused.Load(); n != maxLists || no != 3 {
			t.Errorf("%d lists are out and %d were refused, want %d and 3", n, no, maxLists)
		}

		close(never)
		synctest.Wait()

		if r.unlisted.listing != 0 {
			t.Errorf("%d are counted once each has returned", r.unlisted.listing)
		}
	})
}

func clockOf(now func() time.Time) Option { return func(r *Runner) { r.now = now } }
