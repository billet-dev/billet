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
// (a refusal it is undoing, a release it is making), is written to its journal before it is
// made, so a checkout service that restarts mid-barrier (it is Restart=always) reads where
// it was and continues, and a thaw releases only what the journal owns. What the guest says
// decides nothing for the node but whether it pauses and whether it releases.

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
	// PhaseWaking is a wake or an unsuspend under way, its home proved mounted.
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

// Cgroup is one cgroup the barrier froze, by its path beneath the cgroup root and the inode
// of its directory: a thaw releases it only while the path is still that directory, never a
// unit that replaced it under the same name.
type Cgroup struct {
	Path  string `json:"path"`
	Inode uint64 `json:"inode"`
}

// HomeState is what a suspend found of the owner's home before it changed anything: whether
// one was mounted, and the kernel's id of that mount, which its unmount is held to.
type HomeState struct {
	Mounted bool
	Mount   uint64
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
	// HadHome says a home was mounted when this suspend began, and HomeMount which mount: an
	// unmount is held to it, an unsuspend mounts the home again only where there was one, and
	// a wake requires the home its node pushed.
	HadHome   bool   `json:"had_home,omitempty"`
	HomeMount uint64 `json:"home_mount,omitempty"`
	// AgentEnded says this attempt's suspend asked the agent to end, so the way back starts
	// it; AgentOwed, once known, says the end found an agent, whose start is owed whatever
	// consumed the settle's marker meanwhile.
	AgentEnded     bool `json:"agent_ended,omitempty"`
	AgentOwedKnown bool `json:"agent_owed_known,omitempty"`
	AgentOwed      bool `json:"agent_owed,omitempty"`
	// Ended are the holders of the home this suspend ended at its owner's asking, recorded
	// before any was signalled, and EndedMore how many more there were.
	Ended     []Holder `json:"ended,omitempty"`
	EndedMore int      `json:"ended_more,omitempty"`
	// HomeOp is a home operation ("unmount" or "remount") begun and not seen to return: a
	// kernel operation that outlived its bound is left visible as needing recovery.
	HomeOp string `json:"home_op,omitempty"`
	// Outcome is what this attempt was answered: in PhaseFreezing or PhaseFrozen, a refusal
	// decided and being undone; in PhaseIdle, the refusal or the release it ended on, which a
	// duplicate of it is answered again.
	Outcome *Report `json:"outcome,omitempty"`
	// Done are the attempts that ended here, released or refused, the newest last, so a
	// request of one delivered late is never run again.
	Done []string `json:"done,omitempty"`
}

// The home operations a journal names.
const (
	homeOpUnmount = "unmount"
	homeOpRemount = "remount"
)

// maxFrozen bounds the cgroups one journal names, and maxDone the attempts it remembers:
// far past what a workspace's guest runs, and what its node could still deliver late.
const (
	maxFrozen = 4096
	maxDone   = 16
)

// check refuses a journal the barrier would not write, and one whose phase contradicts what
// it holds: an idle journal owns nothing, and nothing but an idle one remembers a release.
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
	case len(j.Ended) > MaxHolders || j.EndedMore < 0 || j.EndedMore > MaxCount:
		return errors.New("guestcheckout: a barrier journal naming more holders than an answer may")
	case j.HomeOp != "" && j.HomeOp != homeOpUnmount && j.HomeOp != homeOpRemount:
		return errors.New("guestcheckout: a barrier journal naming a home operation outside the set")
	case j.Phase == PhaseIdle && (len(j.Frozen) > 0 || j.HomeOp != "" || j.AgentEnded):
		return errors.New("guestcheckout: an idle barrier journal that still holds something")
	case j.Outcome != nil && j.Attempt == "":
		return errors.New("guestcheckout: a barrier journal answering no attempt")
	case j.Outcome != nil && j.Phase != PhaseIdle && j.Phase != PhaseFreezing && j.Phase != PhaseFrozen &&
		j.Phase != PhaseSuspended:
		return fmt.Errorf("guestcheckout: a barrier journal recording an outcome while %s", j.Phase)
	case j.Outcome != nil && j.Phase != PhaseIdle && j.Phase != PhaseSuspended && j.Outcome.State != Unsettled:
		return errors.New("guestcheckout: a barrier journal undoing a refusal that is no refusal")
	case !j.HadHome && j.HomeMount != 0:
		return errors.New("guestcheckout: a barrier journal naming a mount of a home it never had")
	}

	for _, a := range j.Done {
		if !isAttempt(a) {
			return errors.New("guestcheckout: a barrier journal remembering an attempt that is no attempt's id")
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

	if j.Outcome != nil {
		if err := j.Outcome.Check(); err != nil {
			return err
		}
	}

	return nil
}

// cgroupPath says p is a cgroup's path as the barrier names one: relative to the cgroup
// root, valid UTF-8 (so its JSON is the same bytes read back), each element a plain name,
// never "." or "..", no empty element.
func cgroupPath(p string) bool {
	if p == "" || len(p) > 4096 || p[0] == '/' || p[len(p)-1] == '/' || !utf8.ValidString(p) {
		return false
	}

	start := 0

	for i := 0; i <= len(p); i++ {
		if i < len(p) && p[i] != '/' {
			if p[i] == 0 {
				return false
			}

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
// barrier answers as could-not-tell; Store replaces it whole, durably, before it answers.
type JournalStore interface {
	Load() (Journal, error)
	Store(Journal) error
}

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
	// Holders are the processes that hold the home, every one of them; none when no home is
	// mounted. An error is could-not-tell.
	Holders(ctx context.Context) ([]Holder, error)
	// EndHolders ends each of holders that still holds the home, signalling only a process
	// proved to be the one named, and waits within ctx until nothing holds the home.
	EndHolders(ctx context.Context, holders []Holder) error
	// Unmount unmounts the home whose mount is mount, within ctx: none at the target and none
	// left anywhere is done, and another mount at the target is refused, never unmounted. An
	// error is a home that may still be mounted, or may have been detached.
	Unmount(ctx context.Context, mount uint64) error
	// Unmounted is nil when no home of either kind is mounted at the target: what a suspend
	// asked again proves before it answers Suspended once more.
	Unmounted(ctx context.Context) error
	// Remount mounts the home again from the confirmed document, within ctx, and proves the
	// mount that home; one mounted already is proved and left as it is.
	Remount(ctx context.Context) error
	// Mounted proves, within ctx and under the lock every mutation of the home takes, the home
	// the confirmed document names mounted, and with none confirmed that none was expected
	// and none is mounted or waiting to be; and then runs then, still under that lock, so the
	// barrier leaves the phase in which the receiver takes a push before anything else can.
	Mounted(ctx context.Context, expected bool, then func() error) error
}

// Barrier is a suspension's barrier in one guest.
type Barrier struct {
	Journal JournalStore
	Apps    Freezer
	Home    Home
	// AgentCgroup is the path of the agent's unit's cgroup beneath the cgroup root, thawed
	// before the agent is started on the way back.
	AgentCgroup string
	// SetClock sets the guest's clock; Now reads it, nil being the system's.
	SetClock func(time.Time) error
	Now      func() time.Time
}

// The bounds of a suspend and a wake, from the request's reading to the answer.
const (
	// FreezeAppsBound is how long the applications are given to be proved frozen, or thawed.
	FreezeAppsBound = 10 * time.Second
	// HoldersBound is how long the holders of the home are given to be listed, or ended.
	HoldersBound = 10 * time.Second
	// UnmountBound is how long the home's unmount, or its mount again, may take (measured
	// 373 to 390 ms for an EFS home, #1262).
	UnmountBound = 10 * time.Second
	// releaseBound is the most the way back takes once the home is mounted: the agent's
	// start and the two thaws, each its own bound.
	releaseBound = AgentStartBound + 2*FreezeAppsBound
	// SuspendBound is the most a suspend takes: its home's check, its agent's end, the freeze,
	// the holders twice, the sync, the unmount, and a refusal's way back.
	SuspendBound = UnmountBound + AgentEndBound + FreezeAppsBound + 2*HoldersBound + SyncBound + UnmountBound +
		releaseBound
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

// outsideBarrier answers fn only while the barrier holds nothing (#514): a settle, a sync or
// a resume-agent is refused while a suspension holds the guest, whose way back is the
// barrier's own, and busy while a barrier step runs.
func (s *Server) outsideBarrier(fn func() Report) Report {
	if s.Barrier == nil {
		return fn()
	}

	if !s.barrier.TryLock() {
		return unsettled(WhyBusy)
	}
	defer s.barrier.Unlock()

	j, err := s.Barrier.Journal.Load()
	if err != nil {
		s.logf("the barrier's journal could not be read", err)

		return unsettled(WhyBarrier)
	}

	if j.Phase != PhaseIdle {
		return unsettled(WhyBarrier)
	}

	return fn()
}

// barrierRun is one request's run of the barrier, with the journal as it stands.
type barrierRun struct {
	s *Server
	b *Barrier
	j Journal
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

// set applies change to the journal and stores it, keeping the journal as it was when the
// store fails: what a failed store did not record is never acted on.
func (r *barrierRun) set(change func(*Journal)) error {
	was := r.j
	was.Frozen, was.Ended, was.Done = slices.Clone(r.j.Frozen), slices.Clone(r.j.Ended), slices.Clone(r.j.Done)

	change(&r.j)

	if err := r.store(); err != nil {
		r.j = was

		return err
	}

	return nil
}

// done is the attempts that ended here with attempt added, the oldest dropped past maxDone.
func done(list []string, attempt string) []string {
	if slices.Contains(list, attempt) {
		return list
	}

	list = append(slices.Clone(list), attempt)
	if len(list) > maxDone {
		list = list[len(list)-maxDone:]
	}

	return list
}

// suspend answers a suspend of req.attempt.
func (r *barrierRun) suspend(ctx context.Context, req barrierRequest) Report {
	switch {
	case r.j.Phase == PhaseIdle && r.j.Attempt == req.attempt:
		// ANSWERED BEFORE AND REFUSED: the same refusal, never a second run of an attempt. AN
		// ATTEMPT ALREADY RELEASED is never suspended again.
		if r.j.Outcome != nil && r.j.Outcome.State == Unsettled {
			return *r.j.Outcome
		}

		return unsettled(WhyBarrier)
	case r.j.Phase == PhaseIdle && slices.Contains(r.j.Done, req.attempt):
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
		return r.unmount(ctx)
	case r.j.Outcome != nil:
		// A REFUSAL BEING UNDONE BY A SERVICE THAT RESTARTED: finished, and answered.
		answer, _ := r.undo(ctx)

		return answer
	}

	// FREEZING OR FROZEN, BEGUN NOW OR BY A SERVICE THAT RESTARTED: every step from here is
	// one asked again whole.

	// THE HOME AS IT IS FIRST, before anything is ended or frozen: a home that could not be
	// mounted back from its confirmed document is never unmounted, and the mount found is the
	// one the unmount is held to.
	checkCtx, cancel := context.WithTimeout(ctx, UnmountBound)
	home, checked := r.b.Home.Check(checkCtx)

	cancel()

	if checked != nil {
		r.s.logf("the owner's home is not the one its confirmed document names, so it is not unmounted", checked)

		return r.refuse(ctx, unsettled(WhyHome))
	}

	if err := r.set(func(j *Journal) {
		j.HadHome, j.HomeMount = home.Mounted, home.Mount
		j.AgentEnded = true
	}); err != nil {
		r.s.logf("a suspend could not record its home and its agent's end", err)

		return r.refuse(ctx, unsettled(WhyBarrier))
	}

	endCtx, cancel := context.WithTimeout(ctx, AgentEndBound)
	ended := r.s.Agent.End(endCtx)

	cancel()

	if ended != nil {
		r.s.logf("the coding agent did not end within its bound before a suspend", ended)

		return r.refuse(ctx, unsettled(WhyAgent))
	}

	freezeCtx, cancel := context.WithTimeout(ctx, FreezeAppsBound)
	frozen := r.b.Apps.Freeze(freezeCtx, slices.Clone(r.j.Frozen), func(cg Cgroup) error {
		return r.set(func(j *Journal) { j.Frozen = append(j.Frozen, cg) })
	})

	cancel()

	if frozen != nil {
		r.s.logf("the applications could not all be proved frozen before a suspend", frozen)

		return r.refuse(ctx, unsettled(WhyApps))
	}

	if err := r.set(func(j *Journal) { j.Phase = PhaseFrozen }); err != nil {
		r.s.logf("a suspend could not record its freeze", err)

		return r.refuse(ctx, unsettled(WhyBarrier))
	}

	if refusal, ok := r.holders(ctx, req.endHolders); !ok {
		return r.refuse(ctx, refusal)
	}

	syncCtx, cancel := context.WithTimeout(ctx, SyncBound)
	synced := r.s.Agent.Sync(syncCtx)

	cancel()

	if synced != nil {
		r.s.logf("the home and the checkout could not be synced before a suspend", synced)

		return r.refuse(ctx, unsettled(WhySync))
	}

	// FROM HERE THE HOME MAY BE DETACHED, and nothing is thawed before it is proved mounted
	// again: written before the unmount is asked. A store that fails leaves the journal as it
	// was, so the unmount was never asked and the refusal is undone as any before it.
	if err := r.set(func(j *Journal) { j.Phase = PhaseUnmounting }); err != nil {
		r.s.logf("a suspend could not record its unmount", err)

		return r.refuse(ctx, unsettled(WhyBarrier))
	}

	return r.unmount(ctx)
}

// suspendedAgain answers a suspend asked again of a guest suspended, once it proves no home
// is mounted: a push of a home since (the one before a wake) means the guest is no longer
// what was captured, and is answered so, never Suspended.
func (r *barrierRun) suspendedAgain(ctx context.Context) Report {
	unmountedCtx, cancel := context.WithTimeout(ctx, UnmountBound)
	defer cancel()

	if err := r.b.Home.Unmounted(unmountedCtx); err != nil {
		r.s.logf("a suspend asked again found a home mounted since it was answered", err)

		return unsettled(WhyBarrier)
	}

	return Report{State: Suspended, Holders: r.j.Ended, HoldersMore: r.j.EndedMore}
}

// holders names the processes that hold the home and answers a refusal for them, or, when
// end, ends them, records them, and answers ok once none holds it. Their names are the
// guest's word and reach only the answer.
func (r *barrierRun) holders(ctx context.Context, end bool) (Report, bool) {
	listCtx, cancel := context.WithTimeout(ctx, HoldersBound)
	holders, err := r.b.Home.Holders(listCtx)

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
	if err := r.set(func(j *Journal) { j.Ended, j.EndedMore = mergeHolders(j.Ended, j.EndedMore, holders) }); err != nil {
		r.s.logf("a suspend could not record the holders it ends", err)

		return unsettled(WhyBarrier), false
	}

	endCtx, cancel := context.WithTimeout(ctx, HoldersBound)
	ended := r.b.Home.EndHolders(endCtx, holders)

	cancel()

	if ended != nil {
		r.s.logf("the processes holding the owner's home could not all be ended", ended)

		return Report{State: Unsettled, Why: WhyHolders, Holders: named, HoldersMore: more}, false
	}

	return Report{}, true
}

// boundHolders is holders as an answer names them: at most MaxHolders, the rest counted.
func boundHolders(holders []Holder) ([]Holder, int) {
	if len(holders) <= MaxHolders {
		return holders, 0
	}

	return holders[:MaxHolders], len(holders) - MaxHolders
}

// mergeHolders is the holders a journal names with more added, each pid once, bounded as an
// answer names them.
func mergeHolders(named []Holder, more int, add []Holder) ([]Holder, int) {
	all := slices.Clone(named)

	for _, h := range add {
		if !slices.ContainsFunc(all, func(o Holder) bool { return o.PID == h.PID }) {
			all = append(all, h)
		}
	}

	bounded, extra := boundHolders(all)

	return bounded, more + extra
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

		return unsettled(WhyHome)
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
	if r.j.Phase.detachable() {
		return unsettled(WhyBarrier)
	}

	if err := r.set(func(j *Journal) { j.Outcome = &why }); err != nil {
		r.s.logf("a refused suspend could not record its refusal, so it releases nothing", err)

		return unsettled(WhyBarrier)
	}

	answer, _ := r.undo(ctx)

	return answer
}

// undo releases a refused suspend whose refusal the journal records, and answers that
// refusal, and true, once everything is released and the attempt is recorded done; what is
// still held otherwise, and false.
func (r *barrierRun) undo(ctx context.Context) (Report, bool) {
	why := *r.j.Outcome

	if back := r.release(ctx); back.State != Woken {
		return back, false
	}

	if err := r.set(func(j *Journal) {
		*j = Journal{Phase: PhaseIdle, Attempt: j.Attempt, Outcome: &why, Done: done(j.Done, j.Attempt)}
	}); err != nil {
		r.s.logf("a refused suspend could not record its end", err)

		return unsettled(WhyBarrier), false
	}

	return why, true
}

// back answers a wake or an unsuspend of req.attempt.
func (r *barrierRun) back(ctx context.Context, req barrierRequest) Report {
	wake := req.kind == RequestWake

	switch {
	case r.j.Phase == PhaseIdle && (r.j.Attempt == req.attempt || slices.Contains(r.j.Done, req.attempt)):
		// ANSWERED BEFORE: a release already made, or an unsuspend of a suspend that was
		// refused and released itself. A wake only of a guest that was released by one.
		if !wake || (r.j.Attempt == req.attempt && r.j.Outcome != nil && r.j.Outcome.State == Woken) {
			return Report{State: Woken}
		}

		return unsettled(WhyBarrier)
	case r.j.Phase == PhaseIdle && wake:
		return unsettled(WhyBarrier)
	case r.j.Phase == PhaseIdle:
		// AN UNSUSPEND OF AN ATTEMPT THAT NEVER BEGAN HERE holds nothing to release, and is
		// recorded done, so a suspend of it delivered late is never run.
		if err := r.set(func(j *Journal) { j.Done = done(j.Done, req.attempt) }); err != nil {
			r.s.logf("an unsuspend could not record its attempt", err)

			return unsettled(WhyBarrier)
		}

		return Report{State: Woken}
	case r.j.Attempt != req.attempt:
		return unsettled(WhyBarrier)
	case wake && r.j.Phase != PhaseSuspended && r.j.Phase != PhaseWaking:
		// A WAKE IS A RESTORE'S, OF A GUEST CAPTURED SUSPENDED: one that is not was never
		// captured, and only its unsuspend releases it.
		return unsettled(WhyBarrier)
	case !wake && r.j.Outcome != nil && r.j.Phase != PhaseSuspended:
		// A REFUSAL BEING UNDONE: its unsuspend finishes the undo.
		if back, released := r.undo(ctx); !released {
			return back
		}

		return Report{State: Woken}
	}

	// THE HOME FIRST, AND NOTHING THAWED BEFORE IT IS PROVED. A wake's was pushed by its node:
	// proved, and the journal moved out of PhaseSuspended (the one phase in which the receiver
	// takes a push), under the one lock every mutation of the home takes. An unsuspend's is
	// mounted again from the confirmed document, where its suspend may have detached it.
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
		*j = Journal{Phase: PhaseIdle, Attempt: j.Attempt, Outcome: &woken, Done: done(j.Done, j.Attempt)}
	}); err != nil {
		r.s.logf("a release could not record its end", err)

		return unsettled(WhyBarrier)
	}

	return woken
}

// home proves a wake's home mounted and moves its journal to PhaseWaking under the home's
// lock, or mounts an unsuspend's again where its suspend may have detached one, answering
// why not.
func (r *barrierRun) home(ctx context.Context, wake bool) string {
	homeCtx, cancel := context.WithTimeout(ctx, UnmountBound)
	defer cancel()

	if wake {
		if r.j.Phase == PhaseWaking {
			// MOVED ALREADY, BY A WAKE THAT PROVED IT: proved again, under the lock.
			if err := r.b.Home.Mounted(homeCtx, r.j.HadHome, func() error { return nil }); err != nil {
				r.s.logf("a wake asked again found the owner's home not mounted", err)

				return WhyHome
			}

			return ""
		}

		if err := r.b.Home.Mounted(homeCtx, r.j.HadHome, func() error {
			return r.set(func(j *Journal) { j.Phase, j.Outcome = PhaseWaking, nil })
		}); err != nil {
			r.s.logf("a wake found the owner's home not mounted, so nothing is released", err)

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

			j.Phase, j.Outcome = PhaseWaking, nil
		}); err != nil {
			r.s.logf("an unsuspend could not begin", err)

			return WhyBarrier
		}
	}

	if r.j.HomeOp == "" {
		return ""
	}

	if !r.j.HadHome {
		// NO HOME WAS MOUNTED WHEN IT BEGAN: none is mounted again, and none may have appeared.
		if err := r.b.Home.Unmounted(homeCtx); err != nil {
			r.s.logf("an unsuspend of a guest suspended with no home found one mounted", err)

			return WhyHome
		}

		return r.clearHomeOp()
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
// is. An agent that will not start is left owing its start (its settle's marker), and the
// guest is released all the same: its applications are never held for its agent. Answered
// Woken once everything is thawed, Unsettled with what is still held otherwise.
func (r *barrierRun) release(ctx context.Context) Report {
	// THE AGENT'S UNIT FIRST, so its start does not wait on a frozen cgroup.
	if err := r.thaw(ctx, func(cg Cgroup) bool { return cg.Path == r.b.AgentCgroup }); err != nil {
		r.s.logf("the coding agent's unit could not be thawed", err)

		return unsettled(WhyApps)
	}

	if r.j.AgentEnded {
		if why := r.startAgent(ctx); why != "" {
			return unsettled(why)
		}
	}

	if err := r.thaw(ctx, func(Cgroup) bool { return true }); err != nil {
		r.s.logf("the applications could not all be thawed", err)

		return unsettled(WhyApps)
	}

	return Report{State: Woken}
}

// startAgent starts the agent a suspend ended, its obligation recorded first: whether the end
// found an agent is read once from the settle's marker and kept in the journal, and an owed
// start is marked owed again before each start, so a start whose service restarted after it
// took the marker is still made. A start that fails is logged and left owed.
func (r *barrierRun) startAgent(ctx context.Context) string {
	if !r.j.AgentOwedKnown {
		owed, err := r.s.Agent.StartOwed()
		if err != nil {
			r.s.logf("whether the suspend ended a running agent could not be read", err)

			return WhyAgent
		}

		if err := r.set(func(j *Journal) { j.AgentOwedKnown, j.AgentOwed = true, owed }); err != nil {
			r.s.logf("a release could not record its agent's start", err)

			return WhyBarrier
		}
	}

	if r.j.AgentOwed {
		if err := r.s.Agent.OweStart(); err != nil {
			r.s.logf("the coding agent's start could not be marked owed", err)

			return WhyAgent
		}

		startCtx, cancel := context.WithTimeout(ctx, AgentStartBound)
		started := r.s.Agent.Start(startCtx)

		cancel()

		if started != nil && !errors.Is(started, ErrNotEnded) && !errors.Is(started, ErrHandedOver) {
			r.s.logf("the coding agent could not be started on its way back; its start is owed", started)
		}
	}

	if err := r.set(func(j *Journal) { j.AgentEnded, j.AgentOwedKnown, j.AgentOwed = false, false, false }); err != nil {
		r.s.logf("a release could not record its agent's start", err)

		return WhyBarrier
	}

	return ""
}

// thaw lets go of every owned cgroup which, newest frozen first, each within a bound of its
// own and forgotten once it is let go of.
func (r *barrierRun) thaw(ctx context.Context, which func(Cgroup) bool) error {
	for i := len(r.j.Frozen) - 1; i >= 0; i-- {
		cg := r.j.Frozen[i]
		if !which(cg) {
			continue
		}

		thawCtx, cancel := context.WithTimeout(ctx, FreezeAppsBound)
		err := r.b.Apps.Thaw(thawCtx, cg)

		cancel()

		if err != nil {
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
