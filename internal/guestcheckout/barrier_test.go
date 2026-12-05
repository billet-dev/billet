package guestcheckout

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The attempts a test suspends under.
const (
	attemptA = "0123456789abcdef0123456789abcdef"
	attemptB = "fedcba9876543210fedcba9876543210"
)

// agentCgroup is the agent's unit's cgroup in a test's guest.
const agentCgroup = "system.slice/billet-guest-coding-agent.service"

// guestNow is the guest's clock in a test: a wake's node time is set apart from it by
// exactly what a case says, whatever the machine running it is doing.
var guestNow = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

// memJournal is a journal in memory, copied in and out as a file would be, which a test can
// make fail to read or to store.
type memJournal struct {
	mu      sync.Mutex
	raw     []byte
	loadErr error
	// failStore fails the store whose number (from 1) it names; zero fails none.
	failStore int
	stores    int
}

func (m *memJournal) Load() (Journal, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.loadErr != nil {
		return Journal{}, m.loadErr
	}

	if m.raw == nil {
		return Journal{Phase: PhaseIdle}, nil
	}

	var j Journal
	if err := json.Unmarshal(m.raw, &j); err != nil {
		return Journal{}, err
	}

	return j, nil
}

func (m *memJournal) Store(j Journal) error {
	if err := j.check(); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.stores++
	if m.stores == m.failStore {
		return errors.New("the journal's disk is full")
	}

	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}

	m.raw = raw

	return nil
}

func (m *memJournal) set(t *testing.T, j Journal) {
	t.Helper()

	m.raw = nil
	if err := m.Store(j); err != nil {
		t.Fatal(err)
	}
}

func (m *memJournal) get(t *testing.T) Journal {
	t.Helper()

	j, err := m.Load()
	if err != nil {
		t.Fatal(err)
	}

	return j
}

// fakeFreezer freezes the cgroups it is given as targets, noting what it is asked in its
// barrier's log, and fails the test where anything is frozen before the journal owns it.
type fakeFreezer struct {
	t         *testing.T
	log       *fakeAgent
	journal   *memJournal
	targets   []Cgroup
	freezeErr error
	thawErr   error

	frozen map[string]bool
}

func (f *fakeFreezer) Freeze(_ context.Context, owned []Cgroup, own func(Cgroup) error) error {
	f.log.note("freeze")

	for _, cg := range f.targets {
		if slices.Contains(owned, cg) {
			continue
		}

		if err := own(cg); err != nil {
			return err
		}

		// JOURNALLED BEFORE IT IS FROZEN.
		if j, err := f.journal.Load(); err != nil || !slices.Contains(j.Frozen, cg) {
			f.t.Errorf("%s was frozen before the journal named it", cg.Path)
		}

		f.frozen[cg.Path] = true
	}

	return f.freezeErr
}

func (f *fakeFreezer) Thaw(_ context.Context, cg Cgroup) error {
	f.log.note("thaw:" + cg.Path)

	if f.thawErr != nil {
		return f.thawErr
	}

	delete(f.frozen, cg.Path)

	return nil
}

// fakeHome is a home a test scripts, which fails the test where a holder is ended before the
// journal records it or the home is unmounted before the journal says it may be.
type fakeHome struct {
	t       *testing.T
	log     *fakeAgent
	journal *memJournal

	checkErr, unmountErr, remountErr, mountedErr, endErr, holdersErr error
	holders, afterEnd                                                []Holder
}

func (h *fakeHome) Check(context.Context) error {
	h.log.note("check")

	return h.checkErr
}

func (h *fakeHome) Holders(context.Context) ([]Holder, error) {
	h.log.note("holders")

	return h.holders, h.holdersErr
}

func (h *fakeHome) EndHolders(_ context.Context, holders []Holder) error {
	h.log.note("end-holders")

	if j := h.journal.get(h.t); len(j.Ended) == 0 || j.Ended[0] != holders[0] {
		h.t.Errorf("holders were ended before the journal recorded them: %+v", j.Ended)
	}

	h.holders = h.afterEnd

	return h.endErr
}

func (h *fakeHome) Unmount(context.Context) error {
	h.log.note("unmount")

	if j := h.journal.get(h.t); j.Phase != PhaseUnmounting || j.HomeOp != homeOpUnmount {
		h.t.Errorf("the home was unmounted while the journal said %s (%q)", j.Phase, j.HomeOp)
	}

	return h.unmountErr
}

func (h *fakeHome) Remount(context.Context) error {
	h.log.note("remount")

	if j := h.journal.get(h.t); j.HomeOp != homeOpRemount {
		h.t.Errorf("the home was mounted again before the journal named its mount (%q)", j.HomeOp)
	}

	return h.remountErr
}

func (h *fakeHome) Mounted(context.Context) error {
	h.log.note("mounted")

	return h.mountedErr
}

// barrierGuest is one test's guest: its server and every fake behind it.
type barrierGuest struct {
	srv     *Server
	agent   *fakeAgent
	journal *memJournal
	apps    *fakeFreezer
	home    *fakeHome
	clocked []time.Time
}

// threeCgroups are the cgroups a test's guest freezes: the agent's unit, a container's
// scope and the users' slice.
var threeCgroups = []Cgroup{
	{Path: agentCgroup, Inode: 11},
	{Path: "system.slice/docker-abc.scope", Inode: 12},
	{Path: "user.slice", Inode: 13},
}

func newBarrierGuest(t *testing.T) *barrierGuest {
	t.Helper()

	g := &barrierGuest{agent: &fakeAgent{}, journal: &memJournal{}}
	g.apps = &fakeFreezer{t: t, log: g.agent, journal: g.journal, targets: threeCgroups, frozen: map[string]bool{}}
	g.home = &fakeHome{t: t, log: g.agent, journal: g.journal}
	g.srv = &Server{Agent: g.agent, Barrier: &Barrier{
		Journal: g.journal, Apps: g.apps, Home: g.home, AgentCgroup: agentCgroup,
		SetClock: func(at time.Time) error {
			g.agent.note("clock")
			g.clocked = append(g.clocked, at)

			return nil
		},
		Now: func() time.Time { return guestNow },
	}}

	return g
}

// restart is the guest's checkout service started again over the same journal and the same
// guest: a server of its own, holding nothing but what it reads.
func (g *barrierGuest) restart() {
	b := *g.srv.Barrier
	g.srv = &Server{Agent: g.agent, Barrier: &b}
}

func (g *barrierGuest) ask(req barrierRequest) Report {
	return g.srv.barrierAnswer(context.Background(), req)
}

func (g *barrierGuest) clear() {
	g.agent.mu.Lock()
	defer g.agent.mu.Unlock()

	g.agent.asked = nil
}

func suspendReq(attempt string, end bool) barrierRequest {
	return barrierRequest{kind: RequestSuspend, attempt: attempt, endHolders: end}
}

func wakeReq(attempt string) barrierRequest {
	return barrierRequest{kind: RequestWake, attempt: attempt, at: guestNow}
}

func unsuspendReq(attempt string) barrierRequest {
	return barrierRequest{kind: RequestUnsuspend, attempt: attempt, at: guestNow}
}

// releaseActs is the way back's thaw and start: the agent's unit first, its agent started,
// then the rest, newest frozen first.
const releaseActs = "thaw:" + agentCgroup + ",start,thaw:user.slice,thaw:system.slice/docker-abc.scope"

// A SUSPEND RUNS BEHIND ITS JOURNAL, IN ORDER (#514): the home's document checked, the agent
// ended, every application frozen, the holders asked, the home and the checkout synced and
// the home unmounted, each journalled before it is done, and it is Suspended only once all
// of it is; then nothing is thawed and the journal holds the guest.
func TestASuspendRunsBehindItsJournalInOrder(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)

	got := g.ask(suspendReq(attemptA, false))
	if !reflect.DeepEqual(got, Report{State: Suspended}) {
		t.Fatalf("a suspend = %+v, want Suspended", got)
	}

	if acts := g.agent.acts(); acts != "check,end,freeze,holders,sync,unmount" {
		t.Errorf("a suspend did %s", acts)
	}

	j := g.journal.get(t)
	if j.Phase != PhaseSuspended || j.Attempt != attemptA || !reflect.DeepEqual(j.Frozen, threeCgroups) ||
		!j.AgentEnded || j.HomeOp != "" {
		t.Errorf("a suspended journal = %+v", j)
	}

	if len(g.apps.frozen) != len(threeCgroups) {
		t.Errorf("a suspend left %d cgroups frozen, want %d", len(g.apps.frozen), len(threeCgroups))
	}

	// ASKED AGAIN, it is answered as it was and nothing is done again.
	g.clear()

	if again := g.ask(suspendReq(attemptA, false)); again.State != Suspended || g.agent.acts() != "" {
		t.Errorf("a suspend asked again = %+v and did %q", again, g.agent.acts())
	}
}

// A SUSPEND REFUSED BEFORE ITS UNMOUNT UNDOES EVERYTHING IT DID: the agent's unit thawed and
// the agent started again, then the rest thawed, and its refusal is recorded so the same
// attempt is answered it again without running again.
func TestASuspendRefusedBeforeItsUnmountUndoesWhatItDid(t *testing.T) {
	t.Parallel()

	failed := errors.New("failed")

	for _, tc := range []struct {
		name  string
		setup func(*barrierGuest)
		why   string
		acts  string
	}{
		{"its home is not the kept document's", func(g *barrierGuest) { g.home.checkErr = failed }, WhyHome, "check"},
		{"its agent did not end", func(g *barrierGuest) { g.agent.endErr = failed }, WhyAgent, "check,end,start"},
		{"its applications were not frozen", func(g *barrierGuest) { g.apps.freezeErr = failed }, WhyApps,
			"check,end,freeze," + releaseActs},
		{"its holders could not be told", func(g *barrierGuest) { g.home.holdersErr = failed }, WhyHolders,
			"check,end,freeze,holders," + releaseActs},
		{"its sync failed", func(g *barrierGuest) { g.agent.syncErr = failed }, WhySync,
			"check,end,freeze,holders,sync," + releaseActs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			g := newBarrierGuest(t)
			tc.setup(g)

			got := g.ask(suspendReq(attemptA, false))
			if !reflect.DeepEqual(got, unsettled(tc.why)) {
				t.Fatalf("a refused suspend = %+v, want unsettled %s", got, tc.why)
			}

			if acts := g.agent.acts(); acts != tc.acts {
				t.Errorf("a refused suspend did %s, want %s", acts, tc.acts)
			}

			if len(g.apps.frozen) != 0 {
				t.Errorf("a refused suspend left %v frozen", g.apps.frozen)
			}

			j := g.journal.get(t)
			if j.Phase != PhaseIdle || len(j.Frozen) != 0 || j.Outcome == nil || !reflect.DeepEqual(*j.Outcome, got) {
				t.Errorf("a refused suspend's journal = %+v", j)
			}

			g.clear()

			if again := g.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(again, got) || g.agent.acts() != "" {
				t.Errorf("a refused suspend asked again = %+v and did %q", again, g.agent.acts())
			}
		})
	}
}

// A HOME THAT MAY HAVE BEEN DETACHED HOLDS EVERYTHING: an unmount that failed thaws nothing,
// and only an unsuspend, which mounts the home again first, releases the guest.
func TestAFailedUnmountHoldsEverythingUntilAnUnsuspendMountsTheHome(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	g.home.unmountErr = errors.New("busy")

	if got := g.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhyHome)) {
		t.Fatalf("a suspend whose unmount failed = %+v", got)
	}

	if acts := g.agent.acts(); strings.Contains(acts, "thaw") || strings.Contains(acts, "start") {
		t.Errorf("a suspend whose unmount failed released something: %s", acts)
	}

	if j := g.journal.get(t); j.Phase != PhaseUnmounting || len(j.Frozen) != 3 || j.HomeOp != homeOpUnmount {
		t.Errorf("a failed unmount's journal = %+v", j)
	}

	// A MOUNT THAT FAILS RELEASES NOTHING EITHER.
	g.clear()
	g.home.remountErr = errors.New("unreachable")

	if got := g.ask(unsuspendReq(attemptA)); !reflect.DeepEqual(got, unsettled(WhyHome)) ||
		g.agent.acts() != "remount" {
		t.Errorf("an unsuspend whose mount failed = %+v, did %s", got, g.agent.acts())
	}

	g.clear()
	g.home.remountErr = nil

	if got := g.ask(unsuspendReq(attemptA)); got.State != Woken {
		t.Fatalf("an unsuspend = %+v", got)
	}

	if acts := g.agent.acts(); acts != "remount,"+releaseActs {
		t.Errorf("an unsuspend did %s", acts)
	}

	if j := g.journal.get(t); j.Phase != PhaseIdle || len(j.Frozen) != 0 || j.HomeOp != "" || j.AgentEnded {
		t.Errorf("a released journal = %+v", j)
	}

	g.clear()

	if got := g.ask(unsuspendReq(attemptA)); got.State != Woken || g.agent.acts() != "" {
		t.Errorf("an unsuspend asked again = %+v, did %s", got, g.agent.acts())
	}
}

// A WAKE PROVES ITS HOME MOUNTED BEFORE IT RELEASES ANYTHING, and only a guest captured
// suspended is woken: the clock is set only where it is off, then the agent, then the rest.
// A wake that finds no home leaves the journal suspended, so the receiver takes the push
// that a wake asked again follows.
func TestAWakeReleasesOnlyAGuestSuspendedWithItsHomeMounted(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)

	if got := g.ask(wakeReq(attemptA)); !reflect.DeepEqual(got, unsettled(WhyBarrier)) {
		t.Errorf("a wake of a guest never suspended = %+v", got)
	}

	if got := g.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g.clear()
	g.home.mountedErr = errors.New("no home")

	if got := g.ask(wakeReq(attemptA)); !reflect.DeepEqual(got, unsettled(WhyHome)) || g.agent.acts() != "mounted" {
		t.Errorf("a wake with no home = %+v, did %s", got, g.agent.acts())
	}

	if j := g.journal.get(t); j.Phase != PhaseSuspended {
		t.Errorf("a wake with no home left the journal %s, not suspended", j.Phase)
	}

	g.clear()
	g.home.mountedErr = nil

	late := wakeReq(attemptA)
	late.at = guestNow.Add(3 * time.Hour)

	if got := g.ask(late); got.State != Woken {
		t.Fatal(got)
	}

	if acts := g.agent.acts(); acts != "mounted,clock,"+releaseActs {
		t.Errorf("a wake did %s", acts)
	}

	if len(g.clocked) != 1 || !g.clocked[0].Equal(late.at) {
		t.Errorf("a wake set the clock to %v, want %v", g.clocked, late.at)
	}

	// A CLOCK WITHIN ITS TOLERANCE IS LEFT AS IT IS.
	g2 := newBarrierGuest(t)
	if got := g2.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	near := wakeReq(attemptA)
	near.at = guestNow.Add(WakeClockTolerance / 2)

	if got := g2.ask(near); got.State != Woken || len(g2.clocked) != 0 {
		t.Errorf("a wake within the tolerance = %+v and set the clock %v", got, g2.clocked)
	}

	// AND A WOKEN ATTEMPT IS NEVER SUSPENDED AGAIN.
	if got := g2.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhyBarrier)) {
		t.Errorf("a suspend of an attempt already woken = %+v", got)
	}
}

// A HOLDER OF THE HOME IS NAMED, AT MOST MaxHolders AND THE REST COUNTED, and the suspend
// is refused for it; asked to end them, the suspend records them before any is signalled,
// ends them, and says which it ended.
func TestAHolderIsNamedOrEndedAndRecorded(t *testing.T) {
	t.Parallel()

	many := make([]Holder, MaxHolders+3)
	for i := range many {
		many[i] = Holder{PID: 100 + i, User: "runner", Command: "vim", Path: "/var/lib/billet/home/.claude"}
	}

	g := newBarrierGuest(t)
	g.home.holders = many

	got := g.ask(suspendReq(attemptA, false))

	want := Report{State: Unsettled, Why: WhyHolders, Holders: many[:MaxHolders], HoldersMore: 3}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("a suspend whose home is held = %+v, want %+v", got, want)
	}

	if strings.Contains(g.agent.acts(), "end-holders") {
		t.Errorf("a suspend not asked to end its holders ended them: %s", g.agent.acts())
	}

	if _, err := Encode(got); err != nil {
		t.Errorf("a refusal naming holders does not encode: %v", err)
	}

	g2 := newBarrierGuest(t)
	g2.home.holders = many[:2]

	got = g2.ask(suspendReq(attemptA, true))

	want = Report{State: Suspended, Holders: many[:2]}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("a suspend that ended its holders = %+v, want %+v", got, want)
	}

	if acts := g2.agent.acts(); acts != "check,end,freeze,holders,end-holders,sync,unmount" {
		t.Errorf("a suspend that ended its holders did %s", acts)
	}

	// ONE THAT COULD NOT END THEM IS REFUSED FOR THEM, and releases what it did.
	g3 := newBarrierGuest(t)
	g3.home.holders, g3.home.endErr = many[:1], errors.New("still there")

	if got := g3.ask(suspendReq(attemptA, true)); got.Why != WhyHolders || len(got.Holders) != 1 ||
		!strings.HasSuffix(g3.agent.acts(), releaseActs) {
		t.Errorf("a suspend whose holders would not end = %+v, did %s", got, g3.agent.acts())
	}
}

// THE JOURNAL SURVIVES ITS SERVICE'S RESTART MID-BARRIER: a service started again holding
// the guest in any phase releases nothing of its own accord, and continues or answers each
// request of its attempt from where the journal says it was.
func TestTheJournalCarriesTheBarrierAcrossARestart(t *testing.T) {
	t.Parallel()

	held := Journal{Attempt: attemptA, Frozen: []Cgroup{threeCgroups[0]}, AgentEnded: true}

	for _, tc := range []struct {
		name  string
		phase Phase
		ask   barrierRequest
		want  State
		acts  string
	}{
		{"freezing, suspended again", PhaseFreezing, suspendReq(attemptA, false), Suspended,
			"check,end,freeze,holders,sync,unmount"},
		{"frozen, unsuspended", PhaseFrozen, unsuspendReq(attemptA), Woken, "thaw:" + agentCgroup + ",start"},
		{"unmounting, suspended again", PhaseUnmounting, suspendReq(attemptA, false), Suspended, "unmount"},
		{"unmounting, unsuspended", PhaseUnmounting, unsuspendReq(attemptA), Woken,
			"remount,thaw:" + agentCgroup + ",start"},
		{"suspended, suspended again", PhaseSuspended, suspendReq(attemptA, false), Suspended, ""},
		{"suspended, woken", PhaseSuspended, wakeReq(attemptA), Woken, "mounted,thaw:" + agentCgroup + ",start"},
		{"waking, woken again", PhaseWaking, wakeReq(attemptA), Woken, "mounted,thaw:" + agentCgroup + ",start"},
		{"waking, unsuspended again", PhaseWaking, unsuspendReq(attemptA), Woken,
			"remount,thaw:" + agentCgroup + ",start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			g := newBarrierGuest(t)
			g.apps.targets = threeCgroups[:1]
			g.apps.frozen[agentCgroup] = true

			j := held
			j.Phase = tc.phase
			g.journal.set(t, j)

			g.restart()

			if acts := g.agent.acts(); acts != "" {
				t.Fatalf("a service started again did %s before anything was asked", acts)
			}

			if got := g.ask(tc.ask); got.State != tc.want {
				t.Fatalf("%s = %+v, want %s", tc.ask.kind, got, tc.want)
			}

			if acts := g.agent.acts(); acts != tc.acts {
				t.Errorf("%s did %s, want %s", tc.ask.kind, acts, tc.acts)
			}
		})
	}
}

// ONE ATTEMPT HOLDS THE BARRIER: a suspend, a wake or an unsuspend of any other is refused
// while it does; an unsuspend of an attempt that never began holds nothing and is answered
// woken; and a request that finds a step running is refused busy at once, never queued.
func TestTheBarrierIsHeldByOneAttemptAndNeverQueued(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)

	if got := g.ask(unsuspendReq(attemptB)); got.State != Woken || g.agent.acts() != "" {
		t.Errorf("an unsuspend of an attempt that never began = %+v, did %s", got, g.agent.acts())
	}

	g.home.unmountErr = errors.New("busy")
	if got := g.ask(suspendReq(attemptA, false)); got.Why != WhyHome {
		t.Fatal(got)
	}

	g.clear()

	for _, req := range []barrierRequest{suspendReq(attemptB, false), wakeReq(attemptB), unsuspendReq(attemptB)} {
		if got := g.ask(req); !reflect.DeepEqual(got, unsettled(WhyBarrier)) {
			t.Errorf("%s of another attempt = %+v", req.kind, got)
		}
	}

	if acts := g.agent.acts(); acts != "" {
		t.Errorf("requests of another attempt did %s", acts)
	}

	g.srv.barrier.Lock()
	defer g.srv.barrier.Unlock()

	if got := g.ask(unsuspendReq(attemptA)); !reflect.DeepEqual(got, unsettled(WhyBusy)) {
		t.Errorf("an unsuspend while a step runs = %+v", got)
	}

	if got := g.srv.outsideBarrier(func() Report { return Report{State: Synced} }); !reflect.DeepEqual(got,
		unsettled(WhyBusy)) {
		t.Errorf("a sync while a step runs = %+v", got)
	}
}

// A SETTLE, A SYNC AND A RESUME-AGENT HONOUR THE JOURNAL: each is refused while the barrier
// holds the guest in any phase, or while its journal cannot be read, and answered as before
// once it holds nothing.
func TestSettlesAreRefusedWhileTheBarrierHoldsTheGuest(t *testing.T) {
	t.Parallel()

	ran := func() Report { return Report{State: Settled} }

	for _, phase := range []Phase{PhaseFreezing, PhaseFrozen, PhaseUnmounting, PhaseSuspended, PhaseWaking} {
		g := newBarrierGuest(t)
		g.journal.set(t, Journal{Phase: phase, Attempt: attemptA})

		if got := g.srv.outsideBarrier(ran); !reflect.DeepEqual(got, unsettled(WhyBarrier)) {
			t.Errorf("a settle while the barrier is %s = %+v", phase, got)
		}
	}

	g := newBarrierGuest(t)
	g.journal.loadErr = errors.New("unreadable")

	if got := g.srv.outsideBarrier(ran); !reflect.DeepEqual(got, unsettled(WhyBarrier)) {
		t.Errorf("a settle with an unreadable journal = %+v", got)
	}

	if got := g.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhyBarrier)) ||
		g.agent.acts() != "" {
		t.Errorf("a suspend with an unreadable journal = %+v, did %s", got, g.agent.acts())
	}

	g.journal.loadErr = nil
	g.journal.set(t, Journal{Phase: PhaseIdle, Attempt: attemptA, Outcome: &Report{State: Woken}})

	if got := g.srv.outsideBarrier(ran); got.State != Settled {
		t.Errorf("a settle once the barrier holds nothing = %+v", got)
	}
}

// A JOURNAL THAT CANNOT BE WRITTEN STOPS A SUSPEND BEFORE THE CHANGE IT WOULD HAVE PERMITTED:
// a first write that fails changes nothing, and one that fails before the freeze releases
// what was done.
func TestAJournalThatCannotBeWrittenPermitsNothing(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	g.journal.failStore = 1

	if got := g.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhyBarrier)) ||
		g.agent.acts() != "" {
		t.Errorf("a suspend whose journal could not begin = %+v, did %s", got, g.agent.acts())
	}

	// THE SECOND STORE RECORDS THE AGENT'S END: refused, the agent is not ended.
	g2 := newBarrierGuest(t)
	g2.journal.failStore = 2

	if got := g2.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhyBarrier)) ||
		strings.Contains(g2.agent.acts(), "end") {
		t.Errorf("a suspend that could not record its agent's end = %+v, did %s", got, g2.agent.acts())
	}

	// THE SEVENTH RECORDS THE UNMOUNT (begun, the agent's end, three cgroups, frozen, then
	// this): never asked, nothing was detached, and everything is released.
	g3 := newBarrierGuest(t)
	g3.journal.failStore = 7

	got := g3.ask(suspendReq(attemptA, false))
	if !reflect.DeepEqual(got, unsettled(WhyBarrier)) {
		t.Fatalf("a suspend that could not record its unmount = %+v", got)
	}

	if acts := g3.agent.acts(); strings.Contains(acts, "unmount") || !strings.HasSuffix(acts, releaseActs) {
		t.Errorf("a suspend that could not record its unmount did %s", acts)
	}

	if j := g3.journal.get(t); j.Phase != PhaseIdle || len(j.Frozen) != 0 {
		t.Errorf("a suspend that could not record its unmount left its journal %+v", j)
	}
}
