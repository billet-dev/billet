package guestcheckout

import (
	"context"
	"errors"
	"fmt"
	"time"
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
// A JOURNALLED STATE MACHINE. Every change the barrier makes is written to its journal
// before it is made, so a checkout service that restarts mid-barrier (it is Restart=always)
// reads where it was and continues, and a thaw releases only what the journal owns. What
// the guest says decides nothing for the node but whether it pauses and whether it
// releases.

// Phase is where the barrier is.
type Phase string

const (
	// PhaseIdle holds nothing: no suspend under way, or the last one answered and released.
	PhaseIdle Phase = "idle"
	// PhaseFreezing is a suspend begun: the agent may be ending, and the cgroups its journal
	// names may be frozen.
	PhaseFreezing Phase = "freezing"
	// PhaseFrozen is every application proved frozen, the holders and the sync still to come.
	PhaseFrozen Phase = "frozen"
	// PhaseUnmounting is a suspend whose unmount of the home may have begun: from here on
	// nothing is thawed before the home is proved mounted again.
	PhaseUnmounting Phase = "unmounting"
	// PhaseSuspended is a suspend answered Suspended: the home unmounted, everything else
	// held, waiting for a wake (restored) or an unsuspend (aborted).
	PhaseSuspended Phase = "suspended"
	// PhaseWaking is a wake or an unsuspend under way.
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

// detachable says a suspend in phase p may have begun to unmount the home.
func (p Phase) detachable() bool {
	return p == PhaseUnmounting || p == PhaseSuspended || p == PhaseWaking
}

// Cgroup is one cgroup the barrier froze, by its path beneath the cgroup root and the inode
// of its directory: a thaw releases it only while the path is still that directory, never a
// unit that replaced it under the same name.
type Cgroup struct {
	Path  string `json:"path"`
	Inode uint64 `json:"inode"`
}

// Journal is the barrier's record of where it is, written before every change it makes.
type Journal struct {
	Phase Phase `json:"phase"`
	// Attempt is the suspend this journal is about, the generation it captures: a request of
	// any other attempt is refused while the barrier holds the guest.
	Attempt string `json:"attempt,omitempty"`
	// Frozen are the cgroups this barrier froze and has not let go of.
	Frozen []Cgroup `json:"frozen,omitempty"`
	// AgentEnded says this attempt's suspend asked the agent to end, so the way back starts
	// it (Agent.Start, which starts nothing a settle's marker says it did not end).
	AgentEnded bool `json:"agent_ended,omitempty"`
	// Ended are the holders of the home this suspend ended at its owner's asking, recorded
	// before any was signalled, and EndedMore how many more there were.
	Ended     []Holder `json:"ended,omitempty"`
	EndedMore int      `json:"ended_more,omitempty"`
	// HomeOp is a home operation ("unmount" or "remount") begun and not seen to return: a
	// kernel operation that outlived its bound is left visible as needing recovery.
	HomeOp string `json:"home_op,omitempty"`
	// Outcome is what this attempt's suspend, wake or unsuspend was last answered, which a
	// duplicate of it is answered again.
	Outcome *Report `json:"outcome,omitempty"`
}

// The home operations a journal names.
const (
	homeOpUnmount = "unmount"
	homeOpRemount = "remount"
)

// maxFrozen bounds the cgroups one journal names: far past what a workspace's guest runs.
const maxFrozen = 4096

// check refuses a journal the barrier would not write.
func (j Journal) check() error {
	switch {
	case !j.Phase.valid():
		return errors.New("guestcheckout: a barrier journal in no phase of the set")
	case j.Phase != PhaseIdle && !isAttempt(j.Attempt):
		return errors.New("guestcheckout: a barrier journal holding the guest for no attempt")
	case j.Attempt != "" && !isAttempt(j.Attempt):
		return errors.New("guestcheckout: a barrier journal naming no attempt's id")
	case len(j.Frozen) > maxFrozen:
		return fmt.Errorf("guestcheckout: a barrier journal naming more than %d cgroups", maxFrozen)
	case len(j.Ended) > MaxHolders || j.EndedMore < 0 || j.EndedMore > MaxCount:
		return errors.New("guestcheckout: a barrier journal naming more holders than an answer may")
	case j.HomeOp != "" && j.HomeOp != homeOpUnmount && j.HomeOp != homeOpRemount:
		return errors.New("guestcheckout: a barrier journal naming a home operation outside the set")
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
// root, each element a plain name, never "." or "..", no empty element.
func cgroupPath(p string) bool {
	if p == "" || len(p) > 4096 || p[0] == '/' || p[len(p)-1] == '/' {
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
	// Freeze freezes every cgroup the barrier does not keep running and that owned does not
	// already name, calling own with each before it is frozen, and lists again until a
	// listing finds nothing more; then it proves every populated cgroup outside what is kept
	// reads frozen. An error leaves what was owned frozen, which Thaw lets go of.
	Freeze(ctx context.Context, owned []Cgroup, own func(Cgroup) error) error
	// Thaw lets go of cg, only while its path is still the directory of its inode, and waits
	// within ctx until it reads thawed. A cgroup gone, or replaced, is nothing to let go of.
	Thaw(ctx context.Context, cg Cgroup) error
}

// Home is the owner's home as the barrier acts on it.
type Home interface {
	// Check is nil when the home the kept document names is what is mounted, or when no
	// document is kept and no home is mounted: a home that could not be mounted back from
	// its document is never unmounted.
	Check(ctx context.Context) error
	// Holders are the processes that hold the home, every one of them; none when no home is
	// mounted. An error is could-not-tell.
	Holders(ctx context.Context) ([]Holder, error)
	// EndHolders ends each of holders that still holds the home, signalling only a process
	// proved to be it, and waits within ctx until none of them does.
	EndHolders(ctx context.Context, holders []Holder) error
	// Unmount unmounts the home, within ctx; a home not mounted is nothing to do. An error
	// is a home that may still be mounted, or may have been detached.
	Unmount(ctx context.Context) error
	// Remount mounts the home again from the kept document, within ctx; one mounted already
	// is left as it is, and no document kept is nothing to do.
	Remount(ctx context.Context) error
	// Mounted is nil when the home the kept document names is mounted, or no document is
	// kept: what a wake proves before it releases anything.
	Mounted(ctx context.Context) error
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
	// releaseBound is the most the way back takes once the home is mounted: the clock, the
	// agent's start and the thaw.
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

// suspend answers a suspend of req.attempt.
func (r *barrierRun) suspend(ctx context.Context, req barrierRequest) Report {
	switch {
	case r.j.Phase == PhaseIdle && r.j.Attempt == req.attempt:
		// ANSWERED BEFORE AND REFUSED: the same refusal, never a second run of an attempt. AN
		// ATTEMPT ALREADY WOKEN is a generation already run from, never suspended again.
		if r.j.Outcome != nil && r.j.Outcome.State != Woken {
			return *r.j.Outcome
		}

		return unsettled(WhyBarrier)
	case r.j.Phase == PhaseIdle:
		r.j = Journal{Phase: PhaseFreezing, Attempt: req.attempt}

		if err := r.store(); err != nil {
			r.s.logf("a suspend could not begin", err)

			return unsettled(WhyBarrier)
		}
	case r.j.Attempt != req.attempt, r.j.Phase == PhaseWaking:
		return unsettled(WhyBarrier)
	case r.j.Phase == PhaseSuspended:
		return Report{State: Suspended, Holders: r.j.Ended, HoldersMore: r.j.EndedMore}
	case r.j.Phase == PhaseUnmounting:
		return r.unmount(ctx)
	}

	// FREEZING OR FROZEN, BEGUN NOW OR BY A SERVICE THAT RESTARTED: every step from here is
	// one asked again whole.

	// THE HOME'S KEPT DOCUMENT FIRST, before anything is ended or frozen: a home that could
	// not be mounted back from it is never unmounted.
	checkCtx, cancel := context.WithTimeout(ctx, UnmountBound)
	checked := r.b.Home.Check(checkCtx)

	cancel()

	if checked != nil {
		r.s.logf("the owner's home is not the one its kept document names, so it is not unmounted", checked)

		return r.refuse(ctx, unsettled(WhyHome))
	}

	if !r.j.AgentEnded {
		r.j.AgentEnded = true

		if err := r.store(); err != nil {
			r.s.logf("a suspend could not record its agent's end", err)

			return r.refuse(ctx, unsettled(WhyBarrier))
		}
	}

	endCtx, cancel := context.WithTimeout(ctx, AgentEndBound)
	ended := r.s.Agent.End(endCtx)

	cancel()

	if ended != nil {
		r.s.logf("the coding agent did not end within its bound before a suspend", ended)

		return r.refuse(ctx, unsettled(WhyAgent))
	}

	freezeCtx, cancel := context.WithTimeout(ctx, FreezeAppsBound)
	frozen := r.b.Apps.Freeze(freezeCtx, r.j.Frozen, func(cg Cgroup) error {
		r.j.Frozen = append(r.j.Frozen, cg)

		return r.store()
	})

	cancel()

	if frozen != nil {
		r.s.logf("the applications could not all be proved frozen before a suspend", frozen)

		return r.refuse(ctx, unsettled(WhyApps))
	}

	r.j.Phase = PhaseFrozen
	if err := r.store(); err != nil {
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
	// again: written before the unmount is asked.
	r.j.Phase = PhaseUnmounting
	if err := r.store(); err != nil {
		r.s.logf("a suspend could not record its unmount", err)

		// NEVER ASKED, so nothing was detached: released as any refusal before it.
		return r.refuse(ctx, unsettled(WhyBarrier))
	}

	return r.unmount(ctx)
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

	// RECORDED BEFORE ANY IS SIGNALLED, so what a suspend ended is said whatever ends it.
	r.j.Ended, r.j.EndedMore = named, more
	if err := r.store(); err != nil {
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

// unmount unmounts the home of a suspend in PhaseUnmounting, and answers Suspended once it
// is. A failure leaves everything held: the home may have been detached, and only an
// unsuspend, which mounts it again first, releases it.
func (r *barrierRun) unmount(ctx context.Context) Report {
	r.j.HomeOp = homeOpUnmount
	if err := r.store(); err != nil {
		r.s.logf("a suspend could not record its home's unmount", err)

		return unsettled(WhyBarrier)
	}

	unmountCtx, cancel := context.WithTimeout(ctx, UnmountBound)
	unmounted := r.b.Home.Unmount(unmountCtx)

	cancel()

	if unmounted != nil {
		r.s.logf("the owner's home could not be unmounted before a suspend; the applications are held until an "+
			"unsuspend mounts it again", unmounted)

		return unsettled(WhyHome)
	}

	done := Report{State: Suspended, Holders: r.j.Ended, HoldersMore: r.j.EndedMore}

	r.j.HomeOp, r.j.Phase, r.j.Outcome = "", PhaseSuspended, &done
	if err := r.store(); err != nil {
		r.s.logf("a suspend could not record its end", err)

		return unsettled(WhyBarrier)
	}

	return done
}

// refuse answers a suspend refused before its home could be detached, as why, once
// everything it did is undone: its agent started again and its applications thawed. An undo
// that fails is answered instead, everything it could not undo still held, for an unsuspend.
// ONLY BEFORE PhaseUnmounting IS RECORDED: from there the way back is an unsuspend's, which
// mounts the home again first.
func (r *barrierRun) refuse(ctx context.Context, why Report) Report {
	if back := r.release(ctx); back.State != Woken {
		return back
	}

	r.j = Journal{Phase: PhaseIdle, Attempt: r.j.Attempt, Outcome: &why}
	if err := r.store(); err != nil {
		r.s.logf("a refused suspend could not record its refusal", err)
	}

	return why
}

// back answers a wake or an unsuspend of req.attempt.
func (r *barrierRun) back(ctx context.Context, req barrierRequest) Report {
	wake := req.kind == RequestWake

	switch {
	case r.j.Attempt == req.attempt && r.j.Phase == PhaseIdle && r.j.Outcome != nil &&
		(r.j.Outcome.State == Woken || (!wake && r.j.Outcome.State != Woken)):
		// ANSWERED BEFORE: a release already made, or an unsuspend of a suspend that was
		// refused and released itself.
		return Report{State: Woken}
	case !wake && r.j.Phase == PhaseIdle && r.j.Attempt != req.attempt:
		// AN UNSUSPEND OF AN ATTEMPT THAT NEVER BEGAN HERE holds nothing to release.
		return Report{State: Woken}
	case r.j.Attempt != req.attempt || r.j.Phase == PhaseIdle:
		return unsettled(WhyBarrier)
	case wake && r.j.Phase != PhaseSuspended && r.j.Phase != PhaseWaking:
		// A WAKE IS A RESTORE'S, OF A GUEST CAPTURED SUSPENDED: one that is not was never
		// captured, and only its unsuspend releases it.
		return unsettled(WhyBarrier)
	}

	detached := r.j.Phase.detachable()

	// THE HOME FIRST, AND NOTHING THAWED BEFORE IT IS PROVED. A wake's was pushed by its node,
	// and is proved before the journal leaves PhaseSuspended, the phase in which the receiver
	// takes a push: a wake that finds it missing is asked again once the node pushes it again.
	if wake {
		if why := r.home(ctx, true, detached); why != "" {
			return unsettled(why)
		}
	}

	if r.j.Phase != PhaseWaking {
		r.j.Phase = PhaseWaking
		if err := r.store(); err != nil {
			r.s.logf("a release could not begin", err)

			return unsettled(WhyBarrier)
		}
	}

	// AN UNSUSPEND'S IS MOUNTED AGAIN FROM THE KEPT DOCUMENT, by this service, where its
	// suspend may have detached it.
	if !wake {
		if why := r.home(ctx, false, detached); why != "" {
			return unsettled(why)
		}
	}

	if off := r.now().Sub(req.at); off > WakeClockTolerance || off < -WakeClockTolerance {
		if err := r.b.SetClock(req.at); err != nil {
			r.s.logf("the clock could not be set to the node's before a release", err)

			return unsettled(WhyClock)
		}
	}

	if back := r.release(ctx); back.State != Woken {
		return back
	}

	woken := Report{State: Woken}

	r.j = Journal{Phase: PhaseIdle, Attempt: r.j.Attempt, Outcome: &woken}
	if err := r.store(); err != nil {
		r.s.logf("a release could not record its end", err)

		return unsettled(WhyBarrier)
	}

	return woken
}

// home proves a wake's home mounted, or mounts an unsuspend's again where its suspend may
// have detached it, answering why not.
func (r *barrierRun) home(ctx context.Context, wake, detached bool) string {
	homeCtx, cancel := context.WithTimeout(ctx, UnmountBound)
	defer cancel()

	if wake {
		if err := r.b.Home.Mounted(homeCtx); err != nil {
			r.s.logf("a wake found the owner's home not mounted, so nothing is released", err)

			return WhyHome
		}

		return ""
	}

	if !detached {
		return ""
	}

	r.j.HomeOp = homeOpRemount
	if err := r.store(); err != nil {
		r.s.logf("an unsuspend could not record its home's mount", err)

		return WhyBarrier
	}

	if err := r.b.Home.Remount(homeCtx); err != nil {
		r.s.logf("the owner's home could not be mounted again after an aborted suspend", err)

		return WhyHome
	}

	r.j.HomeOp = ""
	if err := r.store(); err != nil {
		r.s.logf("an unsuspend could not record its home's mount", err)

		return WhyBarrier
	}

	return ""
}

// release lets the guest go: the agent's cgroup thawed and the agent started where its
// suspend ended it, then every other cgroup the journal owns thawed, each forgotten once it
// is. Answered Woken once all of that is done, Unsettled with what is still held otherwise.
func (r *barrierRun) release(ctx context.Context) Report {
	thawCtx, cancel := context.WithTimeout(ctx, FreezeAppsBound)
	defer cancel()

	// THE AGENT'S UNIT FIRST, so its start does not wait on a frozen cgroup.
	if err := r.thaw(thawCtx, func(cg Cgroup) bool { return cg.Path == r.b.AgentCgroup }); err != nil {
		r.s.logf("the coding agent's unit could not be thawed", err)

		return unsettled(WhyApps)
	}

	if r.j.AgentEnded {
		startCtx, cancel := context.WithTimeout(ctx, AgentStartBound)
		started := r.s.Agent.Start(startCtx)

		cancel()

		// NOTHING ENDED, NOTHING STARTED, and a stop of its unit stands: none of them owes a
		// start.
		if started != nil && !errors.Is(started, ErrNotEnded) && !errors.Is(started, ErrHandedOver) {
			r.s.logf("the coding agent could not be started before the applications were released", started)

			return unsettled(WhyAgent)
		}

		r.j.AgentEnded = false
		if err := r.store(); err != nil {
			r.s.logf("a release could not record its agent's start", err)

			return unsettled(WhyBarrier)
		}
	}

	if err := r.thaw(thawCtx, func(Cgroup) bool { return true }); err != nil {
		r.s.logf("the applications could not all be thawed", err)

		return unsettled(WhyApps)
	}

	return Report{State: Woken}
}

// thaw lets go of every owned cgroup which, in reverse of the order they were frozen,
// forgetting each once it is let go of.
func (r *barrierRun) thaw(ctx context.Context, which func(Cgroup) bool) error {
	for i := len(r.j.Frozen) - 1; i >= 0; i-- {
		cg := r.j.Frozen[i]
		if !which(cg) {
			continue
		}

		if err := r.b.Apps.Thaw(ctx, cg); err != nil {
			return err
		}

		r.j.Frozen = append(r.j.Frozen[:i:i], r.j.Frozen[i+1:]...)
		if err := r.store(); err != nil {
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
