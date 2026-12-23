package guestcheckout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// homeMountID is the kernel's id of a test guest's home's mount.
const homeMountID = 77

// guestNow is the guest's clock in a test: a wake's node time is set apart from it by
// exactly what a case says, whatever the machine running it is doing.
var guestNow = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

// memJournal is a journal in memory, copied in and out as a file would be, which a test can
// make fail to read or to store.
type memJournal struct {
	mu      sync.Mutex
	raw     []byte
	loadErr error
	// failStore fails the store whose number (from 1) it names; zero fails none. published
	// makes that store replace the journal before it fails, as a sync that fails after a
	// rename does.
	failStore int
	published bool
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

	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}

	if m.stores == m.failStore {
		if m.published {
			m.raw = raw

			return fmt.Errorf("%w: its directory would not sync", ErrJournalPublished)
		}

		return errors.New("the journal's disk is full")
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
// barrier's log, and fails the test where anything is frozen before the journal owns it, or
// thawed while the journal says the home may be detached and no way back proved it mounted.
type fakeFreezer struct {
	t         *testing.T
	log       *fakeAgent
	journal   *memJournal
	home      *fakeHome
	targets   []Cgroup
	freezeErr error
	thawErr   error
	// thawFailAfter fails every thaw after that many succeeded; zero fails none.
	thawFailAfter int
	thawed        int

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
	checkReleasable(f.t, f.journal, f.home, "thawed "+cg.Path)

	if f.thawErr != nil || (f.thawFailAfter > 0 && f.thawed >= f.thawFailAfter) {
		return errors.Join(f.thawErr, errors.New("the freezer would not let go"))
	}

	f.thawed++
	delete(f.frozen, cg.Path)

	return nil
}

// checkReleasable fails the test where something is released while the journal on disk says
// the home may be detached, or that a way back still owes its mount again, or while a guest
// suspended with a home is released by its wake with none mounted.
func checkReleasable(t *testing.T, journal *memJournal, home *fakeHome, what string) {
	t.Helper()

	j := journal.get(t)
	if j.Phase.detachable() || (j.Phase == PhaseWaking && j.HomeOp != "") {
		t.Errorf("%s while the journal said %s (%q)", what, j.Phase, j.HomeOp)
	}

	if j.Phase == PhaseWaking && j.HadHome && !home.mounted {
		t.Errorf("%s while a guest suspended with a home had none mounted", what)
	}
}

// fakeHome is a home a test scripts, which fails the test where a holder is ended before the
// journal records it, the home is unmounted before the journal says it may be, or a wake's
// move to PhaseWaking is made outside its proof.
type fakeHome struct {
	t       *testing.T
	log     *fakeAgent
	journal *memJournal

	// mounted is a home mounted now.
	mounted bool

	checkErr, unmountErr, remountErr, mountedErr, endErr, holdersErr error
	// flushed runs as billet's own flush is waited for, nil being none under way.
	flushed           func(ctx context.Context) error
	holders, afterEnd []Holder
	expected          []bool
	// waited is how often billet's own flush was waited for.
	waited int
	// onEnd runs as holders are ended: a test starts a unit there, as systemd would.
	onEnd func()
	// signal is which of the holders asked an end signals, all of them where nil (#1685).
	signal func(holders []Holder) []Holder
	// leftElsewhere is what Unmounted answers with nothing at the target: a mount of a home's
	// kind in another namespace, or one it could not read.
	leftElsewhere error
	// mountID is the mount a Check finds, homeMountID unless a test moves it.
	mountID uint64
}

func (h *fakeHome) Check(context.Context) (HomeState, error) {
	h.log.note("check")

	if h.checkErr != nil {
		return HomeState{}, h.checkErr
	}

	if !h.mounted {
		return HomeState{}, nil
	}

	if h.mountID != 0 {
		return HomeState{Mounted: true, Mount: h.mountID}, nil
	}

	return HomeState{Mounted: true, Mount: homeMountID}, nil
}

// Flushed fails the test where it is asked once the holders were, or before the journal holds
// the guest, since a flush begun after it would be named a holder.
func (h *fakeHome) Flushed(ctx context.Context) error {
	acts := h.log.acts()
	acts = acts[max(strings.LastIndex(acts, "check"), 0):]

	// OF THIS RUN OF A SUSPEND, which begins with its home's check.
	if strings.Contains(acts, "holders") || strings.Contains(acts, "sync") {
		h.t.Errorf("the home's flush was waited for after %s", acts)
	}

	if j := h.journal.get(h.t); j.Phase != PhaseFrozen {
		h.t.Errorf("the home's flush was waited for while the journal said %s", j.Phase)
	}

	h.waited++

	if h.flushed == nil {
		return nil
	}

	return h.flushed(ctx)
}

func (h *fakeHome) Holders(_ context.Context, mount uint64) ([]Holder, error) {
	h.log.note("holders")

	if mount != homeMountID {
		h.t.Errorf("the holders were asked of mount %d, and the home found was %d", mount, homeMountID)
	}

	return h.holders, h.holdersErr
}

func (h *fakeHome) EndHolders(_ context.Context, mount uint64, holders []Holder) ([]Holder, error) {
	h.log.note("end-holders")

	if mount != homeMountID {
		h.t.Errorf("the holders were ended of mount %d, and the home found was %d", mount, homeMountID)
	}

	if h.onEnd != nil {
		h.onEnd()
	}

	// EVERY ONE ENDED IS RECORDED FIRST, by name, or counted past the names.
	j := h.journal.get(h.t)
	for _, hd := range holders {
		if !slices.ContainsFunc(j.Ended, func(e Holder) bool { return e.PID == hd.PID }) && j.EndedMore == 0 {
			h.t.Errorf("holder %d was ended before the journal recorded it: %+v", hd.PID, j.Ended)
		}
	}

	h.holders = h.afterEnd

	signalled := holders
	if h.signal != nil {
		signalled = h.signal(holders)
	}

	return signalled, h.endErr
}

func (h *fakeHome) Unmount(_ context.Context, mount uint64) error {
	h.log.note("unmount")

	if j := h.journal.get(h.t); j.Phase != PhaseUnmounting || j.HomeOp != homeOpUnmount {
		h.t.Errorf("the home was unmounted while the journal said %s (%q)", j.Phase, j.HomeOp)
	}

	want := uint64(0)
	if h.mounted {
		want = homeMountID
	}

	if mount != want {
		h.t.Errorf("the unmount was held to mount %d, and the home found was %d", mount, want)
	}

	if h.unmountErr != nil {
		return h.unmountErr
	}

	h.mounted = false

	return nil
}

func (h *fakeHome) Unmounted(context.Context) error {
	h.log.note("unmounted")

	if h.mounted {
		return errors.New("a home is mounted")
	}

	return h.leftElsewhere
}

func (h *fakeHome) Remount(context.Context) error {
	h.log.note("remount")

	if j := h.journal.get(h.t); j.HomeOp != homeOpRemount || j.Phase != PhaseWaking {
		h.t.Errorf("the home was mounted again before the journal named its mount (%s, %q)", j.Phase, j.HomeOp)
	}

	if h.remountErr != nil {
		return h.remountErr
	}

	h.mounted = true

	return nil
}

func (h *fakeHome) Mounted(_ context.Context, expected bool, then func() error) error {
	h.log.note("mounted")
	h.expected = append(h.expected, expected)

	// AS THE REAL ONE JUDGES: a home expected and none mounted is no proof.
	if h.mountedErr != nil {
		return h.mountedErr
	}

	if expected && !h.mounted {
		return errors.New("no home is mounted")
	}

	// THE MOVE OUT OF PhaseSuspended IS MADE INSIDE THE PROOF, under its lock.
	before := h.journal.get(h.t).Phase

	err := then()

	if after := h.journal.get(h.t).Phase; before == PhaseSuspended && after != PhaseWaking && err == nil {
		h.t.Errorf("a wake proved its home and left the journal %s", after)
	}

	if err != nil {
		return fmt.Errorf("%w: %w", ErrThen, err)
	}

	return nil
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
	g.home = &fakeHome{t: t, log: g.agent, journal: g.journal, mounted: true}
	g.apps = &fakeFreezer{t: t, log: g.agent, journal: g.journal, home: g.home, targets: threeCgroups,
		frozen: map[string]bool{}}
	g.agent.onStart = func() { checkReleasable(t, g.journal, g.home, "the agent was started") }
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

// releaseActs is the way back's thaw and start: the agent's unit first, its start marked
// owed and made, then the rest, newest frozen first.
const releaseActs = "thaw:" + agentCgroup + ",owe,start,thaw:user.slice,thaw:system.slice/docker-abc.scope"

// A SUSPEND RUNS BEHIND ITS JOURNAL, IN ORDER (#514): the home's mount read, the agent
// ended, every application frozen, the holders asked, the home and the checkout synced and
// the home unmounted, held to the mount it found, each journalled before it is done, and it
// is Suspended only once all of it is; then nothing is thawed and the journal holds the
// guest. Asked again, it proves no home was mounted since before it answers the same.
func TestASuspendRunsBehindItsJournalInOrder(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)

	got := g.ask(suspendReq(attemptA, false))
	if !reflect.DeepEqual(got, Report{State: Suspended}) {
		t.Fatalf("a suspend = %+v, want Suspended", got)
	}

	if acts := g.agent.acts(); acts != "check,end,owed?,freeze,holders,sync,unmount" {
		t.Errorf("a suspend did %s", acts)
	}

	j := g.journal.get(t)
	if j.Phase != PhaseSuspended || j.Attempt != attemptA || !reflect.DeepEqual(j.Frozen, threeCgroups) ||
		!j.AgentEnded || j.HomeOp != "" || !j.HadHome || j.HomeMount != homeMountID {
		t.Errorf("a suspended journal = %+v", j)
	}

	if len(g.apps.frozen) != len(threeCgroups) {
		t.Errorf("a suspend left %d cgroups frozen, want %d", len(g.apps.frozen), len(threeCgroups))
	}

	g.clear()

	if again := g.ask(suspendReq(attemptA, false)); again.State != Suspended || g.agent.acts() != "unmounted,freeze" {
		t.Errorf("a suspend asked again = %+v and did %q", again, g.agent.acts())
	}

	// A HOME PUSHED SINCE (the push before a wake) makes it no longer what was answered.
	g.home.mounted = true

	if again := g.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(again, unsettled(WhyBarrier)) {
		t.Errorf("a suspend asked again after a home was pushed = %+v, want refused", again)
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
		{"its home is not the confirmed document's", func(g *barrierGuest) { g.home.checkErr = failed }, WhyHome,
			"check"},
		{"its agent did not end", func(g *barrierGuest) { g.agent.endErr = failed }, WhyAgent,
			"check,end,owed?,owe,start"},
		{"its applications were not frozen", func(g *barrierGuest) { g.apps.freezeErr = failed }, WhyApps,
			"check,end,owed?,freeze," + releaseActs},
		{"its holders could not be told", func(g *barrierGuest) { g.home.holdersErr = failed }, WhyHolders,
			"check,end,owed?,freeze,holders," + releaseActs},
		{"its sync failed", func(g *barrierGuest) { g.agent.syncErr = failed }, WhySync,
			"check,end,owed?,freeze,holders,sync," + releaseActs},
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
			if j.Phase != PhaseIdle || len(j.Frozen) != 0 || j.Outcome == nil || !reflect.DeepEqual(*j.Outcome, got) ||
				j.endedBy(attemptA) != EndedRefused {
				t.Errorf("a refused suspend's journal = %+v", j)
			}

			g.clear()

			if again := g.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(again, got) || g.agent.acts() != "" {
				t.Errorf("a refused suspend asked again = %+v and did %q", again, g.agent.acts())
			}
		})
	}
}

// A REFUSAL IS RECORDED BEFORE ANYTHING IS RELEASED: one that cannot be recorded releases
// nothing, and the guest stays held for its node's unsuspend, which releases it; and one
// whose undo stops partway is finished by the same attempt asked again, never answered
// Suspended.
func TestARefusalIsRecordedBeforeAnythingIsReleased(t *testing.T) {
	t.Parallel()

	// STORES: begun, the home and the agent's end, the start owed, three cgroups, frozen, then
	// the refusal.
	g := newBarrierGuest(t)
	g.agent.syncErr = errors.New("failed")
	g.journal.failStore = 8

	if got := g.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhyBarrier)) {
		t.Fatalf("a refusal that could not be recorded = %+v", got)
	}

	if acts := g.agent.acts(); strings.Contains(acts, "thaw") || strings.Contains(acts, "start") {
		t.Errorf("a refusal that could not be recorded released something: %s", acts)
	}

	if j := g.journal.get(t); j.Phase != PhaseFrozen || len(j.Frozen) != 3 || j.Outcome != nil {
		t.Errorf("a refusal that could not be recorded left its journal %+v", j)
	}

	if got := g.ask(unsuspendReq(attemptA)); got.State != Woken || len(g.apps.frozen) != 0 {
		t.Errorf("its unsuspend = %+v and left %v frozen", got, g.apps.frozen)
	}

	// AN UNDO STOPPED PARTWAY, ASKED AGAIN: finished, and answered its refusal.
	g2 := newBarrierGuest(t)
	g2.agent.syncErr = errors.New("failed")
	g2.apps.thawFailAfter = 1

	if got := g2.ask(suspendReq(attemptA, false)); got.State != Unsettled || got.Why != WhyApps {
		t.Fatalf("an undo that stopped partway = %+v", got)
	}

	if j := g2.journal.get(t); j.Phase != PhaseFrozen || j.Outcome == nil || j.Outcome.Why != WhySync {
		t.Fatalf("an undo that stopped partway left its journal %+v", j)
	}

	g2.apps.thawFailAfter = 0
	g2.restart()

	if got := g2.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhySync)) ||
		len(g2.apps.frozen) != 0 {
		t.Errorf("the attempt asked again = %+v, left %v frozen; want its refusal, all released", got, g2.apps.frozen)
	}
}

// AN UNMOUNT THAT COULD NOT BE RECORDED WAS NEVER ASKED, so the suspend is refused and
// undone, and nothing is released while the journal on disk says the home may be detached:
// an agent that will not start leaves its start owed and its guest released, and the same
// attempt asked again is answered its refusal, never Suspended.
func TestAnUnmountThatCouldNotBeRecordedIsUndone(t *testing.T) {
	t.Parallel()

	// STORES: begun, the home and the agent's end, the start owed, three cgroups, frozen, then
	// the unmount.
	g := newBarrierGuest(t)
	g.journal.failStore = 8
	g.agent.startErr = errors.New("its unit is broken")

	got := g.ask(suspendReq(attemptA, false))
	if !reflect.DeepEqual(got, unsettled(WhyBarrier)) {
		t.Fatalf("a suspend that could not record its unmount = %+v", got)
	}

	if acts := g.agent.acts(); strings.Contains(acts, "unmount") || !strings.HasSuffix(acts, releaseActs) {
		t.Errorf("a suspend that could not record its unmount did %s", acts)
	}

	if j := g.journal.get(t); j.Phase != PhaseIdle || len(j.Frozen) != 0 {
		t.Errorf("a suspend that could not record its unmount left its journal %+v", j)
	}

	if again := g.ask(suspendReq(attemptA, false)); again.State == Suspended {
		t.Errorf("the same attempt asked again was answered Suspended with its guest released")
	}
}

// A HOME THAT MAY HAVE BEEN DETACHED HOLDS EVERYTHING: an unmount that failed thaws nothing,
// and only an unsuspend, which records its mount again with its move out of the phase and
// mounts the home first, releases the guest.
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

	// A MOUNT THAT FAILS RELEASES NOTHING EITHER, and the remount stays owed.
	g.clear()
	g.home.remountErr = errors.New("unreachable")

	if got := g.ask(unsuspendReq(attemptA)); !reflect.DeepEqual(got, unsettled(WhyHome)) ||
		g.agent.acts() != "remount" {
		t.Errorf("an unsuspend whose mount failed = %+v, did %s", got, g.agent.acts())
	}

	if j := g.journal.get(t); j.Phase != PhaseWaking || j.HomeOp != homeOpRemount {
		t.Errorf("an unsuspend whose mount failed left its journal %+v", j)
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

// A WAKE PROVES ITS HOME MOUNTED BEFORE IT RELEASES ANYTHING, and leaves PhaseSuspended inside
// that proof; only a guest captured suspended is woken; the home it was suspended with is
// expected; the clock is set only where it is off, by the node's time advanced by what passed
// in the guest; then the agent, then the rest. A wake that finds no home leaves the journal
// suspended, so the receiver takes the push a wake asked again follows.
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
	g.home.mounted = true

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

	if len(g.home.expected) == 0 || !g.home.expected[len(g.home.expected)-1] {
		t.Errorf("a wake of a guest suspended with a home did not expect one: %v", g.home.expected)
	}

	// THE NODE'S TIME ADVANCED BY WHAT PASSED HERE: a request read three seconds before its
	// wake reached the clock carries a time three seconds behind the guest's correct one.
	g2 := newBarrierGuest(t)
	if got := g2.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g2.home.mounted = true

	waited := wakeReq(attemptA)
	waited.at, waited.received = guestNow.Add(-3*time.Second), time.Now().Add(-3*time.Second)

	if got := g2.ask(waited); got.State != Woken || len(g2.clocked) != 0 {
		t.Errorf("a wake whose request waited = %+v and set the clock %v, want it left as it is", got, g2.clocked)
	}

	// AND A WOKEN ATTEMPT IS NEVER SUSPENDED AGAIN.
	if got := g2.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhyBarrier)) {
		t.Errorf("a suspend of an attempt already woken = %+v", got)
	}
}

// AN AGENT THAT WILL NOT START NEVER HOLDS ITS GUEST: its start is marked owed and asked, its
// failure logged, and the applications are thawed all the same.
func TestAnAgentThatWillNotStartLeavesItsGuestReleased(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	if got := g.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g.clear()
	g.agent.startErr = errors.New("its unit is broken")
	g.home.mounted = true

	if got := g.ask(wakeReq(attemptA)); got.State != Woken || len(g.apps.frozen) != 0 {
		t.Errorf("a wake whose agent would not start = %+v, left %v frozen", got, g.apps.frozen)
	}

	if acts := g.agent.acts(); acts != "mounted,"+releaseActs {
		t.Errorf("a wake whose agent would not start did %s", acts)
	}

	// AN END THAT FOUND NO AGENT OWES NO START.
	g2 := newBarrierGuest(t)
	g2.agent.notOwed = true

	if got := g2.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g2.clear()
	g2.home.mounted = true

	if got := g2.ask(wakeReq(attemptA)); got.State != Woken || strings.Contains(g2.agent.acts(), "start") {
		t.Errorf("a wake whose suspend ended no agent = %+v, did %s", got, g2.agent.acts())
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

	if acts := g2.agent.acts(); acts != "check,end,owed?,freeze,holders,end-holders,freeze,holders,sync,unmount" {
		t.Errorf("a suspend that ended its holders did %s", acts)
	}

	// ONE THAT COULD NOT END THEM IS REFUSED FOR THEM, and releases what it did.
	g3 := newBarrierGuest(t)
	g3.home.holders, g3.home.afterEnd, g3.home.endErr = many[:1], many[:1], errors.New("still there")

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

	held := Journal{Attempt: attemptA, Frozen: []Cgroup{threeCgroups[0]}, AgentEnded: true, HomeKnown: true,
		HadHome: true, HomeMount: homeMountID, AgentOwedKnown: true, AgentOwed: true}
	refusal := unsettled(WhySync)

	for _, tc := range []struct {
		name    string
		phase   Phase
		homeOp  string
		outcome *Report
		mounted bool
		ask     barrierRequest
		want    Report
		acts    string
	}{
		{"freezing, suspended again", PhaseFreezing, "", nil, true, suspendReq(attemptA, false),
			Report{State: Suspended}, "check,freeze,holders,sync,unmount"},
		{"frozen, unsuspended", PhaseFrozen, "", nil, true, unsuspendReq(attemptA), Report{State: Woken},
			"thaw:" + agentCgroup + ",owe,start"},
		{"a refusal being undone, suspended again", PhaseFrozen, "", &refusal, true, suspendReq(attemptA, false),
			refusal, "thaw:" + agentCgroup + ",owe,start"},
		{"a refusal being undone, unsuspended", PhaseFrozen, "", &refusal, true, unsuspendReq(attemptA),
			Report{State: Woken}, "thaw:" + agentCgroup + ",owe,start"},
		{"unmounting, suspended again", PhaseUnmounting, homeOpUnmount, nil, true, suspendReq(attemptA, false),
			Report{State: Suspended}, "freeze,unmount"},
		{"unmounting, unsuspended", PhaseUnmounting, homeOpUnmount, nil, false, unsuspendReq(attemptA),
			Report{State: Woken}, "remount,thaw:" + agentCgroup + ",owe,start"},
		{"suspended, suspended again", PhaseSuspended, "", nil, false, suspendReq(attemptA, false),
			Report{State: Suspended}, "unmounted,freeze"},
		{"suspended, woken", PhaseSuspended, "", nil, true, wakeReq(attemptA), Report{State: Woken},
			"mounted,thaw:" + agentCgroup + ",owe,start"},
		{"waking, woken again", PhaseWaking, "", nil, true, wakeReq(attemptA), Report{State: Woken},
			"mounted,thaw:" + agentCgroup + ",owe,start"},
		{"waking, its mount owed, unsuspended again", PhaseWaking, homeOpRemount, nil, false, unsuspendReq(attemptA),
			Report{State: Woken}, "remount,thaw:" + agentCgroup + ",owe,start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			g := newBarrierGuest(t)
			g.apps.targets = threeCgroups[:1]
			g.apps.frozen[agentCgroup] = true
			g.home.mounted = tc.mounted

			j := held
			j.Phase, j.HomeOp, j.Outcome = tc.phase, tc.homeOp, tc.outcome

			// A RELEASE UNDER WAY IS THE ONE ITS REQUEST BEGAN.
			if tc.phase == PhaseWaking {
				j.Release = EndedUnsuspended
				if tc.ask.kind == RequestWake {
					j.Release = EndedWoken
				}
			}

			g.journal.set(t, j)

			g.restart()

			if acts := g.agent.acts(); acts != "" {
				t.Fatalf("a service started again did %s before anything was asked", acts)
			}

			if got := g.ask(tc.ask); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("%s = %+v, want %+v", tc.ask.kind, got, tc.want)
			}

			if acts := g.agent.acts(); acts != tc.acts {
				t.Errorf("%s did %s, want %s", tc.ask.kind, acts, tc.acts)
			}
		})
	}
}

// ONE ATTEMPT HOLDS THE BARRIER, AND ONE THAT ENDED HERE NEVER RUNS AGAIN: a request of any
// other is refused while the barrier holds the guest; an unsuspend of an attempt that never
// began holds nothing, is answered woken and recorded, so its suspend delivered late is
// refused; an attempt released is remembered past the next; and a request that finds a step
// running is refused busy at once, never queued.
func TestTheBarrierIsHeldByOneAttemptAndNeverQueued(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)

	if got := g.ask(unsuspendReq(attemptB)); got.State != Woken || g.agent.acts() != "" {
		t.Errorf("an unsuspend of an attempt that never began = %+v, did %s", got, g.agent.acts())
	}

	if got := g.ask(suspendReq(attemptB, false)); !reflect.DeepEqual(got, unsettled(WhyBarrier)) ||
		g.agent.acts() != "" {
		t.Errorf("a suspend delivered after its unsuspend = %+v, did %s", got, g.agent.acts())
	}

	if got := g.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g.home.mounted = true

	if got := g.ask(wakeReq(attemptA)); got.State != Woken {
		t.Fatal(got)
	}

	// ANOTHER ATTEMPT SINCE, AND THE FIRST STILL NEVER RUNS AGAIN.
	const attemptC = "00000000000000000000000000000c0c"

	if got := g.ask(suspendReq(attemptC, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g.clear()
	g.home.unmountErr = nil

	for _, req := range []barrierRequest{suspendReq(attemptA, false), wakeReq(attemptA), suspendReq(attemptB, false)} {
		if got := g.ask(req); !reflect.DeepEqual(got, unsettled(WhyBarrier)) {
			t.Errorf("%s of another attempt = %+v", req.kind, got)
		}
	}

	if acts := g.agent.acts(); acts != "" {
		t.Errorf("requests of other attempts did %s", acts)
	}

	g.srv.barrier.Lock()
	defer g.srv.barrier.Unlock()

	if got := g.ask(unsuspendReq(attemptC)); !reflect.DeepEqual(got, unsettled(WhyBusy)) {
		t.Errorf("an unsuspend while a step runs = %+v", got)
	}

	if got := g.srv.outsideBarrier(func() Report { return Report{State: Synced} }); !reflect.DeepEqual(got,
		unsettled(WhyBusy)) {
		t.Errorf("a sync while a step runs = %+v", got)
	}
}

// A SETTLE, A SYNC AND A RESUME-AGENT HONOUR THE JOURNAL, AS THE SERVICE ANSWERS THEM: each is
// refused while the barrier holds the guest in any phase, or while its journal cannot be
// read, and nothing is asked of the agent; once it holds nothing, each is answered as before.
func TestSettlesAreRefusedWhileTheBarrierHoldsTheGuest(t *testing.T) {
	t.Parallel()

	exchange := func(t *testing.T, g *barrierGuest, request string) Report {
		t.Helper()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		conn, _ := serve(t, ctx, g.srv)
		defer conn.Close()

		return ask(t, conn, request)
	}

	for _, phase := range []Phase{PhaseFreezing, PhaseFrozen, PhaseUnmounting, PhaseSuspended, PhaseWaking} {
		for _, request := range []string{RequestSettle, RequestSync, RequestResumeAgent} {
			g := newBarrierGuest(t)
			held := Journal{Phase: phase, Attempt: attemptA}
			if phase == PhaseWaking {
				held.Release = EndedUnsuspended
			}

			if phase == PhaseUnmounting {
				held.HomeKnown, held.HadHome, held.HomeMount = true, true, homeMountID
			}

			g.journal.set(t, held)

			if got := exchange(t, g, request); !reflect.DeepEqual(got, unsettled(WhyBarrier)) || g.agent.acts() != "" {
				t.Errorf("a %s while the barrier is %s = %+v, asked the agent %q", request, phase, got, g.agent.acts())
			}
		}
	}

	g := newBarrierGuest(t)
	g.journal.loadErr = errors.New("unreadable")

	if got := exchange(t, g, RequestSettle); !reflect.DeepEqual(got, unsettled(WhyBarrier)) || g.agent.acts() != "" {
		t.Errorf("a settle with an unreadable journal = %+v, asked %q", got, g.agent.acts())
	}

	g.journal.loadErr = nil
	g.journal.set(t, Journal{Phase: PhaseIdle, Attempt: attemptA, Outcome: &Report{State: Woken},
		Release: EndedWoken})

	if got := exchange(t, g, RequestSync); got.State != Synced {
		t.Errorf("a sync once the barrier holds nothing = %+v", got)
	}
}

// A JOURNAL THAT CANNOT BE WRITTEN STOPS A SUSPEND BEFORE THE CHANGE IT WOULD HAVE PERMITTED:
// a first write that fails changes nothing, one that would record the agent's end ends no
// agent, and an owned cgroup whose write failed is never released, never having been frozen.
func TestAJournalThatCannotBeWrittenPermitsNothing(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	g.journal.failStore = 1

	if got := g.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhyBarrier)) ||
		g.agent.acts() != "" {
		t.Errorf("a suspend whose journal could not begin = %+v, did %s", got, g.agent.acts())
	}

	g2 := newBarrierGuest(t)
	g2.journal.failStore = 2

	if got := g2.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhyBarrier)) ||
		strings.Contains(g2.agent.acts(), "end") {
		t.Errorf("a suspend that could not record its agent's end = %+v, did %s", got, g2.agent.acts())
	}

	// THE FIFTH STORE OWNS THE SECOND CGROUP: it is never frozen, and never thawed.
	g3 := newBarrierGuest(t)
	g3.journal.failStore = 5

	if got := g3.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhyApps)) ||
		len(g3.apps.frozen) != 0 {
		t.Fatalf("a suspend that could not own a cgroup = %+v, left %v frozen", got, g3.apps.frozen)
	}

	if strings.Contains(g3.agent.acts(), "thaw:system.slice/docker-abc.scope") {
		t.Errorf("a cgroup never owned was thawed: %s", g3.agent.acts())
	}
}

// A JOURNAL THAT CONTRADICTS ITSELF IS NONE: an idle one owning a cgroup, an undo that is no
// refusal, or a mount of a home it never had, is refused before anything acts on it.
func TestAJournalThatContradictsItselfIsRefused(t *testing.T) {
	t.Parallel()

	woken := Report{State: Woken}
	holder := Holder{PID: 9, User: "runner", Command: "sleep", Path: "/var/lib/billet/home"}

	for name, tc := range map[string]struct {
		j      Journal
		clause string
	}{
		"idle, owning a cgroup":      {Journal{Phase: PhaseIdle, Frozen: threeCgroups[:1]}, "still holds something"},
		"idle, its agent ended":      {Journal{Phase: PhaseIdle, AgentEnded: true}, "still holds something"},
		"idle, a home operation":     {Journal{Phase: PhaseIdle, HomeOp: homeOpUnmount}, "a home operation while"},
		"idle, of a malformed id":    {Journal{Phase: PhaseIdle, Attempt: "x"}, "naming no attempt's id"},
		"an outcome of no attempt":   {Journal{Phase: PhaseIdle, Outcome: &woken}, "answering no attempt"},
		"an undo that is no refusal": {Journal{Phase: PhaseFrozen, Attempt: attemptA, Outcome: &woken}, "no refusal"},
		"an outcome while waking": {Journal{Phase: PhaseWaking, Attempt: attemptA, Release: EndedWoken,
			Outcome: &woken}, "an outcome while waking"},
		"a mount of a home it never had": {Journal{Phase: PhaseFrozen, Attempt: attemptA, HomeMount: 3},
			"a home it never read"},
		"an attempt that is no attempt": {Journal{Phase: PhaseIdle, Done: []Ended{{Attempt: "x", By: EndedRefused}}},
			"an attempt it cannot name"},
		"an end outside the set": {Journal{Phase: PhaseIdle, Done: []Ended{{Attempt: attemptA, By: "lost"}}},
			"an attempt it cannot name"},
		"more attempts than it remembers": {Journal{Phase: PhaseIdle, Done: slices.Repeat([]Ended{{Attempt: attemptA,
			By: EndedRefused}}, maxDone+1)}, "cgroups or"},
		"a suspended guest answered woken": {Journal{Phase: PhaseSuspended, Attempt: attemptA, Outcome: &woken},
			"other than Suspended"},
		"a refusal undone owing a remount": {Journal{Phase: PhaseFrozen, Attempt: attemptA, HomeOp: homeOpRemount,
			Outcome: &Report{State: Unsettled, Why: WhySync}}, "a home operation while"},
		"waking by no request":    {Journal{Phase: PhaseWaking, Attempt: attemptA}, "by no request"},
		"a release it never made": {Journal{Phase: PhaseFrozen, Attempt: attemptA, Release: EndedWoken}, "not making"},
		"a home it never read":    {Journal{Phase: PhaseFrozen, Attempt: attemptA, HadHome: true}, "never read"},
		"a home found on no mount": {Journal{Phase: PhaseFrozen, Attempt: attemptA, HomeKnown: true, HadHome: true},
			"never read"},
		"unmounting a home it never found": {Journal{Phase: PhaseUnmounting, Attempt: attemptA, HomeKnown: true,
			HomeOp: homeOpUnmount}, "a home it never found"},
		"an agent's start known and never ended": {Journal{Phase: PhaseFrozen, Attempt: attemptA,
			AgentOwedKnown: true}, "an agent it never ended"},
		"an agent's start owed and never read": {Journal{Phase: PhaseFrozen, Attempt: attemptA, AgentEnded: true,
			AgentOwed: true}, "an agent it never ended"},
		"holders counted past fewer named": {Journal{Phase: PhaseFrozen, Attempt: attemptA, EndedMore: 1,
			Ended: []Holder{holder}}, "more holders"},
	} {
		if err := tc.j.check(); err == nil || !strings.Contains(err.Error(), tc.clause) {
			t.Errorf("%s: the check answered %v, want it refused for %q", name, err, tc.clause)
		}
	}
}

// A SUSPEND ASKED AGAIN IS HELD TO THE HOME IT FIRST FOUND: a mount at the target that is not
// the one recorded refuses it, never detaches the other, and the recorded one stands.
func TestARetriedSuspendIsHeldToTheHomeItFirstFound(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	g.journal.set(t, Journal{Phase: PhaseFrozen, Attempt: attemptA, HomeKnown: true, HadHome: true,
		HomeMount: homeMountID, AgentEnded: true, Frozen: threeCgroups[:1]})
	g.home.mountID = homeMountID + 1

	if got := g.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhyHome)) {
		t.Fatalf("a suspend asked again of another mount = %+v, want refused for its home", got)
	}

	if acts := g.agent.acts(); strings.Contains(acts, "unmount") || strings.Contains(acts, "holders") {
		t.Errorf("a suspend asked again of another mount did %s", acts)
	}
}

// A SUSPEND THAT FOUND NO HOME ASKS NO ONE WHAT HOLDS ONE, and ends no one for it: whatever is
// mounted at the target is not a home it could name holders of.
func TestASuspendThatFoundNoHomeAsksNoHolders(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	g.home.mounted = false
	g.home.holders = []Holder{{PID: 9, User: "runner", Command: "sleep", Path: "/var/lib/billet/home"}}

	if got := g.ask(suspendReq(attemptA, true)); !reflect.DeepEqual(got, Report{State: Suspended}) {
		t.Fatalf("a suspend that found no home = %+v", got)
	}

	if acts := g.agent.acts(); acts != "check,end,owed?,freeze,sync,unmounted" {
		t.Errorf("a suspend that found no home did %s", acts)
	}

	if j := g.journal.get(t); j.HadHome || j.HomeMount != 0 || !j.HomeKnown {
		t.Errorf("a suspend that found no home recorded %+v", j)
	}
}

// A UNIT WHOSE PROCESS AN END KILLED IS FROZEN WHEN SYSTEMD STARTS IT AGAIN: the freeze is
// asked again, and proved, before the sync.
func TestAUnitStartedAgainAfterItsHolderEndedIsFrozen(t *testing.T) {
	t.Parallel()

	restarted := Cgroup{Path: "system.slice/postgresql.service", Inode: 21}

	g := newBarrierGuest(t)
	g.home.holders = []Holder{{PID: 9, User: "postgres", Command: "postgres", Path: "/var/lib/billet/home"}}
	g.home.onEnd = func() { g.apps.targets = append(slices.Clone(g.apps.targets), restarted) }

	if got := g.ask(suspendReq(attemptA, true)); got.State != Suspended {
		t.Fatalf("a suspend that ended a unit's process = %+v", got)
	}

	if !g.apps.frozen[restarted.Path] || !slices.Contains(g.journal.get(t).Frozen, restarted) {
		t.Errorf("a unit started again after its holder ended runs on: frozen %v", g.apps.frozen)
	}
}

// WHETHER THE AGENT'S START IS OWED IS READ ONCE, BEFORE ANYTHING IS FROZEN, and nothing of
// the agent holds its guest: one that cannot be read is owed, and a start that cannot be
// marked or made is logged while the applications are thawed all the same.
func TestTheAgentsStartNeverHoldsItsGuest(t *testing.T) {
	t.Parallel()

	// THE READ SAYS NOT OWED, AND FAILED: the barrier, not the reader, takes it as owed.
	g := newBarrierGuest(t)
	g.agent.notOwed, g.agent.owedErr = true, errors.New("its marker's lock is held")

	if got := g.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	if j := g.journal.get(t); !j.AgentOwedKnown || !j.AgentOwed {
		t.Errorf("a start owed that could not be read was recorded owed %t, known %t", j.AgentOwed, j.AgentOwedKnown)
	}

	g.clear()
	g.agent.oweErr = errors.New("its marker's lock is held")
	g.agent.startErr = errors.New("its unit is broken")
	g.home.mounted = true

	if got := g.ask(wakeReq(attemptA)); got.State != Woken || len(g.apps.frozen) != 0 {
		t.Errorf("a wake whose agent could be neither marked nor started = %+v, left %v frozen", got, g.apps.frozen)
	}

	if acts := g.agent.acts(); acts != "mounted,"+releaseActs || strings.Contains(acts, "owed?") {
		t.Errorf("a wake whose agent could be neither marked nor started did %s", acts)
	}
}

// A RELEASE UNDER WAY IS ITS OWN REQUEST'S: an unsuspend's is never finished by a wake, nor a
// wake's by an unsuspend.
func TestAReleaseIsItsOwnRequests(t *testing.T) {
	t.Parallel()

	// AN UNSUSPEND WHOSE MOUNT AGAIN FAILED, then a wake.
	g := newBarrierGuest(t)
	if got := g.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g.home.remountErr = errors.New("unreachable")

	if got := g.ask(unsuspendReq(attemptA)); got.Why != WhyHome {
		t.Fatalf("an unsuspend whose mount failed = %+v", got)
	}

	g.home.mounted = true

	if got := g.ask(wakeReq(attemptA)); !reflect.DeepEqual(got, unsettled(WhyBarrier)) {
		t.Errorf("a wake of a guest an unsuspend is releasing = %+v, want refused", got)
	}

	// A WAKE WHOSE THAW FAILED, then an unsuspend.
	g2 := newBarrierGuest(t)
	if got := g2.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g2.home.mounted = true
	g2.apps.thawErr = errors.New("the freezer would not let go")

	if got := g2.ask(wakeReq(attemptA)); got.Why != WhyApps {
		t.Fatalf("a wake whose thaw failed = %+v", got)
	}

	if got := g2.ask(unsuspendReq(attemptA)); !reflect.DeepEqual(got, unsettled(WhyBarrier)) {
		t.Errorf("an unsuspend of a guest a wake is releasing = %+v, want refused", got)
	}
}

// A STORE THAT REPLACED THE JOURNAL AND THEN FAILED IS THE JOURNAL: an unmount it recorded is
// one that may have been asked, so nothing is released, and an unsuspend's way back is the one
// that releases the guest.
func TestAStoreThatPublishedIsTheJournal(t *testing.T) {
	t.Parallel()

	// STORES: begun, the home and the agent's end, the start owed, three cgroups, frozen, then
	// the unmount, which is replaced and fails.
	g := newBarrierGuest(t)
	g.journal.failStore, g.journal.published = 8, true

	if got := g.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhyBarrier)) {
		t.Fatalf("a suspend whose unmount's record published and failed = %+v", got)
	}

	if acts := g.agent.acts(); strings.Contains(acts, "thaw") || strings.Contains(acts, "start") {
		t.Errorf("a suspend whose unmount's record published released something: %s", acts)
	}

	if j := g.journal.get(t); j.Phase != PhaseUnmounting || len(j.Frozen) != 3 {
		t.Errorf("a suspend whose unmount's record published left its journal %+v", j)
	}

	if got := g.ask(unsuspendReq(attemptA)); got.State != Woken || len(g.apps.frozen) != 0 {
		t.Errorf("its unsuspend = %+v, left %v frozen", got, g.apps.frozen)
	}
}

// A WAKE THAT PROVED ITS HOME AND COULD NOT RECORD ITS RELEASE IS REFUSED FOR THE BARRIER, never
// for its home, whose push its node would otherwise repeat; and its journal is as it was.
func TestAWakeThatCouldNotRecordItsReleaseIsRefusedForTheBarrier(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	if got := g.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	// THE SUSPEND'S TEN STORES, THEN THE WAKE'S MOVE TO WAKING.
	g.journal.failStore = 11
	g.home.mounted = true

	if got := g.ask(wakeReq(attemptA)); !reflect.DeepEqual(got, unsettled(WhyBarrier)) {
		t.Fatalf("a wake that could not record its release = %+v", got)
	}

	if j := g.journal.get(t); j.Phase != PhaseSuspended {
		t.Errorf("a wake that could not record its release left the journal %s", j.Phase)
	}
}

// A FREEZE OR A HOLD OF THE CHECKOUT IS REFUSED WHILE THE BARRIER HOLDS THE GUEST, as the
// service answers it: a freeze held across a suspend's sync would hold that sync in the kernel.
func TestAFreezeOrAHoldIsRefusedWhileTheBarrierHoldsTheGuest(t *testing.T) {
	t.Parallel()

	for _, request := range []string{RequestFreeze, RequestHold} {
		g := newBarrierGuest(t)
		g.journal.set(t, Journal{Phase: PhaseFrozen, Attempt: attemptA})

		ctx, cancel := context.WithCancel(t.Context())

		conn, _ := serve(t, ctx, g.srv)
		got := ask(t, conn, request)

		_ = conn.Close()

		cancel()

		if !reflect.DeepEqual(got, unread(WhyBarrier)) {
			t.Errorf("a %s while the barrier holds the guest = %+v", request, got)
		}
	}
}

// A WAKE OF ANOTHER ATTEMPT THAN THE ONE SUSPENDED IS REFUSED, and releases nothing: the
// guest the node restored is not the one this suspension made.
func TestAWakeOfAnotherAttemptIsRefused(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	if got := g.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g.clear()
	g.home.mounted = true

	if got := g.ask(wakeReq(attemptB)); !reflect.DeepEqual(got, unsettled(WhyBarrier)) || g.agent.acts() != "" {
		t.Errorf("a wake of another attempt = %+v, did %s", got, g.agent.acts())
	}

	if j := g.journal.get(t); j.Phase != PhaseSuspended || j.Attempt != attemptA {
		t.Errorf("a wake of another attempt left the journal %s of %s", j.Phase, j.Attempt)
	}
}

// A SUSPEND THAT FOUND NO HOME PROVES NONE ANYWHERE WHILE IT CAN STILL UNDO: a mount of a
// home's kind left anywhere refuses it, undone and released, never held in a phase only an
// unsuspend leaves; and the way back of one suspended proves only what a wake does, so a
// mount that appeared elsewhere never holds it.
func TestASuspendThatFoundNoHomeIsNeverHeldForOne(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	g.home.mounted = false
	g.home.leftElsewhere = errors.New("an nfs4 mount remains")

	if got := g.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhyHome)) {
		t.Fatalf("a suspend that found no home and a mount elsewhere = %+v", got)
	}

	if j := g.journal.get(t); j.Phase != PhaseIdle || j.endedBy(attemptA) != EndedRefused || len(g.apps.frozen) != 0 {
		t.Errorf("a suspend refused for a mount elsewhere left %s, %v frozen", j.Phase, g.apps.frozen)
	}

	g2 := newBarrierGuest(t)
	g2.home.mounted = false

	if got := g2.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	if j := g2.journal.get(t); j.Phase != PhaseSuspended || j.HomeOp != "" {
		t.Errorf("a suspend that found no home left %s (%q)", j.Phase, j.HomeOp)
	}

	g2.clear()
	g2.home.leftElsewhere = errors.New("an nfs4 mount remains")

	if got := g2.ask(unsuspendReq(attemptA)); got.State != Woken || len(g2.apps.frozen) != 0 {
		t.Errorf("an unsuspend of a guest suspended with no home = %+v, left %v frozen", got, g2.apps.frozen)
	}

	if acts := g2.agent.acts(); !strings.HasPrefix(acts, "mounted,") {
		t.Errorf("an unsuspend of a guest suspended with no home did %s", acts)
	}

	if g2.home.expected[len(g2.home.expected)-1] {
		t.Error("an unsuspend of a guest suspended with no home expected one mounted")
	}
}

// AN AGENT ITS END NEVER STOPPED IS NEVER STARTED AGAIN BY THE UNDO: the marker, read where
// nothing was frozen, says whether the end stopped it.
func TestAnAgentItsEndNeverStoppedIsNotStartedAgain(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	g.agent.endErr = errors.New("the marker's lock was held")
	g.agent.notOwed = true

	if got := g.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhyAgent)) {
		t.Fatalf("a suspend whose agent did not end = %+v", got)
	}

	if acts := g.agent.acts(); acts != "check,end,owed?" {
		t.Errorf("a suspend whose agent's end stopped nothing did %s", acts)
	}
}

// A HOLDER LEFT ONCE EVERYTHING IS FROZEN AGAIN REFUSES THE SUSPEND WHILE IT CAN BE UNDONE,
// named, never only as the unmount's failure.
func TestAHolderLeftAfterTheEndRefusesBeforeTheUnmount(t *testing.T) {
	t.Parallel()

	stubborn := Holder{PID: 9, User: "postgres", Command: "postgres", Path: "/var/lib/billet/home"}

	g := newBarrierGuest(t)
	g.home.holders = []Holder{stubborn}
	g.home.afterEnd = []Holder{stubborn}

	got := g.ask(suspendReq(attemptA, true))
	if got.State != Unsettled || got.Why != WhyHolders || !reflect.DeepEqual(got.Holders, []Holder{stubborn}) {
		t.Fatalf("a suspend whose holder outlived its end = %+v", got)
	}

	if acts := g.agent.acts(); strings.Contains(acts, "unmount") || strings.Contains(acts, "sync") {
		t.Errorf("a suspend whose holder outlived its end did %s", acts)
	}

	if j := g.journal.get(t); j.Phase != PhaseIdle || len(g.apps.frozen) != 0 {
		t.Errorf("a suspend whose holder outlived its end left %s, %v frozen", j.Phase, g.apps.frozen)
	}
}

// A WAKE OF A GUEST SUSPENDED WITH NO HOME EXPECTS NONE, and releases it either way its node
// pushed: none, or the confirmed one.
func TestAWakeOfAGuestSuspendedWithNoHomeExpectsNone(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	g.home.mounted = false

	if got := g.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	if got := g.ask(wakeReq(attemptA)); got.State != Woken || len(g.apps.frozen) != 0 {
		t.Errorf("a wake of a guest suspended with no home = %+v, left %v frozen", got, g.apps.frozen)
	}

	if len(g.home.expected) != 1 || g.home.expected[0] {
		t.Errorf("a wake of a guest suspended with no home expected %v", g.home.expected)
	}
}

// A SUSPEND ASKED AGAIN THAT FINDS A HOME WHERE IT FOUND NONE IS REFUSED FOR ITS HOME, and
// asks nothing of what it never found.
func TestARetriedSuspendThatFindsAHomeItNeverFoundIsRefused(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	g.journal.set(t, Journal{Phase: PhaseFrozen, Attempt: attemptA, HomeKnown: true, AgentEnded: true,
		AgentOwedKnown: true, AgentOwed: true, Frozen: threeCgroups[:1]})
	g.home.mounted = true

	if got := g.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhyHome)) {
		t.Fatalf("a suspend asked again that found a home it never found = %+v", got)
	}

	if acts := g.agent.acts(); strings.Contains(acts, "holders") || strings.Contains(acts, "unmount") {
		t.Errorf("a suspend asked again that found a home it never found did %s", acts)
	}
}

// THE HOLDERS A SUSPEND RECORDS ACROSS ITS RUNS ARE EACH COUNTED ONCE: a batch scanned again
// after a restart adds neither a named pid twice nor its unnamed count again.
func TestHoldersRecordedAcrossRunsAreCountedOnce(t *testing.T) {
	t.Parallel()

	var batch []Holder
	for pid := range MaxHolders + 3 {
		batch = append(batch, Holder{PID: 100 + pid, User: "runner", Command: "sleep", Path: "/var/lib/billet/home"})
	}

	named, more := mergeHolders(nil, 0, batch)
	if len(named) != MaxHolders || more != 3 {
		t.Fatalf("a first batch of %d recorded %d named and %d more", len(batch), len(named), more)
	}

	again, moreAgain := mergeHolders(named, more, batch)
	if !reflect.DeepEqual(again, named) || moreAgain != 3 {
		t.Errorf("the same batch scanned again recorded %d named and %d more, want %d and 3", len(again), moreAgain,
			len(named))
	}

	if _, grown := mergeHolders(named, more, append(slices.Clone(batch), Holder{PID: 999, User: "runner",
		Command: "sleep", Path: "/var/lib/billet/home"})); grown != 4 {
		t.Errorf("a batch one larger counted %d more, want 4", grown)
	}
}

// WHAT SHARES THE AGENT'S MARKER IS THAWED WITH ITS UNIT, BEFORE ITS START: a supervisor the
// freeze caught holding the marker's lock would hold the start back.
func TestTheAgentsHelpersAreThawedBeforeItsStart(t *testing.T) {
	t.Parallel()

	supervisor := Cgroup{Path: "system.slice/billet-guest-agent-supervise.service", Inode: 31}

	g := newBarrierGuest(t)
	g.apps.targets = append(slices.Clone(threeCgroups), supervisor)
	g.srv.Barrier.AgentHelpers = []string{supervisor.Path}

	if got := g.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g.clear()

	if got := g.ask(unsuspendReq(attemptA)); got.State != Woken {
		t.Fatal(got)
	}

	acts := g.agent.acts()
	thawed, started := strings.Index(acts, "thaw:"+supervisor.Path), strings.Index(acts, "start")

	if thawed < 0 || started < 0 || thawed > started {
		t.Errorf("an unsuspend did %s; want the agent's supervisor thawed before its start", acts)
	}
}

// AN AGENT IS ENDED AGAIN WHILE NOTHING IS FROZEN, since its supervisor may have started it
// once its settle lapsed, and whether its start is owed is read again from the marker that
// end leaves, never kept from the first; once anything is frozen it is never asked again.
func TestAnAgentIsEndedAgainOnlyWhileNothingIsFrozen(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	g.journal.set(t, Journal{Phase: PhaseFreezing, Attempt: attemptA, HomeKnown: true, HadHome: true,
		HomeMount: homeMountID, AgentEnded: true, AgentOwedKnown: true})

	if got := g.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	if acts := g.agent.acts(); !strings.HasPrefix(acts, "check,end,owed?,freeze") {
		t.Errorf("a suspend asked again with nothing frozen did %s, want the agent ended again first", acts)
	}

	if j := g.journal.get(t); !j.AgentOwedKnown || !j.AgentOwed {
		t.Error("an agent's second end did not read its start owed from the marker it left")
	}

	// ITS SECOND END REFUSED: the undo reads the marker, never the first end's "not owed".
	g2 := newBarrierGuest(t)
	g2.journal.set(t, Journal{Phase: PhaseFreezing, Attempt: attemptA, HomeKnown: true, HadHome: true,
		HomeMount: homeMountID, AgentEnded: true, AgentOwedKnown: true})
	g2.agent.endErr = errors.New("it would not end")

	if got := g2.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhyAgent)) {
		t.Fatalf("a suspend whose second end failed = %+v", got)
	}

	if acts := g2.agent.acts(); acts != "check,end,owed?,owe,start" {
		t.Errorf("a suspend whose second end failed did %s, want its start read and made", acts)
	}

	// ONCE ANYTHING IS FROZEN, OR FROZEN WHOLE: never asked again.
	for _, phase := range []Phase{PhaseFreezing, PhaseFrozen} {
		g3 := newBarrierGuest(t)
		held := Journal{Phase: phase, Attempt: attemptA, HomeKnown: true, HadHome: true, HomeMount: homeMountID,
			AgentEnded: true, AgentOwedKnown: true, AgentOwed: true}

		if phase == PhaseFreezing {
			held.Frozen = threeCgroups[:1]
		}

		g3.journal.set(t, held)

		if got := g3.ask(suspendReq(attemptA, false)); got.State != Suspended {
			t.Fatal(got)
		}

		if acts := g3.agent.acts(); strings.Contains(acts, "end") {
			t.Errorf("a suspend asked again %s did %s, want no end", phase, acts)
		}
	}
}

// A GUEST SUSPENDED WITH NO HOME ANSWERS A SUSPEND ASKED AGAIN AS IT WAS ANSWERED, once none is
// proved anywhere; and a service restarted mid-suspend of one keeps holding it to none.
func TestASuspendWithNoHomeIsCarriedAcrossARestart(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	g.home.mounted = false

	if got := g.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g.restart()

	if got := g.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Errorf("a guest suspended with no home asked again = %+v", got)
	}

	g.clear()
	g.home.leftElsewhere = errors.New("an nfs4 mount remains")

	if got := g.ask(suspendReq(attemptA, false)); got.State == Suspended {
		t.Errorf("a guest suspended with no home and a home's mount since was answered %+v", got)
	}

	g2 := newBarrierGuest(t)
	g2.home.mounted = false
	g2.journal.set(t, Journal{Phase: PhaseFrozen, Attempt: attemptA, HomeKnown: true, AgentEnded: true,
		AgentOwedKnown: true, AgentOwed: true, Frozen: threeCgroups[:1]})
	g2.restart()

	if got := g2.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatalf("a restarted suspend with no home = %+v", got)
	}

	if acts := strings.Split(g2.agent.acts(), ","); slices.Contains(acts, "holders") || slices.Contains(acts, "unmount") {
		t.Errorf("a restarted suspend with no home did %s", acts)
	}
}

// THE HOLDERS A SUSPEND ENDS ARE RECORDED BESIDE THOSE AN EARLIER RUN OF ITS ATTEMPT ENDED, and
// answered together.
func TestHoldersEndedAcrossARestartAreAnsweredTogether(t *testing.T) {
	t.Parallel()

	first := Holder{PID: 7, User: "runner", Command: "bash", Path: "/var/lib/billet/home"}
	second := Holder{PID: 9, User: "runner", Command: "sleep", Path: "/var/lib/billet/home"}

	g := newBarrierGuest(t)
	g.journal.set(t, Journal{Phase: PhaseFrozen, Attempt: attemptA, HomeKnown: true, HadHome: true,
		HomeMount: homeMountID, AgentEnded: true, AgentOwedKnown: true, AgentOwed: true,
		Frozen: threeCgroups[:1], Ended: []Holder{first}})
	// THE FIRST WAS ENDED BY THE EARLIER RUN: the scan finds the second alone.
	g.home.holders = []Holder{second}
	g.restart()

	got := g.ask(suspendReq(attemptA, true))
	if got.State != Suspended || !reflect.DeepEqual(got.Holders, []Holder{first, second}) {
		t.Errorf("a suspend ending holders after a restart = %+v, want both named", got)
	}
}

// A WAKE SETS A GUEST'S CLOCK THAT IS AHEAD OF ITS NODE'S BACK to the node's time, and a clock
// that cannot be set releases nothing.
func TestAWakeSetsAClockAheadBackAndReleasesNothingOnAClockItCannotSet(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	if got := g.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g.home.mounted = true
	behind := wakeReq(attemptA)
	behind.at = guestNow.Add(-time.Hour)

	if got := g.ask(behind); got.State != Woken || len(g.clocked) != 1 || g.clocked[0].Before(behind.at) ||
		g.clocked[0].After(guestNow) {
		t.Errorf("a wake behind the guest's clock = %+v, set it to %v, want about %v", got, g.clocked, behind.at)
	}

	g2 := newBarrierGuest(t)
	g2.srv.Barrier.SetClock = func(time.Time) error { return errors.New("the clock is not ours to set") }

	if got := g2.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g2.clear()
	g2.home.mounted = true

	late := wakeReq(attemptA)
	late.at = guestNow.Add(time.Hour)

	if got := g2.ask(late); !reflect.DeepEqual(got, unsettled(WhyClock)) {
		t.Errorf("a wake whose clock could not be set = %+v", got)
	}

	if acts := g2.agent.acts(); strings.Contains(acts, "thaw") || strings.Contains(acts, "start") {
		t.Errorf("a wake whose clock could not be set did %s", acts)
	}
}

// A JOURNAL THAT CANNOT BE READ REFUSES EVERY BARRIER REQUEST, and nothing is begun or let go
// over a guest it may hold.
func TestAnUnreadableJournalRefusesEveryBarrierRequest(t *testing.T) {
	t.Parallel()

	for _, req := range []barrierRequest{suspendReq(attemptA, false), wakeReq(attemptA), unsuspendReq(attemptA)} {
		g := newBarrierGuest(t)
		g.journal.loadErr = errors.New("unreadable")

		if got := g.ask(req); !reflect.DeepEqual(got, unsettled(WhyBarrier)) || g.agent.acts() != "" {
			t.Errorf("a %s over an unreadable journal = %+v, did %s", req.kind, got, g.agent.acts())
		}
	}
}

// AN IDLE BARRIER REMEMBERS HOW EACH ATTEMPT ENDED: a late request of one is refused, or answered
// as it was answered, never run again; a wake and an unsuspend asked again are answered Woken,
// and an unsuspend of one refused or never begun is answered Woken, all with nothing done.
func TestAnIdleBarrierAnswersEachAttemptAsItEnded(t *testing.T) {
	t.Parallel()

	attemptC := strings.Repeat("c", 32)

	g := newBarrierGuest(t)

	// A WOKEN, B UNSUSPENDED, C REFUSED, D NEVER BEGUN.
	if got := g.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g.home.mounted = true

	if got := g.ask(wakeReq(attemptA)); got.State != Woken {
		t.Fatal(got)
	}

	if got := g.ask(suspendReq(attemptB, false)); got.State != Suspended {
		t.Fatal(got)
	}

	if got := g.ask(unsuspendReq(attemptB)); got.State != Woken {
		t.Fatal(got)
	}

	g.agent.syncErr = errors.New("failed")

	if got := g.ask(suspendReq(attemptC, false)); got.Why != WhySync {
		t.Fatal(got)
	}

	g.agent.syncErr = nil

	attemptD := strings.Repeat("d", 32)
	if got := g.ask(unsuspendReq(attemptD)); got.State != Woken {
		t.Fatal(got)
	}

	g.clear()

	for _, tc := range []struct {
		req  barrierRequest
		want Report
	}{
		{wakeReq(attemptA), Report{State: Woken}},
		{unsuspendReq(attemptB), Report{State: Woken}},
		{unsuspendReq(attemptC), Report{State: Woken}},
		{unsuspendReq(attemptD), Report{State: Woken}},
		{suspendReq(attemptA, false), unsettled(WhyBarrier)},
		{suspendReq(attemptB, false), unsettled(WhyBarrier)},
		{suspendReq(attemptD, false), unsettled(WhyBarrier)},
		{wakeReq(attemptB), unsettled(WhyBarrier)},
		{unsuspendReq(attemptA), unsettled(WhyBarrier)},
	} {
		if got := g.ask(tc.req); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("an idle barrier asked %s of %.4s = %+v, want %+v", tc.req.kind, tc.req.attempt, got, tc.want)
		}
	}

	if acts := g.agent.acts(); acts != "" {
		t.Errorf("an idle barrier answering ended attempts did %s", acts)
	}
}

// A FREEZE OF THE CHECKOUT HOLDS THE BARRIER WHILE IT HOLDS: a suspend asked meanwhile is busy,
// never begun under a freeze that would hold its sync in the kernel.
func TestAFreezeHeldKeepsTheBarrierBusy(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	g.srv.Checkout = &fakeCheckout{report: Report{State: Saved}}

	held, heldDone := serve(t, t.Context(), g.srv)
	if rep := ask(t, held, RequestFreeze); rep.State != Saved {
		t.Fatalf("the freeze answered %+v", rep)
	}

	other, _ := serve(t, t.Context(), g.srv)
	defer func() { _ = other.Close() }()

	if got, err := Suspend(other, attemptA, false, false); err != nil || !reflect.DeepEqual(got, unsettled(WhyBusy)) {
		t.Errorf("a suspend while a freeze held = %+v, %v", got, err)
	}

	if acts := g.agent.acts(); acts != "" {
		t.Errorf("a suspend while a freeze held did %s", acts)
	}

	_ = held.Close()
	<-heldDone
}

// A GUEST SUSPENDED WITH NO HOME IS RELEASED BY ITS WAKE WITH THE CONFIRMED HOME ITS NODE PUSHED,
// and its unsuspend refuses a home that is not the confirmed one.
func TestAGuestSuspendedWithNoHomeTakesTheHomePushedAndNoOther(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	g.home.mounted = false

	if got := g.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g.home.mounted = true

	if got := g.ask(wakeReq(attemptA)); got.State != Woken {
		t.Errorf("a wake of a guest suspended with no home and its home pushed = %+v", got)
	}

	g2 := newBarrierGuest(t)
	g2.home.mounted = false

	if got := g2.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g2.home.mountedErr = errors.New("another home")

	if got := g2.ask(unsuspendReq(attemptA)); !reflect.DeepEqual(got, unsettled(WhyHome)) || len(g2.apps.frozen) == 0 {
		t.Errorf("an unsuspend of a guest suspended with no home and another home there = %+v", got)
	}

	if j := g2.journal.get(t); j.Phase != PhaseWaking || j.HomeOp != homeOpRemount {
		t.Errorf("an unsuspend refused for its home left %s (%q), want its mount owed", j.Phase, j.HomeOp)
	}

	g2.home.mountedErr = nil
	g2.restart()

	if got := g2.ask(unsuspendReq(attemptA)); got.State != Woken || len(g2.apps.frozen) != 0 {
		t.Errorf("the unsuspend asked again of a restarted service = %+v", got)
	}
}

// A RELEASE ITS ASKER GAVE UP ON BEFORE ITS AGENT'S START WAS KNOWN MADE KEEPS THE START OWED:
// the way back asked again makes it, never forgets it.
func TestAReleaseGivenUpKeepsItsAgentsStartOwed(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	if got := g.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g.home.mounted = true

	// ITS START CUT SHORT BY ITS ASKER'S END, never known made.
	ctx, cancel := context.WithCancel(t.Context())
	g.agent.onStart = func() { cancel() }
	g.agent.startErr = errors.New("the unit's reload was cut short")

	if got := g.srv.barrierAnswer(ctx, wakeReq(attemptA)); got.State == Woken {
		t.Fatalf("a wake given up during its agent's start = %+v", got)
	}

	if j := g.journal.get(t); !j.AgentEnded {
		t.Error("a wake given up during its agent's start forgot the start it owes")
	}

	g.agent.onStart, g.agent.startErr = nil, nil

	if got := g.ask(wakeReq(attemptA)); got.State != Woken || len(g.apps.frozen) != 0 {
		t.Errorf("the wake asked again = %+v, left %v frozen", got, g.apps.frozen)
	}

	// A START MADE IS DONE, WHATEVER BECAME OF ITS ASKER: released, never started twice.
	g2 := newBarrierGuest(t)
	if got := g2.ask(suspendReq(attemptA, false)); got.State != Suspended {
		t.Fatal(got)
	}

	g2.home.mounted = true

	ctx2, cancel2 := context.WithCancel(t.Context())
	g2.agent.onStart = func() { cancel2() }

	g2.srv.barrierAnswer(ctx2, wakeReq(attemptA))

	if j := g2.journal.get(t); j.AgentEnded {
		t.Error("a start made and then given up on was left owed, to be made again")
	}
}

// A FREEZE ASKED AGAIN BEFORE AN UNMOUNT ASKED AGAIN THAT CANNOT BE PROVED REFUSES IT, and asks
// no unmount: the guest stays held for its unsuspend, nothing undone.
func TestAnUnmountAskedAgainIsRefusedForAFreezeNotProved(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	g.journal.set(t, Journal{Phase: PhaseUnmounting, Attempt: attemptA, HomeKnown: true, HadHome: true,
		HomeMount: homeMountID, AgentEnded: true, AgentOwedKnown: true, AgentOwed: true,
		Frozen: threeCgroups[:1], HomeOp: homeOpUnmount})
	g.apps.freezeErr = errors.New("a cgroup would not read frozen")

	if got := g.ask(suspendReq(attemptA, false)); !reflect.DeepEqual(got, unsettled(WhyApps)) {
		t.Fatalf("an unmount asked again over a freeze not proved = %+v", got)
	}

	if acts := strings.Split(g.agent.acts(), ","); slices.Contains(acts, "unmount") || slices.Contains(acts, "thaw:"+agentCgroup) {
		t.Errorf("an unmount asked again over a freeze not proved did %v", acts)
	}

	if j := g.journal.get(t); j.Phase != PhaseUnmounting {
		t.Errorf("an unmount asked again over a freeze not proved left %s", j.Phase)
	}
}

// AN OWNER'S START OF THE AGENT IS REFUSED WHILE THE BARRIER HOLDS THE GUEST, never admitted:
// a suspend ends the agent and its own way back starts it again.
func TestAnOwnersStartIsRefusedWhileTheBarrierHoldsTheGuest(t *testing.T) {
	t.Parallel()

	for _, request := range []string{RequestStartAgent, RequestRestartAgent} {
		g := newBarrierGuest(t)
		g.journal.set(t, Journal{Phase: PhaseFrozen, Attempt: attemptA})

		starter := &fakeStarter{}
		g.srv.Starter = starter

		conn, _ := serve(t, t.Context(), g.srv)
		got := ask(t, conn, request)

		_ = conn.Close()

		if !reflect.DeepEqual(got, unsettled(WhyBarrier)) {
			t.Errorf("a %s while the barrier holds the guest = %+v", request, got)
		}

		starter.mu.Lock()
		admitted := len(starter.restarts)
		starter.mu.Unlock()

		if admitted != 0 {
			t.Errorf("a %s while the barrier holds the guest was asked of the starter %d times", request, admitted)
		}
	}
}

// A SUSPEND REFUSED PARTWAY THROUGH ENDING ITS HOLDERS SAYS WHAT IT ENDED, TO A NODE THAT ASKED (#1685):
// the holders listed again are those it was refused for, and those it recorded and are listed no more are
// those it ended, never one still running; asked without RequestSaysEnded it says only the refusal, as an
// older reader takes it.
func TestARefusedSuspendSaysWhatItEndedWhenAsked(t *testing.T) {
	t.Parallel()

	held := []Holder{{PID: 101, User: "runner", Command: "vim", Path: "/var/lib/billet/home/.claude"},
		{PID: 102, User: "runner", Command: "less", Path: "/var/lib/billet/home/notes"}}

	ask := func(t *testing.T, saysEnded bool) Report {
		t.Helper()

		g := newBarrierGuest(t)
		g.home.holders, g.home.afterEnd, g.home.endErr = held, held[1:], errors.New("one would not end")

		return g.ask(barrierRequest{kind: RequestSuspend, attempt: attemptA, endHolders: true, saysEnded: saysEnded})
	}

	got := ask(t, true)
	if got.State != Unsettled || got.Why != WhyHolders || !reflect.DeepEqual(got.Ended, held[:1]) ||
		!reflect.DeepEqual(got.Holders, held[1:]) {
		t.Fatalf("a refused suspend asked what it ended = %+v, want the one still there refused for and the "+
			"other ended", got)
	}

	// NOTHING SIGNALLED, the end refused before any for a kept cgroup's holder, while another let go of the
	// home by itself: none is said ended, never the one that only stopped holding it.
	g := newBarrierGuest(t)
	g.home.holders, g.home.afterEnd, g.home.endErr = held, held[1:], errors.New("a kept cgroup's")
	g.home.signal = func([]Holder) []Holder { return nil }

	if got := g.ask(barrierRequest{kind: RequestSuspend, attempt: attemptA, endHolders: true,
		saysEnded: true}); len(got.Ended) != 0 || !reflect.DeepEqual(got.Holders, held[1:]) {
		t.Errorf("a suspend whose end signalled none said %+v, want the one still there refused for and none ended",
			got)
	}

	// ENDED WHOLE, THEN REFUSED FOR ANOTHER REASON: those it ended are said beside it.
	g = newBarrierGuest(t)
	g.home.holders = held
	g.agent.syncErr = errors.New("the disk is full")

	if got := g.ask(barrierRequest{kind: RequestSuspend, attempt: attemptA, endHolders: true,
		saysEnded: true}); got.Why != WhySync || !reflect.DeepEqual(got.Ended, held) {
		t.Errorf("a suspend that ended its holders and then could not sync said %+v, want them said ended", got)
	}

	if _, err := Encode(got); err != nil {
		t.Errorf("a refusal naming what it ended does not encode: %v", err)
	}

	if got := ask(t, false); len(got.Ended) != 0 || got.EndedMore != 0 {
		t.Errorf("a refused suspend not asked what it ended said %+v", got)
	}

	// THE SAME REFUSAL ANSWERED AGAIN says what it ended only to a request that asks it.
	again := newBarrierGuest(t)
	again.home.holders, again.home.afterEnd, again.home.endErr = held, held[1:], errors.New("one would not end")

	first := again.ask(barrierRequest{kind: RequestSuspend, attempt: attemptA, endHolders: true, saysEnded: true})

	replayed := again.ask(barrierRequest{kind: RequestSuspend, attempt: attemptA, endHolders: true})
	if len(first.Ended) == 0 || len(replayed.Ended) != 0 || replayed.EndedMore != 0 ||
		!reflect.DeepEqual(replayed.Holders, first.Holders) {
		t.Errorf("the refusal answered again without the ask said %+v (first %+v), want its holders alone", replayed,
			first)
	}
}

// A SUSPEND'S REQUEST TAKES RequestSaysEnded ONLY AFTER RequestEndHolders (#1685), and nothing past it.
func TestSaysEndedFollowsEndHoldersAlone(t *testing.T) {
	t.Parallel()

	for line, ok := range map[string]bool{
		RequestSuspend + " " + attemptA + " " + RequestEndHolders + " " + RequestSaysEnded:        true,
		RequestSuspend + " " + attemptA + " " + RequestSaysEnded:                                  false,
		RequestSuspend + " " + attemptA + " " + RequestSaysEnded + " " + RequestEndHolders:        false,
		RequestSuspend + " " + attemptA + " " + RequestEndHolders + " " + RequestSaysEnded + " x": false,
	} {
		req, parsed := parseBarrierRequest(line)
		if parsed != ok || (ok && (!req.endHolders || !req.saysEnded)) {
			t.Errorf("%q parsed %t (%+v), want %t", line, parsed, req, ok)
		}
	}
}

// WHAT A REFUSAL ENDED IS READ ONLY BESIDE A REFUSAL, bounded as its holders are (#1685).
func TestEndedHoldersAreReadOnlyBesideARefusal(t *testing.T) {
	t.Parallel()

	one := []Holder{{PID: 101, User: "runner", Command: "vim", Path: "/var/lib/billet/home/.claude"}}

	for name, c := range map[string]struct {
		r  Report
		ok bool
	}{
		"beside a holders refusal":   {Report{State: Unsettled, Why: WhyHolders, Ended: one}, true},
		"beside a suspended answer":  {Report{State: Suspended, Ended: one}, false},
		"beside another refusal":     {Report{State: Unsettled, Why: WhySync, Ended: one}, true},
		"counted beyond fewer named": {Report{State: Unsettled, Why: WhyHolders, Ended: one, EndedMore: 1}, false},
		"a count below zero":         {Report{State: Unsettled, Why: WhyHolders, EndedMore: -1}, false},
		"a holder that is not one":   {Report{State: Unsettled, Why: WhyHolders, Ended: []Holder{{}}}, false},
	} {
		if err := c.r.Check(); (err == nil) != c.ok {
			t.Errorf("%s: check = %v, want ok %t", name, err, c.ok)
		}
	}
}

// HOLDERS RECORDED BUT NEVER PROVED ENDED ARE NEVER SAID ENDED (#1685): a service started again after the
// record and before their end returned, refused next, says none ended, since they may still run.
func TestHoldersRecordedButNotProvedAreNeverSaidEnded(t *testing.T) {
	t.Parallel()

	recorded := []Holder{{PID: 101, User: "runner", Command: "vim", Path: "/var/lib/billet/home/.claude"}}

	g := newBarrierGuest(t)
	g.apps.targets = threeCgroups[:1]
	g.apps.frozen[agentCgroup] = true
	g.home.mounted = true
	g.home.holders, g.home.holdersErr = recorded, errors.New("the mount table could not be read")

	g.journal.set(t, Journal{Attempt: attemptA, Phase: PhaseFrozen, Frozen: []Cgroup{threeCgroups[0]},
		AgentEnded: true, HomeKnown: true, HadHome: true, HomeMount: homeMountID, AgentOwedKnown: true,
		AgentOwed: true, Ended: recorded})

	g.restart()

	got := g.ask(barrierRequest{kind: RequestSuspend, attempt: attemptA, endHolders: true, saysEnded: true})
	if got.State != Unsettled || len(got.Ended) != 0 || got.EndedMore != 0 {
		t.Fatalf("a refusal with holders recorded and never proved ended said %+v, want none ended", got)
	}
}
