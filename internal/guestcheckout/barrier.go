package guestcheckout

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"
)

// A WORKSPACE'S SUSPENSION, AS ITS GUEST PREPARES FOR IT AND IS RELEASED FROM IT (#514,
// ADR-017). Before the node pauses the VM, the coding agent ends, every application is
// frozen, the processes holding the owner's home are named (or, at its owner's asking,
// ended), the home and the checkout are synced and the home is unmounted, so a restore
// never continues on a mounted client of the home. On the way back (a wake once the node
// has loaded the suspension and pushed its new compute's home, or an unsuspend once an
// aborted suspend's VM runs on), the home is proved mounted or mounted again, the clock is
// set, the agent starts, and the applications are thawed last.
//
// A JOURNALLED STATE MACHINE. Every change the barrier makes, and every decision it acts on
// (a refusal it is undoing, a release it is making, the home it found), is written to its
// journal before it is made, so a checkout service that restarts mid-barrier (it is
// Restart=always) reads where it was and continues, and a thaw releases only what the
// journal owns. What the guest says decides nothing for the node but whether it pauses and
// whether it releases.

// Phase is where the barrier is.
type Phase string

const (
	// PhaseIdle holds nothing: no suspend under way, or the last one answered and released.
	PhaseIdle Phase = "idle"
	// PhaseFreezing is a suspend begun: the agent may be ending, and the cgroups its journal
	// names may be frozen. With an outcome recorded, it is a refusal being undone.
	PhaseFreezing Phase = "freezing"
	// PhaseFrozen is every application proved frozen, the holders and the sync still to come.
	// With an outcome recorded, it is a refusal being undone.
	PhaseFrozen Phase = "frozen"
	// PhaseUnmounting is a suspend whose unmount of the home may have begun: from here on
	// nothing is thawed before the home is proved mounted again.
	PhaseUnmounting Phase = "unmounting"
	// PhaseSuspended is a suspend answered Suspended: the home unmounted, everything else
	// held, waiting for a wake (restored) or an unsuspend (aborted).
	PhaseSuspended Phase = "suspended"
	// PhaseWaking is a release under way, by the wake or the unsuspend its journal names.
	PhaseWaking Phase = "waking"
)

// valid says p is one of the barrier's phases.
func (p Phase) valid() bool {
	switch p {
	case PhaseIdle, PhaseFreezing, PhaseFrozen, PhaseUnmounting, PhaseSuspended, PhaseWaking:
		return true
	default:
		return false
	}
}

// detachable says a suspend in phase p may have begun to unmount the home: from here only a
// way back that proves the home mounted again releases anything.
func (p Phase) detachable() bool {
	return p == PhaseUnmounting || p == PhaseSuspended
}

// undoing says p is one in which a recorded refusal is undone.
func (p Phase) undoing() bool { return p == PhaseFreezing || p == PhaseFrozen }

// Cgroup is one cgroup the barrier froze, by its path beneath the cgroup root and the inode
// of its directory: a thaw releases it only while the path is still that directory, never a
// unit that replaced it under the same name.
type Cgroup struct {
	Path  string `json:"path"`
	Inode uint64 `json:"inode"`
}

// HomeState is what a suspend found of the owner's home before it changed anything: whether
// one was mounted, and the kernel's id of that mount, which its holders and its unmount are
// held to.
type HomeState struct {
	Mounted bool
	Mount   uint64
}

// How an attempt ended here.
const (
	// EndedRefused is a suspend refused and undone, its guest released.
	EndedRefused = "refused"
	// EndedWoken is a restored suspension released by its wake.
	EndedWoken = "wake"
	// EndedUnsuspended is an aborted suspend released by its unsuspend.
	EndedUnsuspended = "unsuspend"
	// EndedUnbegun is an unsuspend of an attempt that never began here.
	EndedUnbegun = "unbegun"
)

// Ended is one attempt that ended here, and how.
type Ended struct {
	Attempt string `json:"attempt"`
	By      string `json:"by"`
}

// Journal is the barrier's record of where it is, written before every change it makes.
type Journal struct {
	Phase Phase `json:"phase"`
	// Attempt is the suspend this journal is about, the generation it captures: a request of
	// any other attempt is refused while the barrier holds the guest.
	Attempt string `json:"attempt,omitempty"`
	// Frozen are the cgroups this barrier froze, or recorded before freezing, and has not
	// let go of.
	Frozen []Cgroup `json:"frozen,omitempty"`
	// HomeKnown says this suspend has read its home, once: HadHome whether one was mounted,
	// and HomeMount which mount. Every later read of it is held to that first one; an unmount
	// is held to the mount, an unsuspend mounts the home again only where there was one, and a
	// wake requires the home its node pushed only where there was one.
	HomeKnown bool   `json:"home_known,omitempty"`
	HadHome   bool   `json:"had_home,omitempty"`
	HomeMount uint64 `json:"home_mount,omitempty"`
	// AgentEnded says this attempt's suspend asked the agent to end, so the way back starts
	// it; AgentOwedKnown and AgentOwed, read once its end returned and before anything was
	// frozen, whether that end found an agent, whose start is owed whatever consumed the
	// settle's marker meanwhile.
	AgentEnded     bool `json:"agent_ended,omitempty"`
	AgentOwedKnown bool `json:"agent_owed_known,omitempty"`
	AgentOwed      bool `json:"agent_owed,omitempty"`
	// Ended are the holders of the home this suspend ended at its owner's asking, recorded
	// before any was signalled, and EndedMore how many more there were. EndedProved says they are
	// proved ended (#1685): once their end returned, or trimmed to those signalled and holding the
	// home no more after an end that failed; never between the record and that proof.
	Ended       []Holder `json:"ended,omitempty"`
	EndedMore   int      `json:"ended_more,omitempty"`
	EndedProved bool     `json:"ended_proved,omitempty"`
	// HomeOp is a home operation ("unmount" or "remount") begun and not seen to return: a
	// kernel operation that outlived its bound is left visible as needing recovery.
	HomeOp string `json:"home_op,omitempty"`
	// Release is the request releasing the guest in PhaseWaking, and the one that released
	// it in PhaseIdle: EndedWoken or EndedUnsuspended.
	Release string `json:"release,omitempty"`
	// Outcome is what this attempt was answered: in PhaseFreezing or PhaseFrozen, a refusal
	// decided and being undone; in PhaseSuspended, its Suspended; in PhaseIdle, the refusal or
	// the release it ended on, which a duplicate of it is answered again.
	Outcome *Report `json:"outcome,omitempty"`
	// Done are the attempts that ended here, the newest last, so a request of one delivered
	// late is never run again.
	Done []Ended `json:"done,omitempty"`
}

// The home operations a journal names.
const (
	homeOpUnmount = "unmount"
	homeOpRemount = "remount"
)

// HomeOpRemount is the home operation a journal names while an unsuspend owes the home's
// mount again: the receiver takes a push then too, so a document gone stale is replaced.
const HomeOpRemount = homeOpRemount

// The journal's bounds, chosen so the largest journal they admit is far inside what its
// reader reads (maxJournal): every cgroup at its longest, doubled by JSON's escapes, every
// holder and every attempt beside them. A suspend refuses a cgroup past them before it is
// frozen, so no recorded freeze ever needs a write that cannot be made.
const (
	maxFrozen     = 512
	maxCgroupPath = 512
	maxDone       = 16
)

// check refuses a journal the barrier would not write, and one whose phase contradicts what
// it holds.
func (j Journal) check() error {
	switch {
	case !j.Phase.valid():
		return errors.New("guestcheckout: a barrier journal in no phase of the set")
	case j.Phase != PhaseIdle && !isAttempt(j.Attempt):
		return errors.New("guestcheckout: a barrier journal holding the guest for no attempt")
	case j.Attempt != "" && !isAttempt(j.Attempt):
		return errors.New("guestcheckout: a barrier journal naming no attempt's id")
	case len(j.Frozen) > maxFrozen || len(j.Done) > maxDone:
		return fmt.Errorf("guestcheckout: a barrier journal naming more than %d cgroups or %d attempts", maxFrozen,
			maxDone)
	case len(j.Ended) > MaxHolders || j.EndedMore < 0 || j.EndedMore > MaxCount ||
		(j.EndedMore > 0 && len(j.Ended) < MaxHolders):
		return errors.New("guestcheckout: a barrier journal naming more holders than an answer may")
	case j.HomeOp != "" && j.HomeOp != homeOpUnmount && j.HomeOp != homeOpRemount:
		return errors.New("guestcheckout: a barrier journal naming a home operation outside the set")
	case j.HomeOp == homeOpUnmount && j.Phase != PhaseUnmounting, j.HomeOp == homeOpRemount && j.Phase != PhaseWaking:
		return fmt.Errorf("guestcheckout: a barrier journal naming a home operation while %s", j.Phase)
	case j.Phase == PhaseIdle && (len(j.Frozen) > 0 || j.HomeOp != "" || j.AgentEnded):
		return errors.New("guestcheckout: an idle barrier journal that still holds something")
	case (!j.HadHome || !j.HomeKnown) && j.HomeMount != 0, j.HadHome && (!j.HomeKnown || j.HomeMount == 0):
		return errors.New("guestcheckout: a barrier journal naming a home it never read")
	case j.Phase == PhaseUnmounting && !j.HadHome:
		return errors.New("guestcheckout: a barrier journal unmounting a home it never found")
	case j.AgentOwedKnown && !j.AgentEnded, j.AgentOwed && !j.AgentOwedKnown:
		return errors.New("guestcheckout: a barrier journal owing a start of an agent it never ended")
	}

	if err := j.checkOutcome(); err != nil {
		return err
	}

	for _, d := range j.Done {
		if !isAttempt(d.Attempt) || !endedHow(d.By) {
			return errors.New("guestcheckout: a barrier journal remembering an attempt it cannot name")
		}
	}

	for _, cg := range j.Frozen {
		if !cgroupPath(cg.Path) || cg.Inode == 0 {
			return errors.New("guestcheckout: a barrier journal naming a cgroup that is not one")
		}
	}

	for _, h := range j.Ended {
		if err := h.check(); err != nil {
			return err
		}
	}

	return nil
}

// checkOutcome refuses an outcome or a release that the journal's phase could not hold.
func (j Journal) checkOutcome() error {
	switch {
	case j.Release != "" && j.Release != EndedWoken && j.Release != EndedUnsuspended:
		return errors.New("guestcheckout: a barrier journal naming a release outside the set")
	case j.Phase == PhaseWaking && j.Release == "":
		return errors.New("guestcheckout: a barrier journal releasing the guest by no request")
	case j.Release != "" && j.Phase != PhaseWaking && (j.Phase != PhaseIdle || j.Outcome == nil ||
		j.Outcome.State != Woken):
		return errors.New("guestcheckout: a barrier journal naming a release it is not making or made")
	case j.Outcome == nil:
		return nil
	case j.Attempt == "":
		return errors.New("guestcheckout: a barrier journal answering no attempt")
	}

	if err := j.Outcome.Check(); err != nil {
		return err
	}

	switch j.Phase {
	case PhaseIdle:
		if j.Outcome.State != Unsettled && (j.Outcome.State != Woken || j.Release == "") {
			return errors.New("guestcheckout: an idle barrier journal answering what it never ended on")
		}
	case PhaseFreezing, PhaseFrozen:
		if j.Outcome.State != Unsettled {
			return errors.New("guestcheckout: a barrier journal undoing a refusal that is no refusal")
		}
	case PhaseSuspended:
		if j.Outcome.State != Suspended {
			return errors.New("guestcheckout: a suspended barrier journal answering other than Suspended")
		}
	default:
		return fmt.Errorf("guestcheckout: a barrier journal recording an outcome while %s", j.Phase)
	}

	return nil
}

// endedHow says by is one of the ways an attempt ends here.
func endedHow(by string) bool {
	return by == EndedRefused || by == EndedWoken || by == EndedUnsuspended || by == EndedUnbegun
}

// cgroupPath says p is a cgroup's path as the barrier names one: relative to the cgroup
// root, at most maxCgroupPath bytes of printable UTF-8 (so its JSON is the same bytes read
// back, and bounded), each element a plain name, never "." or "..", no empty element.
func cgroupPath(p string) bool {
	if p == "" || len(p) > maxCgroupPath || p[0] == '/' || p[len(p)-1] == '/' || !printable(p) ||
		!utf8.ValidString(p) {
		return false
	}

	start := 0

	for i := 0; i <= len(p); i++ {
		if i < len(p) && p[i] != '/' {
			continue
		}

		if elem := p[start:i]; elem == "" || elem == "." || elem == ".." {
			return false
		}

		start = i + 1
	}

	return true
}

// JournalStore keeps the barrier's journal: Load answers the journal, a never-written one
// as PhaseIdle with nothing in it, and an error for one that cannot be read whole, which the
// barrier answers as could-not-tell; Store replaces it whole, durably, before it answers. An
// error Store answers after the journal was replaced wraps ErrJournalPublished.
type JournalStore interface {
	Load() (Journal, error)
	Store(j Journal) error
}

// ErrJournalPublished is a store that replaced the journal and then failed to make it
// durable: what it wrote is the journal now.
var ErrJournalPublished = errors.New("guestcheckout: the barrier's journal was replaced and could not be made " +
	"durable")

// Freezer freezes and thaws a guest's applications for its barrier.
type Freezer interface {
	// Freeze freezes every cgroup the barrier does not keep running, calling own with each it
	// has not owned before it is frozen, writes the freeze again to each owned one that is
	// still the directory it owned, and lists again until a listing finds nothing more; then
	// it proves every populated cgroup outside what is kept reads frozen. An error leaves what
	// was owned frozen, which Thaw lets go of.
	Freeze(ctx context.Context, owned []Cgroup, own func(Cgroup) error) error
	// Thaw lets go of cg through a descriptor of its directory, only while that directory is
	// still its inode, and waits within ctx until it reads thawed. A cgroup gone, or replaced,
	// is nothing to let go of.
	Thaw(ctx context.Context, cg Cgroup) error
}

// Home is the owner's home as the barrier acts on it.
type Home interface {
	// Check reads what is mounted of the home before a suspend changes anything: a home
	// mounted is one the receiver's confirmed document names, its mount's id answered, and
	// none mounted is no home with no document waiting to be confirmed. Anything else is an
	// error: a home that could not be mounted back is never unmounted.
	Check(ctx context.Context) (HomeState, error)
	// Flushed is nil, within ctx, once billet's own flush of the home (#1158) is not in the
	// kernel. Asked once the journal says the barrier holds the guest, after which none begins.
	Flushed(ctx context.Context) error
	// Holders are the processes that hold the home whose mount is mount, every one of them;
	// a mount at the target that is not that one is an error. An error is could-not-tell.
	Holders(ctx context.Context, mount uint64) ([]Holder, error)
	// EndHolders ends each of holders that still holds the home whose mount is mount,
	// signalling only a process proved to be the one named and never one the barrier keeps
	// running, and waits within ctx until nothing holds it.
	// EndHolders answers the holders it signalled, beside its error (#1685).
	EndHolders(ctx context.Context, mount uint64, holders []Holder) ([]Holder, error)
	// Unmount unmounts the home whose mount is mount, within ctx: none at the target and none
	// left anywhere is done, and another mount at the target is refused, never unmounted. An
	// error is a home that may still be mounted, or may have been detached.
	Unmount(ctx context.Context, mount uint64) error
	// Unmounted is nil when no home of either kind is mounted anywhere the kernel lists, and
	// no document waits to be confirmed: what a suspend asked again proves before it answers
	// Suspended once more, and an unsuspend of a guest suspended with no home before it
	// releases it.
	Unmounted(ctx context.Context) error
	// Remount mounts the home again from the confirmed document, within ctx, and proves the
	// mount that home; one mounted already is prepared again, proved and left as it is.
	Remount(ctx context.Context) error
	// Mounted proves, within ctx and under the lock every mutation of the home takes, that
	// what is mounted is the home expected: with expected, the confirmed document's home
	// mounted; without, either it or none. And then runs then, still under that lock and only
	// for a proof whose caller has not given up on it, so the barrier records its release
	// with nothing mounted or unmounted between the proof and that record. An error then
	// answered wraps ErrThen.
	Mounted(ctx context.Context, expected bool, then func() error) error
}

// ErrThen marks an error Mounted answered from the then it ran.
var ErrThen = errors.New("guestcheckout: what followed the home's proof failed")

// Barrier is a suspension's barrier in one guest.
type Barrier struct {
	Journal JournalStore
	Apps    Freezer
	Home    Home
	// AgentCgroup is the path of the agent's unit's cgroup beneath the cgroup root, thawed
	// before the agent is started on the way back.
	AgentCgroup string
	// AgentHelpers are the cgroups of the other units that take the settle marker's lock (the
	// agent's supervisor), thawed with the agent's unit: a holder the freeze caught inside it
	// would hold the agent's start back.
	AgentHelpers []string
	// SetClock sets the guest's clock; Now reads it, nil being the system's.
	SetClock func(time.Time) error
	Now      func() time.Time
}

// The bounds of a suspend and a wake, from the request's reading to the answer.
const (
	// FreezeAppsBound is how long the applications are given to be proved frozen, or thawed:
	// one bound for each freeze and for each stage of a thaw, whatever it holds.
	FreezeAppsBound = 10 * time.Second
	// HoldersBound is how long the holders of the home are given to be listed, or ended.
	HoldersBound = 10 * time.Second
	// UnmountBound is how long the home's unmount, or its mount again, may take (measured
	// 373 to 390 ms for an EFS home, #1262).
	UnmountBound = 10 * time.Second
	// releaseBound is the most the way back takes once the home is mounted: the two thaws,
	// and the agent's start between them, with its marker read, marked owed, taken and marked
	// owed again under its lock.
	releaseBound = AgentStartBound + 4*markerLockBound + 2*FreezeAppsBound
	// SuspendBound is the most a suspend takes: its home's check, its agent's end and whether
	// its start is owed, the freeze, the holders listed, ended and listed again and a freeze
	// again, the sync, the unmount, and a refusal's way back.
	SuspendBound = UnmountBound + AgentEndBound + 2*markerLockBound + 2*FreezeAppsBound + 3*HoldersBound +
		SyncBound + UnmountBound + releaseBound
	// WakeBound is the most a wake or an unsuspend takes: the home's mount again, and the
	// way back.
	WakeBound = UnmountBound + releaseBound
	// WakeClockTolerance is how far the guest's clock may be from the node's time a wake
	// carries before it is set to it: the line's passage, microseconds over vsock.
	WakeClockTolerance = time.Second
)

// barrierAnswer answers one suspend, wake or unsuspend, under the barrier's lock, tried and
// never waited for.
func (s *Server) barrierAnswer(ctx context.Context, req barrierRequest) Report {
	if s.Agent == nil {
		return unsettled(WhyNoAgent)
	}

	if s.Barrier == nil {
		return unsettled(WhyBarrier)
	}

	if !s.barrier.TryLock() {
		return unsettled(WhyBusy)
	}
	defer s.barrier.Unlock()

	b := barrierRun{s: s, b: s.Barrier}

	j, err := b.b.Journal.Load()
	if err != nil {
		s.logf("the barrier's journal could not be read", err)

		return unsettled(WhyBarrier)
	}

	b.j = j

	if req.kind == RequestSuspend {
		return b.suspend(ctx, req)
	}

	return b.back(ctx, req)
}

// outsideBarrier answers fn only while the barrier holds nothing (#514): a settle, a sync or a
// resume-agent is refused while a suspension holds the guest, whose way back is the
// barrier's own, and busy while a barrier step runs.
func (s *Server) outsideBarrier(fn func() Report) Report {
	unlock, refusal, ok := s.outsideBarrierHeld(unsettled(WhyBusy), unsettled(WhyBarrier))
	if !ok {
		return refusal
	}
	defer unlock()

	return fn()
}

// outsideBarrierHeld takes the barrier's lock, tried, while its journal holds nothing, and
// answers what lets it go; busy where a step holds the lock, held where the journal holds the
// guest or cannot be read. With no barrier, nothing is taken.
func (s *Server) outsideBarrierHeld(busy, held Report) (func(), Report, bool) {
	if s.Barrier == nil {
		return func() {}, Report{}, true
	}

	if !s.barrier.TryLock() {
		return nil, busy, false
	}

	j, err := s.Barrier.Journal.Load()
	if err != nil {
		s.barrier.Unlock()
		s.logf("the barrier's journal could not be read", err)

		return nil, held, false
	}

	if j.Phase != PhaseIdle {
		s.barrier.Unlock()

		return nil, held, false
	}

	return s.barrier.Unlock, Report{}, true
}

// barrierRun is one request's run of the barrier, with the journal as it stands.
type barrierRun struct {
	s *Server
	b *Barrier
	j Journal
	// saysEnded is whether the request this run answers asked a refusal to say what it ended (#1685).
	saysEnded bool
}

// store writes the journal, as it is to stand before the change it permits.
func (r *barrierRun) store() error {
	if err := r.j.check(); err != nil {
		return err
	}

	if err := r.b.Journal.Store(r.j); err != nil {
		return fmt.Errorf("guestcheckout: write the barrier's journal: %w", err)
	}

	return nil
}

// set applies change to the journal and stores it. A store that fails before the journal is
// replaced leaves the journal as it was, so what it did not record is never acted on; one
// that replaced it and failed after keeps the change, which is the journal now, and the
// request stops either way.
func (r *barrierRun) set(change func(*Journal)) error {
	was := r.j
	was.Frozen, was.Ended, was.Done = slices.Clone(r.j.Frozen), slices.Clone(r.j.Ended), slices.Clone(r.j.Done)

	change(&r.j)

	if err := r.store(); err != nil {
		if !errors.Is(err, ErrJournalPublished) {
			r.j = was
		}

		return err
	}

	return nil
}

// endedHere is the attempts that ended here with attempt added as by, the oldest dropped
// past maxDone.
func endedHere(list []Ended, attempt, by string) []Ended {
	if slices.ContainsFunc(list, func(d Ended) bool { return d.Attempt == attempt }) {
		return list
	}

	list = append(slices.Clone(list), Ended{Attempt: attempt, By: by})
	if len(list) > maxDone {
		list = list[len(list)-maxDone:]
	}

	return list
}

// endedBy is how attempt ended here, "" for one the journal does not remember.
func (j Journal) endedBy(attempt string) string {
	for _, d := range j.Done {
		if d.Attempt == attempt {
			return d.By
		}
	}

	return ""
}

// suspend answers a suspend of req.attempt.
func (r *barrierRun) suspend(ctx context.Context, req barrierRequest) Report {
	r.saysEnded = req.saysEnded

	switch {
	case r.j.Phase == PhaseIdle && r.j.Attempt == req.attempt && r.j.Outcome != nil &&
		r.j.Outcome.State == Unsettled:
		// ANSWERED BEFORE AND REFUSED: the same refusal, never a second run of an attempt, and what it
		// ended only to a request that asks it (#1685).
		return r.asked(*r.j.Outcome)
	case r.j.Phase == PhaseIdle && (r.j.Attempt == req.attempt || r.j.endedBy(req.attempt) != ""):
		// AN ATTEMPT THAT ENDED HERE never runs again.
		return unsettled(WhyBarrier)
	case r.j.Phase == PhaseIdle:
		if err := r.set(func(j *Journal) {
			*j = Journal{Phase: PhaseFreezing, Attempt: req.attempt, Done: j.Done}
		}); err != nil {
			r.s.logf("a suspend could not begin", err)

			return unsettled(WhyBarrier)
		}
	case r.j.Attempt != req.attempt, r.j.Phase == PhaseWaking:
		return unsettled(WhyBarrier)
	case r.j.Phase == PhaseSuspended:
		return r.suspendedAgain(ctx)
	case r.j.Phase == PhaseUnmounting:
		// WHAT STARTED SINCE IS FROZEN AND PROVED BEFORE THE UNMOUNT IS ASKED AGAIN, never
		// undone: the home may be detached already.
		if why := r.freeze(ctx); why != "" {
			return unsettled(why)
		}

		return r.unmount(ctx)
	case r.j.Outcome != nil:
		// A REFUSAL BEING UNDONE BY A SERVICE THAT RESTARTED: finished, and answered.
		answer, _ := r.undo(ctx)

		return r.asked(answer)
	}

	// FREEZING OR FROZEN, BEGUN NOW OR BY A SERVICE THAT RESTARTED: every step from here is
	// one asked again whole.
	if why := r.readHome(ctx); why != "" {
		return r.refuse(ctx, unsettled(why))
	}

	// AN AGENT WHOSE START IS KNOWN OWED OR NOT WAS ENDED BY AN EARLIER RUN OF THIS ATTEMPT:
	// never asked again of a guest the freeze may hold, whose frozen processes could hold the
	// marker's lock or ignore the end; but asked again while nothing is frozen, since its
	// supervisor may have started it again once its settle lapsed.
	//
	// ITS START IS THEN READ AGAIN, NEVER KEPT FROM THE FIRST: forgotten before the second end
	// is asked, so every path after it, its refusal's undo included, reads the marker that end
	// leaves (owed whenever the first end left it owed).
	if r.j.AgentOwedKnown && r.j.Phase == PhaseFreezing && len(r.j.Frozen) == 0 {
		if err := r.set(func(j *Journal) { j.AgentOwedKnown, j.AgentOwed = false, false }); err != nil {
			r.s.logf("a suspend could not record that its agent is ended again", err)

			return r.refuse(ctx, unsettled(WhyBarrier))
		}
	}

	if !r.j.AgentOwedKnown {
		endCtx, cancel := context.WithTimeout(ctx, AgentEndBound)
		ended := r.s.Agent.End(endCtx)

		cancel()

		if ended != nil {
			r.s.logf("the coding agent did not end within its bound before a suspend", ended)

			return r.refuse(ctx, unsettled(WhyAgent))
		}
	}

	// WHETHER ITS START IS OWED, READ BEFORE ANYTHING IS FROZEN: a process the freeze holds
	// may hold the settle marker's lock, and the way back reads nothing behind it. One that
	// cannot be read is owed, never not.
	if !r.j.AgentOwedKnown {
		owed, err := r.s.Agent.StartOwed()
		if err != nil {
			r.s.logf("whether the suspend ended a running agent could not be read; its start is taken as owed", err)

			owed = true
		}

		if err := r.set(func(j *Journal) { j.AgentOwedKnown, j.AgentOwed = true, owed }); err != nil {
			r.s.logf("a suspend could not record its agent's start", err)

			return r.refuse(ctx, unsettled(WhyBarrier))
		}
	}

	if why := r.freeze(ctx); why != "" {
		return r.refuse(ctx, unsettled(why))
	}

	if err := r.set(func(j *Journal) { j.Phase = PhaseFrozen }); err != nil {
		r.s.logf("a suspend could not record its freeze", err)

		return r.refuse(ctx, unsettled(WhyBarrier))
	}

	// BILLET'S OWN FLUSH OF THE HOME IS WAITED FOR FIRST, or it would be named a holder: out of
	// the sync's bound, since it writes back what the sync would have to, so SuspendBound
	// holds.
	flushed, err := r.flushed(ctx)
	if err != nil {
		r.s.logf("a flush of the home under way did not return before a suspend", err)

		return r.refuse(ctx, unsettled(WhySync))
	}

	if refusal, ok := r.holders(ctx, req.endHolders); !ok {
		return r.refuse(ctx, refusal)
	}

	syncCtx, cancel := context.WithTimeout(ctx, SyncBound-flushed)
	synced := r.s.Agent.Sync(syncCtx)

	cancel()

	if synced != nil {
		r.s.logf("the home and the checkout could not be synced before a suspend", synced)

		return r.refuse(ctx, unsettled(WhySync))
	}

	// A SUSPEND THAT FOUND NO HOME DETACHES NOTHING: it proves, while it can still undo, that
	// none is mounted anywhere nor waits to be confirmed, and is suspended with no unmount, so
	// its way back never has to prove what no unmount could have changed.
	if !r.j.HadHome {
		return r.suspendedWithNoHome(ctx)
	}

	// FROM HERE THE HOME MAY BE DETACHED, and nothing is thawed before it is proved mounted
	// again: written before the unmount is asked. A store that fails before the journal is
	// replaced leaves it as it was, so the unmount was never asked and the refusal is undone
	// as any before it; one that replaced it is a phase refuse will not undo.
	if err := r.set(func(j *Journal) { j.Phase = PhaseUnmounting }); err != nil {
		r.s.logf("a suspend could not record its unmount", err)

		return r.refuse(ctx, unsettled(WhyBarrier))
	}

	return r.unmount(ctx)
}

// flushed waits within SyncBound for billet's own flush of the home to be out of the kernel,
// and answers how long that took. A suspend that found no home has none to wait for.
func (r *barrierRun) flushed(ctx context.Context) (time.Duration, error) {
	if !r.j.HadHome {
		return 0, nil
	}

	flushCtx, cancel := context.WithTimeout(ctx, SyncBound)
	defer cancel()

	began := time.Now()

	if err := r.b.Home.Flushed(flushCtx); err != nil {
		return 0, err
	}

	// A WAIT THAT TOOK THE WHOLE BOUND LEAVES THE SYNC NONE, and is refused before any holder
	// is ended.
	took := time.Since(began)
	if took >= SyncBound {
		return 0, fmt.Errorf("guestcheckout: it returned only after %s", took)
	}

	return took, nil
}

// suspendedWithNoHome ends a suspend that found no home, frozen and synced: suspended once no
// home is proved anywhere, and refused for its home, undone, otherwise.
func (r *barrierRun) suspendedWithNoHome(ctx context.Context) Report {
	provedCtx, cancel := context.WithTimeout(ctx, UnmountBound)
	proved := r.b.Home.Unmounted(provedCtx)

	cancel()

	if proved != nil {
		r.s.logf("a suspend that found no home could not prove none is mounted anywhere", proved)

		return r.refuse(ctx, unsettled(WhyHome))
	}

	answer := Report{State: Suspended, Holders: r.j.Ended, HoldersMore: r.j.EndedMore}

	if err := r.set(func(j *Journal) { j.Phase, j.Outcome = PhaseSuspended, &answer }); err != nil {
		r.s.logf("a suspend could not record its end", err)

		return r.refuse(ctx, unsettled(WhyBarrier))
	}

	return answer
}

// readHome reads the home under its lock and records the first reading of it, with the
// agent's end it permits; a later reading must be that one, or the suspend is refused for
// its home, the first reading kept. Answers why it refuses, or "".
func (r *barrierRun) readHome(ctx context.Context) string {
	checkCtx, cancel := context.WithTimeout(ctx, UnmountBound)
	home, err := r.b.Home.Check(checkCtx)

	cancel()

	if err != nil {
		r.s.logf("the owner's home is not the one its confirmed document names, so it is not unmounted", err)

		return WhyHome
	}

	if r.j.HomeKnown {
		if home.Mounted != r.j.HadHome || home.Mount != r.j.HomeMount {
			r.s.logf("the owner's home is not the one this suspend found", errors.New("its mount changed"))

			return WhyHome
		}

		return ""
	}

	if err := r.set(func(j *Journal) {
		j.HomeKnown, j.HadHome, j.HomeMount = true, home.Mounted, home.Mount
		j.AgentEnded = true
	}); err != nil {
		r.s.logf("a suspend could not record its home and its agent's end", err)

		return WhyBarrier
	}

	return ""
}

// freeze freezes the applications, each cgroup owned in the journal before it is frozen, and
// answers why it could not, or "".
func (r *barrierRun) freeze(ctx context.Context) string {
	freezeCtx, cancel := context.WithTimeout(ctx, FreezeAppsBound)
	defer cancel()

	if err := r.b.Apps.Freeze(freezeCtx, slices.Clone(r.j.Frozen), func(cg Cgroup) error {
		if len(r.j.Frozen) >= maxFrozen {
			return fmt.Errorf("guestcheckout: more than %d cgroups to freeze", maxFrozen)
		}

		return r.set(func(j *Journal) { j.Frozen = append(j.Frozen, cg) })
	}); err != nil {
		r.s.logf("the applications could not all be proved frozen before a suspend", err)

		return WhyApps
	}

	return ""
}

// suspendedAgain answers a suspend asked again of a guest suspended, once it proves no home
// is mounted anywhere and none waits to be confirmed, and everything it froze still frozen:
// a push of a home since (the one before a wake) means the guest is no longer what was
// answered, and is answered so, never Suspended.
func (r *barrierRun) suspendedAgain(ctx context.Context) Report {
	unmountedCtx, cancel := context.WithTimeout(ctx, UnmountBound)
	defer cancel()

	if err := r.b.Home.Unmounted(unmountedCtx); err != nil {
		r.s.logf("a suspend asked again found a home mounted since it was answered", err)

		return unsettled(WhyBarrier)
	}

	if why := r.freeze(ctx); why != "" {
		return unsettled(why)
	}

	return Report{State: Suspended, Holders: r.j.Ended, HoldersMore: r.j.EndedMore}
}

// holders names the processes that hold the home and answers a refusal for them, or, when
// end, ends them, records them, freezes again what their end may have let systemd start, and
// answers ok. A suspend that found no home has none to hold. Their names are the guest's
// word and reach only the answer.
func (r *barrierRun) holders(ctx context.Context, end bool) (Report, bool) {
	if !r.j.HadHome {
		return Report{}, true
	}

	listCtx, cancel := context.WithTimeout(ctx, HoldersBound)
	holders, err := r.b.Home.Holders(listCtx, r.j.HomeMount)

	cancel()

	if err != nil {
		r.s.logf("whether anything holds the owner's home could not be told", err)

		return unsettled(WhyHolders), false
	}

	if len(holders) == 0 {
		return Report{}, true
	}

	named, more := boundHolders(holders)

	if !end {
		return Report{State: Unsettled, Why: WhyHolders, Holders: named, HoldersMore: more}, false
	}

	// RECORDED BEFORE ANY IS SIGNALLED, beside any an earlier run of this attempt ended, so
	// what a suspend ended is said whatever ends it.
	if err := r.set(func(j *Journal) {
		j.Ended, j.EndedMore = mergeHolders(j.Ended, j.EndedMore, holders)
		j.EndedProved = false
	}); err != nil {
		r.s.logf("a suspend could not record the holders it ends", err)

		return unsettled(WhyBarrier), false
	}

	endCtx, cancel := context.WithTimeout(ctx, HoldersBound)
	signalled, ended := r.b.Home.EndHolders(endCtx, r.j.HomeMount, holders)

	cancel()

	if ended != nil {
		r.s.logf("the processes holding the owner's home could not all be ended", ended)

		return r.endedPartly(ctx, named, more, signalled), false
	}

	// PROVED ENDED: their end returned once none held the home.
	if err := r.set(func(j *Journal) { j.EndedProved = true }); err != nil {
		r.s.logf("a suspend could not record its holders ended", err)

		return unsettled(WhyBarrier), false
	}

	// A UNIT WHOSE PROCESS WAS ENDED MAY BE STARTED AGAIN BY SYSTEMD, which runs, in a cgroup
	// of its own: frozen too, and proved, before the sync.
	if why := r.freeze(ctx); why != "" {
		return unsettled(why), false
	}

	// WHAT HOLDS THE HOME ONCE EVERYTHING IS FROZEN AGAIN refuses the suspend while it can
	// still be undone, never only as the unmount's EBUSY.
	listCtx, cancel = context.WithTimeout(ctx, HoldersBound)
	left, err := r.b.Home.Holders(listCtx, r.j.HomeMount)

	cancel()

	if err != nil {
		r.s.logf("whether anything holds the owner's home once its holders were ended could not be told", err)

		return unsettled(WhyHolders), false
	}

	if len(left) > 0 {
		named, more := boundHolders(left)

		return Report{State: Unsettled, Why: WhyHolders, Holders: named, HoldersMore: more}, false
	}

	return Report{}, true
}

// endedPartly is a holders refusal whose end of them failed partway (#1685): the holders listed again
// are those it is refused for, and those it signalled that hold the home no more are what it ended, the
// journal then naming them alone, proved; never one it did not signal, nor one still holding it. A list
// that cannot be read again says the holders as they were, and the journal none proved, could-not-tell;
// a journal that cannot be written says none either, and the refusal for its holders stands.
func (r *barrierRun) endedPartly(ctx context.Context, named []Holder, more int, signalled []Holder) Report {
	listCtx, cancel := context.WithTimeout(ctx, HoldersBound)
	left, err := r.b.Home.Holders(listCtx, r.j.HomeMount)

	cancel()

	if err != nil {
		r.s.logf("whether anything holds the owner's home once its end failed could not be told", err)

		return Report{State: Unsettled, Why: WhyHolders, Holders: named, HoldersMore: more}
	}

	ended := slices.DeleteFunc(slices.Clone(signalled), func(h Holder) bool {
		return slices.ContainsFunc(left, func(l Holder) bool { return l.PID == h.PID })
	})

	if serr := r.set(func(j *Journal) { j.Ended, j.EndedMore, j.EndedProved = ended, 0, true }); serr != nil {
		r.s.logf("a suspend could not record which holders it ended", serr)
	}

	named, more = boundHolders(left)

	return Report{State: Unsettled, Why: WhyHolders, Holders: named, HoldersMore: more}
}

// withEnded is why with what this attempt proved ended beside it, to a request that asked (#1685).
func (r *barrierRun) withEnded(why Report) Report {
	if r.saysEnded && r.j.EndedProved && why.State == Unsettled && (len(r.j.Ended) > 0 || r.j.EndedMore > 0) {
		why.Ended, why.EndedMore = slices.Clone(r.j.Ended), r.j.EndedMore
	}

	return why
}

// asked is an answer given again, what it ended left out for a request that did not ask it (#1685).
func (r *barrierRun) asked(answer Report) Report {
	if !r.saysEnded {
		answer.Ended, answer.EndedMore = nil, 0
	}

	return answer
}

// boundHolders is holders as an answer names them: at most MaxHolders, the rest counted.
func boundHolders(holders []Holder) ([]Holder, int) {
	if len(holders) <= MaxHolders {
		return holders, 0
	}

	return holders[:MaxHolders], len(holders) - MaxHolders
}

// mergeHolders is the holders a journal names with add beside them, each pid once and bounded
// as an answer names them: the count beyond those named is the larger of what was counted
// and what add counts, so a batch scanned again is never counted twice. AT LEAST THAT MANY:
// the pids beyond the bound are not kept, so two batches of different holders past it are
// counted as the larger, never as their sum.
func mergeHolders(named []Holder, more int, add []Holder) ([]Holder, int) {
	all := slices.Clone(named)

	for _, h := range add {
		if !slices.ContainsFunc(all, func(o Holder) bool { return o.PID == h.PID }) {
			all = append(all, h)
		}
	}

	bounded, extra := boundHolders(all)

	return bounded, max(more, extra)
}

// unmount unmounts the home of a suspend in PhaseUnmounting, held to the mount it found, and
// answers Suspended once no home is left. A failure leaves everything held: the home may
// have been detached, and only an unsuspend, which mounts it again first, releases it.
func (r *barrierRun) unmount(ctx context.Context) Report {
	if err := r.set(func(j *Journal) { j.HomeOp = homeOpUnmount }); err != nil {
		r.s.logf("a suspend could not record its home's unmount", err)

		return unsettled(WhyBarrier)
	}

	unmountCtx, cancel := context.WithTimeout(ctx, UnmountBound)
	unmounted := r.b.Home.Unmount(unmountCtx, r.j.HomeMount)

	cancel()

	if unmounted != nil {
		r.s.logf("the owner's home could not be unmounted before a suspend; the applications are held until an "+
			"unsuspend mounts it again", unmounted)

		return r.withEnded(unsettled(WhyHome))
	}

	answer := Report{State: Suspended, Holders: r.j.Ended, HoldersMore: r.j.EndedMore}

	if err := r.set(func(j *Journal) { j.HomeOp, j.Phase, j.Outcome = "", PhaseSuspended, &answer }); err != nil {
		r.s.logf("a suspend could not record its end", err)

		return unsettled(WhyBarrier)
	}

	return answer
}

// refuse answers a suspend refused before its home could be detached, as why, once everything
// it did is undone. THE REFUSAL IS RECORDED BEFORE ANYTHING IS RELEASED, in a phase that is
// not detachable, so a service that restarts mid-undo finishes the undo and answers the same
// refusal; one that cannot be recorded releases nothing, and the guest stays held for its
// node's unsuspend.
func (r *barrierRun) refuse(ctx context.Context, why Report) Report {
	if !r.j.Phase.undoing() {
		return unsettled(WhyBarrier)
	}

	why = r.withEnded(why)

	if err := r.set(func(j *Journal) { j.Outcome = &why }); err != nil {
		r.s.logf("a refused suspend could not record its refusal, so it releases nothing", err)

		return unsettled(WhyBarrier)
	}

	answer, _ := r.undo(ctx)

	return answer
}

// undo releases a refused suspend whose refusal the journal records, and answers that
// refusal, and true, once everything is released and the attempt is recorded ended; what is
// still held otherwise, and false.
func (r *barrierRun) undo(ctx context.Context) (Report, bool) {
	why := *r.j.Outcome

	if back := r.release(ctx); back.State != Woken {
		return back, false
	}

	if err := r.set(func(j *Journal) {
		*j = Journal{Phase: PhaseIdle, Attempt: j.Attempt, Outcome: &why,
			Done: endedHere(j.Done, j.Attempt, EndedRefused)}
	}); err != nil {
		r.s.logf("a refused suspend could not record its end", err)

		return unsettled(WhyBarrier), false
	}

	return why, true
}

// back answers a wake or an unsuspend of req.attempt.
func (r *barrierRun) back(ctx context.Context, req barrierRequest) Report {
	wake := req.kind == RequestWake

	by := EndedUnsuspended
	if wake {
		by = EndedWoken
	}

	switch {
	case r.j.Phase == PhaseIdle:
		return r.backIdle(req, wake)
	case r.j.Attempt != req.attempt:
		return unsettled(WhyBarrier)
	case r.j.Phase == PhaseWaking && r.j.Release != by:
		// A RELEASE UNDER WAY IS ITS OWN REQUEST'S: a wake never finishes an unsuspend, and an
		// unsuspend never a wake.
		return unsettled(WhyBarrier)
	case wake && r.j.Phase != PhaseSuspended && r.j.Phase != PhaseWaking:
		// A WAKE IS A RESTORE'S, OF A GUEST CAPTURED SUSPENDED: one that is not was never
		// captured, and only its unsuspend releases it.
		return unsettled(WhyBarrier)
	case !wake && r.j.Outcome != nil && r.j.Phase.undoing():
		// A REFUSAL BEING UNDONE: its unsuspend finishes the undo.
		if back, released := r.undo(ctx); !released {
			return back
		}

		return Report{State: Woken}
	}

	// THE HOME FIRST, AND NOTHING THAWED BEFORE IT IS PROVED. A wake's was pushed by its node:
	// proved, and the journal moved to its release, under the one lock every mutation of the
	// home takes; a push during that release (one that found the home gone) is proved again by
	// the wake asked again. An unsuspend's is mounted again from the confirmed document, where
	// its suspend may have detached it.
	if why := r.home(ctx, wake); why != "" {
		return unsettled(why)
	}

	// THE NODE'S TIME AS IT IS NOW: what it sent, plus what passed here since the request was
	// read, so a wait for the home never sets a correct clock back.
	target := req.at
	if !req.received.IsZero() {
		target = target.Add(time.Since(req.received))
	}

	if off := r.now().Sub(target); off > WakeClockTolerance || off < -WakeClockTolerance {
		if err := r.b.SetClock(target); err != nil {
			r.s.logf("the clock could not be set to the node's before a release", err)

			return unsettled(WhyClock)
		}
	}

	if back := r.release(ctx); back.State != Woken {
		return back
	}

	woken := Report{State: Woken}

	if err := r.set(func(j *Journal) {
		*j = Journal{Phase: PhaseIdle, Attempt: j.Attempt, Outcome: &woken, Release: by,
			Done: endedHere(j.Done, j.Attempt, by)}
	}); err != nil {
		r.s.logf("a release could not record its end", err)

		return unsettled(WhyBarrier)
	}

	return woken
}

// backIdle answers a wake or an unsuspend of a guest the barrier holds nothing of: Woken
// again for the request that released its attempt (and an unsuspend for an attempt refused,
// whose undo released it), refused for any other; and an unsuspend of an attempt that never
// began here is recorded ended, so its suspend delivered late is never run.
func (r *barrierRun) backIdle(req barrierRequest, wake bool) Report {
	by := r.j.endedBy(req.attempt)

	switch {
	case wake && by == EndedWoken:
		return Report{State: Woken}
	case wake:
		return unsettled(WhyBarrier)
	case by == EndedUnsuspended || by == EndedRefused || by == EndedUnbegun:
		return Report{State: Woken}
	case by != "" || r.j.Attempt == req.attempt:
		return unsettled(WhyBarrier)
	}

	if err := r.set(func(j *Journal) { j.Done = endedHere(j.Done, req.attempt, EndedUnbegun) }); err != nil {
		r.s.logf("an unsuspend could not record its attempt", err)

		return unsettled(WhyBarrier)
	}

	return Report{State: Woken}
}

// home proves a wake's home mounted and moves its journal to PhaseWaking under the home's
// lock, or mounts an unsuspend's again where its suspend may have detached one, answering
// why not.
func (r *barrierRun) home(ctx context.Context, wake bool) string {
	homeCtx, cancel := context.WithTimeout(ctx, UnmountBound)
	defer cancel()

	if wake {
		move := func() error {
			if r.j.Phase == PhaseWaking {
				return nil
			}

			return r.set(func(j *Journal) { j.Phase, j.Release, j.Outcome = PhaseWaking, EndedWoken, nil })
		}

		if err := r.b.Home.Mounted(homeCtx, r.j.HadHome, move); errors.Is(err, ErrThen) {
			r.s.logf("a wake could not record its release", err)

			return WhyBarrier
		} else if err != nil {
			r.s.logf("a wake found the owner's home not the one expected, so nothing is released", err)

			return WhyHome
		}

		return ""
	}

	// WHERE ITS SUSPEND MAY HAVE DETACHED THE HOME, THE MOUNT AGAIN IS RECORDED IN THE SAME
	// WRITE THAT LEAVES THE PHASE: an unsuspend that restarts in PhaseWaking always knows it
	// owes one.
	if r.j.Phase != PhaseWaking {
		if err := r.set(func(j *Journal) {
			if j.Phase.detachable() || j.HomeOp != "" {
				j.HomeOp = homeOpRemount
			}

			j.Phase, j.Release, j.Outcome = PhaseWaking, EndedUnsuspended, nil
		}); err != nil {
			r.s.logf("an unsuspend could not begin", err)

			return WhyBarrier
		}
	}

	if r.j.HomeOp == "" {
		return ""
	}

	if !r.j.HadHome {
		// NO HOME WAS MOUNTED WHEN IT BEGAN, AND NONE WAS DETACHED: what a wake proves is
		// proved, a document left pending settled and any home mounted the confirmed one's.
		err := r.b.Home.Mounted(homeCtx, false, func() error {
			if why := r.clearHomeOp(); why != "" {
				return errors.New("its mount could not be recorded")
			}

			return nil
		})
		if errors.Is(err, ErrThen) {
			return WhyBarrier
		} else if err != nil {
			r.s.logf("an unsuspend of a guest suspended with no home found a home not the one confirmed", err)

			return WhyHome
		}

		return ""
	}

	if err := r.b.Home.Remount(homeCtx); err != nil {
		r.s.logf("the owner's home could not be mounted again after an aborted suspend", err)

		return WhyHome
	}

	return r.clearHomeOp()
}

// clearHomeOp records a home operation finished.
func (r *barrierRun) clearHomeOp() string {
	if err := r.set(func(j *Journal) { j.HomeOp = "" }); err != nil {
		r.s.logf("an unsuspend could not record its home's mount", err)

		return WhyBarrier
	}

	return ""
}

// release lets the guest go: the agent's cgroup thawed and the agent started where its
// suspend ended one, then every other cgroup the journal owns thawed, each forgotten once it
// is. NOTHING OF THE AGENT HOLDS THE GUEST: a start that cannot be marked or made is logged
// and left owed, and the applications are thawed all the same. Answered Woken once everything
// is thawed, Unsettled with what is still held otherwise.
func (r *barrierRun) release(ctx context.Context) Report {
	// THE AGENT'S UNIT AND WHAT SHARES ITS MARKER FIRST, so its start does not wait on a
	// frozen cgroup.
	agents := func(cg Cgroup) bool { return cg.Path == r.b.AgentCgroup || slices.Contains(r.b.AgentHelpers, cg.Path) }
	if err := r.thaw(ctx, agents); err != nil {
		r.s.logf("the coding agent's unit could not be thawed", err)

		return unsettled(WhyApps)
	}

	if r.j.AgentEnded {
		settled := r.startAgent(ctx)

		// A START ITS ASKER GAVE UP ON, NOT KNOWN MADE, MAY NEVER HAVE BEEN: the agent stays
		// owed, for the way back asked again. One made, or owed nothing, is done whatever
		// became of its asker.
		if err := ctx.Err(); err != nil && !settled {
			r.s.logf("the way back was given up before its agent's start was known made", err)

			return unsettled(WhyBarrier)
		}

		if err := r.set(func(j *Journal) { j.AgentEnded, j.AgentOwedKnown, j.AgentOwed = false, false, false }); err != nil {
			r.s.logf("a release could not record its agent's start", err)

			return unsettled(WhyBarrier)
		}
	}

	if err := r.thaw(ctx, func(Cgroup) bool { return true }); err != nil {
		r.s.logf("the applications could not all be thawed", err)

		return unsettled(WhyApps)
	}

	return Report{State: Woken}
}

// startAgent starts the agent a suspend ended where its end found one (read before the freeze,
// and taken as owed where it was not), its start marked owed again first, so a start whose
// service restarted after it took the settle's marker is still made. Whatever fails is logged
// and left owed in the marker.
func (r *barrierRun) startAgent(ctx context.Context) bool {
	if r.j.AgentOwedKnown && !r.j.AgentOwed {
		return true
	}

	// NEVER READ BEFORE ANYTHING WAS FROZEN (its end failed, or was never asked): the marker
	// says whether the end stopped the agent, and nothing frozen holds its lock. One that
	// cannot be read is owed; one that says not owed is an agent left running.
	if !r.j.AgentOwedKnown {
		owed, err := r.s.Agent.StartOwed()
		if err != nil {
			r.s.logf("whether a refused suspend ended the agent could not be read; its start is taken as owed", err)

			owed = true
		}

		if !owed {
			return true
		}
	}

	if err := r.s.Agent.OweStart(); err != nil {
		r.s.logf("the coding agent's start could not be marked owed", err)
	}

	startCtx, cancel := context.WithTimeout(ctx, AgentStartBound)
	started := r.s.Agent.Start(startCtx)

	cancel()

	if started != nil && !errors.Is(started, ErrNotEnded) && !errors.Is(started, ErrHandedOver) {
		r.s.logf("the coding agent could not be started on its way back; its start is owed", started)

		return false
	}

	return true
}

// thaw lets go of every owned cgroup which, newest frozen first, all within one stage's bound,
// each forgotten once it is let go of.
func (r *barrierRun) thaw(ctx context.Context, which func(Cgroup) bool) error {
	thawCtx, cancel := context.WithTimeout(ctx, FreezeAppsBound)
	defer cancel()

	for i := len(r.j.Frozen) - 1; i >= 0; i-- {
		cg := r.j.Frozen[i]
		if !which(cg) {
			continue
		}

		if err := r.b.Apps.Thaw(thawCtx, cg); err != nil {
			return err
		}

		if err := r.set(func(j *Journal) { j.Frozen = slices.Delete(slices.Clone(j.Frozen), i, i+1) }); err != nil {
			return err
		}
	}

	return nil
}

// now is the guest's clock.
func (r *barrierRun) now() time.Time {
	if r.b.Now != nil {
		return r.b.Now()
	}

	return time.Now()
}
