package firecracker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/guestcheckout"
	"github.com/billet-dev/billet/internal/guesthold"
	"github.com/billet-dev/billet/internal/provider"
)

// scratchMount is where a suspension's scratch is mounted inside its VMM's chroot (#514), a
// directory billet makes before the mount.
const scratchMount = "billet-scratch"

// The files a suspension's capture asks its VMM to write onto the scratch, as the VMM sees
// them.
const (
	suspendStateFile  = "state"
	suspendMemoryFile = "memory"
)

// SuspendWorkspace captures one generation of a running workspace (#514, provider.
// WorkspaceSuspender's SuspendWorkspace, unexported until a resume lands, since the method set
// alone makes a node say it suspends).
//
// Everything that can refuse refuses before the guest is touched. Then, each name recorded in
// the jail before it is made: the guest's barrier settles and freezes it (an answer other than
// suspended is undone), the VMM is paused, both its disks are written back and snapshotted, a
// scratch under a key only memory holds is mounted inside the VMM's own mount namespace, the
// VMM writes its state and memory there, and each is sealed through req.Sealer into the
// generation's directory. The record (record.json) is the point of no return: written durably,
// then the jail's phase, then the root's rename. Only then, the lease's lock let go, the VMM is
// stopped by the teardown every stop is, which reads the records and keeps the disks.
//
// A failure before the record is undone (abortSuspend), and answered ErrSuspendAborted once
// every step of the undo is proved; one that cannot be is could-not-tell. Asked again, a
// suspension whose record is durable is finished, never captured twice, and one that is not is
// undone.
func (p *Provider) SuspendWorkspace(ctx context.Context, req provider.SuspendRequest) (provider.GenerationEvidence,
	provider.Teardown, error,
) {
	lease, ours := provider.LeaseOf(req.Instance)
	if !ours || !isWorkspaceID(lease) || !isWorkspaceID(req.Generation) || req.Sealer == nil {
		return provider.GenerationEvidence{}, provider.TeardownRequested, fmt.Errorf(
			"firecracker: a suspend of %s as %s, with a sealer %t, is not one billet asks", bounded(req.Instance),
			bounded(req.Generation), req.Sealer != nil)
	}

	ev, err := p.suspendLocked(ctx, req, lease)
	if err != nil {
		return provider.GenerationEvidence{}, provider.TeardownRequested, err
	}

	// PAST THE POINT OF NO RETURN, THE STOP EVERY STOP IS: the teardown reads the records the
	// suspension left (releaseRoot), finishes the rename, keeps the disks and removes the
	// scratch. One that fails is a stop asked again; the generation is complete either way.
	if err := p.destroy(ctx, req.Instance); err != nil {
		p.log.Warn("a suspended workspace's VMM is not yet stopped; its stop is asked again", "instance",
			req.Instance, "generation", req.Generation, "error", err)

		return ev, provider.TeardownRequested, nil
	}

	return ev, provider.TeardownStopped, nil
}

// suspendLocked is SuspendWorkspace's work under the lease's lock, to the record and the
// root's rename.
func (p *Provider) suspendLocked(ctx context.Context, req provider.SuspendRequest, lease string,
) (provider.GenerationEvidence, error) {
	if p.generationsDir == "" {
		return provider.GenerationEvidence{}, fmt.Errorf("firecracker: %w: %w", provider.ErrSuspendAborted,
			errNoGenerations)
	}

	suspensions, ok := p.disk.(WorkspaceSuspensions)
	if !ok {
		return provider.GenerationEvidence{}, fmt.Errorf("firecracker: %w: this node's root disk keeps no "+
			"suspension", provider.ErrSuspendAborted)
	}

	unlock, err := p.lockLease(ctx, req.Instance)
	if err != nil {
		return provider.GenerationEvidence{}, err
	}
	defer unlock()

	j, found, err := p.findJail(req.Instance)
	if err != nil {
		return provider.GenerationEvidence{}, err
	}

	// NO JAIL: ITS SUSPENSION FINISHED AND STOPPED BEFORE, or never began. Answered from the
	// record alone, whose source is this compute.
	if !found {
		return p.suspendedBefore(req.Generation, lease)
	}

	owner, err := ownerOf(j)
	if err != nil {
		return provider.GenerationEvidence{}, fmt.Errorf("firecracker: read which deployment owns %s: %w", j.dir(),
			err)
	}

	if owner != p.owner {
		return provider.GenerationEvidence{}, fmt.Errorf("firecracker: %w: %s belongs to deployment %s, not this one",
			provider.ErrSuspendAborted, req.Instance, bounded(owner))
	}

	res, err := resourcesOf(j)
	if err != nil {
		return provider.GenerationEvidence{}, err
	}

	if !res.workspacesOwn() {
		return provider.GenerationEvidence{}, fmt.Errorf("firecracker: %w: %w: %s", provider.ErrSuspendAborted,
			provider.ErrNotWorkspace, req.Instance)
	}

	workspace := res.Workspace.WorkspaceID

	// ASKED AGAIN: a suspension its jail records is finished when its record is durable, and
	// undone when it is not.
	if s := res.Suspend; s != nil {
		// BOUND TO THE STORE ITS ROOT WAS MADE IN (#2369), before anything of it is read, finished or undone:
		// what it snapshots, renames and removes is that cluster's. A store not held leaves it for its next ask.
		pinned, err := p.rootStoreHolds(ctx, req.Instance, res)
		if err != nil {
			return provider.GenerationEvidence{}, fmt.Errorf("firecracker: %w", err)
		}

		ctx = pinned

		if err := s.check(res); err != nil {
			return provider.GenerationEvidence{}, err
		}

		if s.Generation != req.Generation {
			return provider.GenerationEvidence{}, fmt.Errorf("firecracker: %s records a suspension as %s, so one "+
				"as %s is not begun beside it", req.Instance, s.Generation, req.Generation)
		}

		// JUDGED AS EVERY TEARDOWN JUDGES IT (releaseRoot): only where its record was written, and a
		// jail that says complete with no record is could-not-tell, never undone.
		var complete bool

		if s.Generations != p.generationsDir {
			err = fmt.Errorf("its record was written under %s, and this node keeps generations under %s",
				bounded(s.Generations), p.generationsDir)
		} else {
			complete, err = p.generationComplete(workspace, s.Generation, lease)
		}

		if err == nil && !complete && s.Phase == suspendComplete {
			err = errors.New("its jail says it is complete, and its record is not there")
		}

		if err != nil {
			return provider.GenerationEvidence{}, withEnded(fmt.Errorf("firecracker: whether %s's suspension %s is "+
				"complete could not be told: %w", req.Instance, s.Generation, err), s.Ended)
		}

		if complete {
			return p.finishSuspension(ctx, suspensions, j, res, workspace, s.Generation, lease)
		}

		// A VMM A REMOVAL HAS MARKED IS NEVER RESUMED: its removal is asked again and settles it.
		if recordedAt(j, savedPauseFile) || recordedAt(j, savedStopFile) {
			return provider.GenerationEvidence{}, withEnded(fmt.Errorf("firecracker: %s's suspension %s was never "+
				"recorded, and a removal has marked its VMM, so nothing is undone while the removal is asked again",
				req.Instance, s.Generation), s.Ended)
		}

		return provider.GenerationEvidence{}, p.abortSuspend(ctx, suspensions, j, res, workspace, s.Generation,
			errors.New("a suspension asked again before its record was written"))
	}

	// NOT OF A VMM PROVED ENDED (#1798): refused before anything is touched, saying its VMM ended, so
	// its workspace is recorded as needing recovery; asked of a suspension begun before, above, it is
	// that suspension's to settle. A VMM that cannot be read is suspended as before, and its own
	// checks decide.
	if _, ended, err := p.runState(ctx, j); err == nil && ended {
		return provider.GenerationEvidence{}, fmt.Errorf("firecracker: %w: %w: %s", provider.ErrSuspendAborted,
			provider.ErrSuspendVMMEnded, req.Instance)
	}

	// NOT ON A VMM A SUSPENSION MAY NOT RUN ON, whatever its node said (firecracker#6100).
	if err := p.SuspendReady(ctx); err != nil {
		return provider.GenerationEvidence{}, fmt.Errorf("firecracker: %w: %w", provider.ErrSuspendAborted, err)
	}

	// BOUND TO THE STORE ITS ROOT WAS MADE IN (#2369), before its admission finishes a woken resume's cleanup and
	// before anything of the suspension is touched: what either snapshots, renames and removes is that cluster's,
	// whatever the configuration does meanwhile. Asked after the checks that read this host alone, so a VMM proved
	// ended is said so however the cluster answers, and a store not held aborts this suspension, begun nowhere.
	pinned, err := p.rootStoreHolds(ctx, req.Instance, res)
	if err != nil {
		return provider.GenerationEvidence{}, fmt.Errorf("firecracker: %w: %w", provider.ErrSuspendAborted, err)
	}

	ctx = pinned

	shape, err := p.admitSuspend(ctx, j, &res, req.Instance)
	if err != nil {
		return provider.GenerationEvidence{}, err
	}

	// ITS ROOM HELD UNTIL ITS CAPTURE RETURNS, beside every other suspension's and resume's (#1687).
	release, err := p.reserveRoom(shape.Memory)
	if err != nil {
		return provider.GenerationEvidence{}, fmt.Errorf("%w: %w", provider.ErrSuspendAborted, err)
	}
	defer release()

	guest, err := p.jailKernelDigest(j)
	if err != nil {
		return provider.GenerationEvidence{}, err
	}

	// THE HOST DESCRIBED BEFORE THE GUEST IS TOUCHED, so one that cannot describe itself never
	// suspends one.
	host, err := p.hostCompatibility(guest)
	if err != nil {
		return provider.GenerationEvidence{}, err
	}

	if err := p.checkRunningVMM(ctx, j, res, host.VMM); err != nil {
		if errors.Is(err, errSnapshotIncompatible) {
			err = fmt.Errorf("%w: %w", provider.ErrSuspendAborted, err)
		}

		return provider.GenerationEvidence{}, err
	}

	// A GENERATION NEVER WRITTEN BEFORE: its directory holds nothing, since one spent, or reused,
	// would keep a record no capture of this suspension could replace, and freeze its guest for it.
	if err := p.generationUnused(workspace, req.Generation); err != nil {
		return provider.GenerationEvidence{}, err
	}

	// THE DIRECTORY BEFORE THE RECORD OF THE SUSPENSION, which a teardown reads it beside.
	if _, err := p.prepareGenerationDir(workspace, req.Generation); err != nil {
		return provider.GenerationEvidence{}, err
	}

	res.Suspend = &suspendRecord{Workspace: workspace, Generation: req.Generation, Phase: suspendBegun,
		Generations: p.generationsDir, Unasked: true}

	if err := p.writeResources(j, res); err != nil {
		err = fmt.Errorf("firecracker: record %s's suspension: %w", req.Instance, err)

		// ITS DIRECTORY GOES ONLY ON PROOF THE JAIL RECORDS NO SUSPENSION: a write that failed after
		// its rename recorded one, which a teardown reads beside the directory. Read as the claim's
		// own record, never an absent one taken for empty.
		if again, readErr := claimedResources(j, res); readErr != nil || again.Suspend != nil {
			return provider.GenerationEvidence{}, errors.Join(err, readErr)
		}

		// ABORTED ONLY ONCE NOTHING OF IT IS LEFT: a directory left is could-not-tell.
		if discardErr := p.discardGenerationFiles(workspace, req.Generation); discardErr != nil {
			return provider.GenerationEvidence{}, errors.Join(err, discardErr)
		}

		return provider.GenerationEvidence{}, fmt.Errorf("%w: %w", provider.ErrSuspendAborted, err)
	}

	crashAt(crashSuspendBegun)

	return p.capture514(ctx, suspensions, j, res, shape, host, workspace, req, lease)
}

// admitSuspend refuses, before the guest is touched, a jail no suspension of billet's may
// capture: a workspace's VMM not proved unique and released, whose barrier is older than
// the one that suspends, with no checkout, whose root is not where its record says, or a host
// without the scratch's tools. Its room is held after (reserveRoom).
// A woken resume's cleanup it finishes first is written into res, which its caller writes next, so
// the jail never records both a resume and the suspension after it (releaseRoot keeps such a root).
func (p *Provider) admitSuspend(ctx context.Context, j jail, res *resources, instance string) (guestShape, error) {
	switch {
	case !res.Unique.proved() || !res.Released:
		return guestShape{}, fmt.Errorf("firecracker: %w: %s is not yet released as a workspace",
			provider.ErrSuspendAborted, instance)
	case !guesthold.Suspends(res.Unique.Barrier):
		return guestShape{}, fmt.Errorf("firecracker: %w: %s's guest runs barrier revision %d, and one that "+
			"suspends is %d or later", provider.ErrSuspendAborted, instance, res.Unique.Barrier,
			guesthold.SuspendRevision)
	case res.Checkout == "" || res.CheckoutDevice == "" || !res.CheckoutMarked ||
		res.Checkout != workspaceVolumePrefix+res.Workspace.WorkspaceID:
		return guestShape{}, fmt.Errorf("firecracker: %w: %s has no checkout to keep", provider.ErrSuspendAborted,
			instance)
	case recordedAt(j, savedPauseFile) || recordedAt(j, savedStopFile):
		// A REMOVAL IS UNDER WAY, whose VMM no suspension's undo may resume.
		return guestShape{}, fmt.Errorf("firecracker: %w: %s is being removed", provider.ErrSuspendAborted, instance)
	case res.ForkView != "" || res.ForkViewDevice != "":
		// A VIEW IN SLOT 1 IS A DRIVE THE CAPTURE'S STATE WOULD NAME, which no resume gives back:
		// a fork's copy of its view ends before its workspace is suspended.
		return guestShape{}, fmt.Errorf("firecracker: %w: %s still holds the view it was forked from",
			provider.ErrSuspendAborted, instance)
	case res.ResumedFrom != nil && res.ResumedFrom.Woken:
		// A WOKEN RESUME'S CLEANUP, NOT YET DONE, IS FINISHED FIRST: its guest runs, and what kept its
		// suspension goes before this one is taken. One that fails is could-not-tell, asked again.
		suspensions, ok := p.disk.(WorkspaceSuspensions)
		if !ok {
			return guestShape{}, fmt.Errorf("firecracker: %s records a resume, and this node's root disk keeps no "+
				"suspension", instance)
		}

		if err := p.finishResumedLocked(ctx, j, res, suspensions); err != nil {
			return guestShape{}, fmt.Errorf("firecracker: finish %s's resume before it is suspended again: %w",
				instance, err)
		}

		return p.admitSuspend(ctx, j, res, instance)
	case res.ResumedFrom != nil:
		// A RESUME'S RECORD IS LET GO OF BEFORE ITS VMM IS SUSPENDED AGAIN (releaseRoot keeps a root
		// recording both).
		return guestShape{}, fmt.Errorf("firecracker: %w: %s still records the resume it was made by",
			provider.ErrSuspendAborted, instance)
	case j.execName != p.execName:
		return guestShape{}, fmt.Errorf("firecracker: %w: %s runs %s, and a resume here runs %s",
			provider.ErrSuspendAborted, instance, bounded(j.execName), p.execName)
	}

	if _, err := p.rootStoreHolds(ctx, instance, *res); err != nil {
		return guestShape{}, fmt.Errorf("%w: %w", provider.ErrSuspendAborted, err)
	}

	// ITS NETWORK ONE A RESUME CAN MAKE, before a capture its record would refuse.
	if _, err := res.Workspace.parse(); err != nil {
		return guestShape{}, fmt.Errorf("%w: %w", provider.ErrSuspendAborted, err)
	}

	shape, err := shapeOf(j)
	if err != nil {
		return guestShape{}, err
	}

	if shape.Image == "" || shape.Device == "" || shape.Memory <= 0 {
		return guestShape{}, fmt.Errorf("firecracker: %w: %s was launched before billet recorded what it booted",
			provider.ErrSuspendAborted, instance)
	}

	if err := p.ScratchReady(); err != nil {
		return guestShape{}, fmt.Errorf("%w: %w", provider.ErrSuspendAborted, err)
	}

	return shape, nil
}

// roomReserved is the room the suspensions and resumes a process carries now hold, in its scratch
// directory and its generations directory: each is admitted against what the filesystems have free
// less what the others hold, so two at once never together need more than there is (#1687). Held
// for a suspension's capture and a resume's start; once either returns, what it wrote is what
// statfs reads.
type roomReserved struct {
	mu              sync.Mutex
	scratch, sealed int64
}

// reserveRoom refuses a host without room for a guest of memory bytes' scratch and its sealed
// files beside what every other suspension in flight holds, together when they share a
// filesystem: the plaintext and its sealed copy both exist until the scratch is removed. It
// answers the release of what it holds, which its caller calls once the suspension returns.
func (p *Provider) reserveRoom(memory int64) (func(), error) {
	return p.reserve("a suspension", memory, scratchSize(memory), memory+maxCapturedState+scratchSlack)
}

// reserve holds scratch bytes in the scratch directory and sealed bytes in the generations
// directory for what, of a guest of memory bytes, beside what every other in flight holds.
func (p *Provider) reserve(what string, memory, scratch, sealed int64) (func(), error) {
	for _, dir := range []string{p.scratchDir, p.generationsDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("firecracker: make %s: %w", dir, err)
		}
	}

	r := &p.suspendRoom

	r.mu.Lock()
	defer r.mu.Unlock()

	scratchFree, scratchDev, err := p.freeBytes(p.scratchDir)
	if err != nil {
		return nil, err
	}

	sealedFree, sealedDev, err := p.freeBytes(p.generationsDir)
	if err != nil {
		return nil, err
	}

	// WHAT THE OTHERS HOLD IS NOT FREE, wherever it lands.
	held := func(free uint64, by int64) uint64 {
		if uint64(by) >= free {
			return 0
		}

		return free - uint64(by)
	}

	switch {
	case scratchDev == sealedDev && held(scratchFree, r.scratch+r.sealed) < uint64(scratch+sealed):
		return nil, fmt.Errorf("firecracker: %s has %d bytes free, %d of them held by suspensions and resumes in "+
			"flight, and %s of %d bytes of memory needs %d there for its scratch and its sealed files", p.scratchDir,
			scratchFree, r.scratch+r.sealed, what, memory, scratch+sealed)
	case scratchDev != sealedDev && (held(scratchFree, r.scratch) < uint64(scratch) ||
		held(sealedFree, r.sealed) < uint64(sealed)):
		return nil, fmt.Errorf("firecracker: %s of %d bytes of memory needs %d free in %s and %d in %s, and they have "+
			"%d and %d, of which suspensions and resumes in flight hold %d and %d", what, memory, scratch, p.scratchDir,
			sealed, p.generationsDir, scratchFree, sealedFree, r.scratch, r.sealed)
	}

	r.scratch, r.sealed = r.scratch+scratch, r.sealed+sealed

	var once sync.Once

	return func() {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()

			r.scratch, r.sealed = r.scratch-scratch, r.sealed-sealed
		})
	}, nil
}

// capture514 is a suspension's capture, its jail recording it begun: the guest's barrier, the
// pause, the disks' snapshots, the scratch, the VMM's capture onto it and the sealed files.
// Anything that fails before the record is undone.
func (p *Provider) capture514(ctx context.Context, suspensions WorkspaceSuspensions, j jail, res resources,
	shape guestShape, host compatibility, workspace string, req provider.SuspendRequest, lease string,
) (provider.GenerationEvidence, error) {
	// endedNow are the holders its guest ended, once it said so, carried into an abort whatever its
	// jail could record of them.
	var endedNow *homeHolders

	abort := func(cause error) (provider.GenerationEvidence, error) {
		current, err := claimedResources(j, res)
		if err != nil {
			return provider.GenerationEvidence{}, withEnded(errors.Join(cause, err), endedNow)
		}

		if endedNow != nil && current.Suspend != nil && current.Suspend.Ended == nil {
			current.Suspend.Ended = endedNow
		}

		return provider.GenerationEvidence{}, p.abortSuspend(ctx, suspensions, j, current, workspace,
			req.Generation, cause)
	}

	// THE GUEST SETTLES ITS HOME AND FREEZES ITSELF, and answers suspended or refuses; a refusal
	// is undone like every other step.
	// ITS BARRIER RECORDED ASKED ONCE ITS GUEST'S SERVICE IS REACHED, before a byte of the request is
	// written (#1687): one never reached holds nothing an undo should ask it to let go of.
	report, err := p.askBarrier(ctx, j, res, func(stream io.ReadWriter) (guestcheckout.Report, error) {
		res.Suspend.Unasked = false

		if err := p.writeResources(j, res); err != nil {
			return guestcheckout.Report{}, fmt.Errorf("record its barrier asked: %w", err)
		}

		// WHAT A REFUSAL ENDED, ASKED OF A GUEST THAT SAYS IT (#1685): an older one refuses the request whole.
		return guestcheckout.Suspend(stream, req.Generation, req.EndHolders, guesthold.SaysEnded(res.Unique.Barrier))
	}, guestcheckout.SuspendBound)
	if err != nil {
		return abort(fmt.Errorf("the guest's barrier was not asked: %w", err))
	}

	if report.State != guestcheckout.Suspended {
		// THE GUEST'S WORD IS NEVER QUOTED: its state from the closed set, and how many hold the
		// home, the holders it named carried apart (#514 (d)).
		cause := fmt.Errorf("the guest answered %s, with %d processes holding its owner's home",
			guestStateWord(report.State), len(report.Holders)+report.HoldersMore)
		if held := holdersOf(report); !held.Empty() {
			cause = fmt.Errorf("%w: %w", cause, &provider.HoldersRefused{Holders: held})
		}

		// AN AGENT THAT DID NOT END IN TIME IS SAID SO (#1682), from the guest's closed set: the
		// plane asks such a suspension again, once, a little later.
		if report.State == guestcheckout.Unsettled && report.Why == guestcheckout.WhyAgent {
			cause = fmt.Errorf("%w: %w", cause, provider.ErrSuspendAgentBusy)
		}

		// AND WHAT IT ENDED BEFORE IT WAS REFUSED (#1685), carried up as a suspension's ended holders are,
		// and recorded as theirs are before anything else is done, since they are gone whatever the
		// suspension became: an undo this process does not finish leaves them for the next ask.
		if ended := endedOf(report); req.EndHolders && !ended.Empty() {
			endedNow = &ended
			res.Suspend.Ended = &ended

			if err := p.writeResources(j, res); err != nil {
				return abort(errors.Join(cause, fmt.Errorf("record the holders its guest ended: %w", err)))
			}

			if err := p.writeGenerationEnded(workspace, req.Generation, ended); err != nil {
				return abort(errors.Join(cause, fmt.Errorf("keep the holders its guest ended: %w", err)))
			}
		}

		return abort(cause)
	}

	// THE HOLDERS IT ENDED ARE RECORDED BEFORE ITS VMM IS PAUSED (#514 (d)): gone whatever becomes of
	// the suspension, so an abort answers them as the record would. Only a suspension that asked
	// ends any: holders a guest names otherwise are none it ended.
	if ended := holdersOf(report); req.EndHolders && !ended.Empty() {
		endedNow = &ended
		res.Suspend.Ended = &ended

		if err := p.writeResources(j, res); err != nil {
			return abort(fmt.Errorf("record the holders its guest ended: %w", err))
		}

		if err := p.writeGenerationEnded(workspace, req.Generation, ended); err != nil {
			return abort(fmt.Errorf("keep the holders its guest ended: %w", err))
		}
	}

	crashAt(crashSuspendBarrier)

	api := p.apiAs(j.socket(), res.UID)

	// UNCANCELLED, as pauseHeld asks it: a pause whose answer was lost may still land, after an
	// undo that read the VMM running.
	if err := api.patch(context.WithoutCancel(ctx), "/vm", map[string]string{"state": statePaused}); err != nil {
		// A REFUSAL WAS HANDLED, so it cannot land after the undo, which resumes a VMM it did pause;
		// any other failure may land after it.
		if !errors.Is(err, errVMMRefused) {
			err = fmt.Errorf("%w: %w", errPauseMayLand, err)
		}

		return abort(fmt.Errorf("pause the VMM: %w", err))
	}

	// EVERY WRITE THE MEMORY REMEMBERS IS IN THE CLUSTER BEFORE ITS SNAPSHOTS: an unflushed write
	// leaves the snapshot's diff clean (measured on Ceph 20.2.0, 2026-12-06).
	if err := p.flushStrict(ctx, shape.Device); err != nil {
		return abort(fmt.Errorf("write back the root disk: %w", err))
	}

	if err := p.flushStrict(ctx, res.CheckoutDevice); err != nil {
		return abort(fmt.Errorf("write back the checkout: %w", err))
	}

	res.Suspend.Phase = suspendCaptured

	if err := p.writeResources(j, res); err != nil {
		return abort(fmt.Errorf("record the suspension's snapshots: %w", err))
	}

	if err := suspensions.SnapshotSuspension(ctx, req.Instance, p.owner, workspace, req.Generation); err != nil {
		return abort(fmt.Errorf("snapshot the root disk: %w", err))
	}

	if err := suspensions.SnapshotVolumeGeneration(ctx, res.Checkout, p.owner, req.Generation); err != nil {
		return abort(fmt.Errorf("snapshot the checkout: %w", err))
	}

	crashAt(crashSuspendSnapshots)

	pid, err := p.vmmProcess(j)
	if err != nil || pid <= 0 {
		return abort(fmt.Errorf("find the VMM's process: %w", errors.Join(err, errNoVMMProcess(pid))))
	}

	if err := p.mountScratchForCapture(ctx, j, &res, pid, shape.Memory); err != nil {
		return abort(err)
	}

	crashAt(crashSuspendScratch)

	files := snapshotFiles{
		State:  "/" + filepath.Join(scratchMount, suspendStateFile),
		Memory: "/" + filepath.Join(scratchMount, suspendMemoryFile),
	}

	if err := api.withTimeout(snapshotTimeout).put(ctx, "/snapshot/create", map[string]string{
		"snapshot_type": "Full", "snapshot_path": files.State, "mem_file_path": files.Memory,
	}); err != nil {
		return abort(fmt.Errorf("capture the guest onto its scratch: %w", err))
	}

	crashAt(crashSuspendCaptured)

	host.Deployment, host.Builder = p.owner, lease
	host.VCPUs, host.Memory, host.Image = shape.VCPUs, shape.Memory, shape.Image

	// THE DRIVES ITS STATE NAMES: a fork's VMM has every cache slot its golden declared, which a
	// resume's jail must hold again by the same paths.
	host.DriveSlots = provider.MaxVolumes

	if host.StateDigest, host.MemoryDigest, err = p.sealCapture(ctx, res, pid, vmmIdentityOf(j), workspace, req.Generation,
		shape.Memory, req.Sealer); err != nil {
		return abort(err)
	}

	host.Fingerprint = host.fingerprint()

	crashAt(crashSuspendSealed)

	names := generationNames(lease, workspace, req.Generation)
	rec := generationRecord{
		Format: generationRecordFormat, Deployment: p.owner, Workspace: workspace, Generation: req.Generation,
		Source: lease, Host: host, RootSnap: names.rootSnap, Suspended: names.suspended, Volume: names.volume,
		VolumeSnap: names.volumeSnap, RootStore: res.RootStore, RestoredFrom: shape.RestoredFrom,
		Network: *res.Workspace, Unique: res.Unique, MountedHome: res.MountedHome,
	}

	// THE POINT OF NO RETURN: a record durable is a suspension complete, whatever the jail says.
	digest, err := p.writeGenerationRecord(rec)
	if err != nil {
		// A RECORD WHOSE WRITE FAILED MAY BE IN PLACE (linked, and its directory's sync failed):
		// judged again, finished if it is, undone only on proof it is not, and could-not-tell
		// otherwise, nothing touched.
		switch complete, judgeErr := p.generationComplete(workspace, req.Generation, lease); {
		case judgeErr != nil:
			return provider.GenerationEvidence{}, fmt.Errorf("firecracker: whether %s's record of %s was written "+
				"could not be told, so nothing is undone: %w", req.Instance, req.Generation,
				errors.Join(err, judgeErr))
		case complete:
			return p.finishSuspension(ctx, suspensions, j, res, workspace, req.Generation, lease)
		default:
			return abort(fmt.Errorf("record the generation: %w", err))
		}
	}

	crashAt(crashSuspendRecorded)

	return p.finishSuspension(ctx, suspensions, j, res, workspace, req.Generation, lease, digest)
}

// finishSuspension finishes a suspension whose record is durable: its jail's phase, then its
// root's rename, each asked again until made. It answers the record's evidence. digest is the
// record's, when its caller just wrote it, or read again.
func (p *Provider) finishSuspension(ctx context.Context, suspensions WorkspaceSuspensions, j jail, res resources,
	workspace, generation, lease string, digest ...string,
) (provider.GenerationEvidence, error) {
	raw, rec, found, err := p.readGenerationRecord(workspace, generation)
	switch {
	case err != nil:
		return provider.GenerationEvidence{}, err
	case !found || rec.Source != lease:
		return provider.GenerationEvidence{}, fmt.Errorf("firecracker: generation %s's record is not %s's", generation,
			j.id)
	case len(digest) > 0 && digest[0] != recordDigestOf(raw):
		return provider.GenerationEvidence{}, fmt.Errorf("firecracker: generation %s's record is not the one written",
			generation)
	}

	if res.Suspend.Phase != suspendComplete {
		res.Suspend.Phase = suspendComplete

		if err := p.writeResources(j, res); err != nil {
			return provider.GenerationEvidence{}, fmt.Errorf("firecracker: record %s's suspension complete: %w", j.id,
				err)
		}
	}

	crashAt(crashSuspendComplete)

	if err := suspensions.RenameSuspension(ctx, j.id, p.owner, generation); err != nil {
		return provider.GenerationEvidence{}, fmt.Errorf("firecracker: finish %s's suspension %s: %w", j.id,
			generation, err)
	}

	crashAt(crashSuspendRenamed)

	// WHAT ITS JAIL RECORDED IT ENDED FIRST, the file beside its record otherwise.
	ev := rec.evidence(recordDigestOf(raw))
	if ev.Ended = p.generationEnded(workspace, generation); res.Suspend != nil && res.Suspend.Ended != nil {
		ev.Ended = res.Suspend.Ended
	}

	return ev, nil
}

// suspendedBefore answers a suspend of a compute whose jail is gone: the generation's record,
// when one is durable and its source is that compute, is the suspension finished and stopped.
func (p *Provider) suspendedBefore(generation, lease string) (provider.GenerationEvidence, error) {
	// EVERY WORKSPACE'S DIRECTORY ASKED FOR THE GENERATION, never by a pattern a state directory's
	// own name could make.
	entries, err := os.ReadDir(p.generationsDir)
	if err != nil {
		return provider.GenerationEvidence{}, fmt.Errorf("firecracker: %s has no jail, and the generations "+
			"could not be read: %w", provider.InstanceName(lease), err)
	}

	var holders []string

	for _, e := range entries {
		// A FILE THERE HOLDS NO GENERATION: only a workspace's directory does.
		if !e.IsDir() {
			continue
		}

		_, err := os.Lstat(filepath.Join(p.generationsDir, e.Name(), generation))

		switch {
		case err == nil:
			holders = append(holders, e.Name())
		case !errors.Is(err, os.ErrNotExist):
			return provider.GenerationEvidence{}, fmt.Errorf("firecracker: %s has no jail, and whether workspace %s "+
				"holds generation %s could not be told: %w", provider.InstanceName(lease), e.Name(), generation, err)
		}
	}

	if len(holders) != 1 {
		return provider.GenerationEvidence{}, fmt.Errorf("firecracker: %s has no jail and generation %s no one "+
			"record to answer from (%d)", provider.InstanceName(lease), generation, len(holders))
	}

	workspace := holders[0]

	raw, rec, found, err := p.readGenerationRecord(workspace, generation)
	if err != nil || !found || rec.Source != lease {
		return provider.GenerationEvidence{}, fmt.Errorf("firecracker: %s has no jail, and generation %s's record "+
			"is not its: %w", provider.InstanceName(lease), generation, errors.Join(err, errors.New("not its")))
	}

	ev := rec.evidence(recordDigestOf(raw))
	ev.Ended = p.generationEnded(workspace, generation)

	return ev, nil
}

// mountScratchForCapture makes the scratch, its names recorded first, and mounts it by
// descriptor inside the VMM's mount namespace at scratchMount, its root given to the VMM's
// account, proved there as the VMM sees it.
func (p *Provider) mountScratchForCapture(ctx context.Context, j jail, res *resources, pid int, memory int64) error {
	s, err := p.scratchFor(j.id)
	if err != nil {
		return err
	}

	s = s.withIdentityOf(res.Scratch)
	res.Scratch = &s

	if err := p.writeResources(j, *res); err != nil {
		return fmt.Errorf("record the scratch: %w", err)
	}

	if err := p.makeScratch(ctx, s, scratchSize(memory), func(made scratchRecord) error {
		s, res.Scratch = made, &made

		return p.writeResources(j, *res)
	}); err != nil {
		return err
	}

	if err := os.Mkdir(filepath.Join(j.root(), scratchMount), 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("make the scratch's mount point in the jail: %w", err)
	}

	is := vmmIdentityOf(j)

	if err := p.mountInVMM(pid, is, p.scratchDevice(s), "/"+scratchMount, res.UID, res.GID); err != nil {
		return fmt.Errorf("mount the scratch inside the VMM's namespace: %w", err)
	}

	root, done, err := p.vmmRoot(pid, is)
	if err != nil {
		return fmt.Errorf("open the VMM's view of its chroot: %w", err)
	}
	defer done()

	// PROVED THE SCRATCH, as the VMM sees it, before it writes there: anything else under that name
	// would take the guest's memory in the clear.
	return p.scratchMounted(root, "/"+scratchMount, p.scratchDevice(s))
}

// sealCapture reads the VMM's capture through its own view of its chroot, each file proved
// one its account wrote and no larger than the guest holds, and seals it through sealer into
// the generation's directory, each sealed file written whole and durably. It answers the
// digests of the sealed files as written.
func (p *Provider) sealCapture(ctx context.Context, res resources, pid int, is vmmIdentity, workspace,
	generation string, memory int64, sealer provider.GenerationSealer,
) (string, string, error) {
	dir, err := p.generationDir(workspace, generation)
	if err != nil {
		return "", "", err
	}

	// STILL THE SCRATCH, as the VMM sees it, before anything is read from there.
	if res.Scratch == nil {
		return "", "", errors.New("the jail records no scratch to read the capture from")
	}

	view, done, err := p.vmmRoot(pid, is)
	if err != nil {
		return "", "", fmt.Errorf("open the VMM's view of its chroot: %w", err)
	}
	defer done()

	if err := p.scratchMounted(view, "/"+scratchMount, p.scratchDevice(*res.Scratch)); err != nil {
		return "", "", err
	}

	root, err := unix.Open(filepath.Join(view, scratchMount),
		unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", "", fmt.Errorf("open the scratch through the VMM's view: %w", err)
	}
	defer unix.Close(root)

	digests := make([]string, 2)

	for i, f := range []struct {
		from, field, to string
		limit           int64
	}{
		{suspendStateFile, provider.GenerationState, generationStateFile, maxCapturedState},
		{suspendMemoryFile, provider.GenerationMemory, generationMemoryFile, memory},
	} {
		digest, err := p.sealFile(ctx, root, dir, f.from, f.to, f.field, generation, f.limit, res, sealer)
		if err != nil {
			return "", "", err
		}

		digests[i] = digest
	}

	if err := (durablefile.Installer{}).SyncDirectory(dir); err != nil {
		return "", "", fmt.Errorf("make the sealed files durable: %w", err)
	}

	return digests[0], digests[1], nil
}

// sealFile seals one captured file into dir as name, through a temporary name it renames only
// once the sealed stream is closed and synced, and answers the digest of the sealed bytes.
func (p *Provider) sealFile(ctx context.Context, root int, dir, from, name, field, generation string, limit int64,
	res resources, sealer provider.GenerationSealer,
) (string, error) {
	fd, err := unix.Openat(root, from, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("open the captured %s: %w", from, err)
	}

	src := os.NewFile(uintptr(fd), from)
	defer src.Close()

	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil {
		return "", fmt.Errorf("read the captured %s: %w", from, err)
	}

	if before.Mode&unix.S_IFMT != unix.S_IFREG || !p.jailWrote(before, res) || before.Size > limit ||
		before.Size == 0 {
		return "", fmt.Errorf("the captured %s is not a file of 1 to %d bytes its VMM wrote", from, limit)
	}

	tmp := filepath.Join(dir, "."+name+".partial")
	_ = os.Remove(tmp)

	dst, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("make %s: %w", tmp, err)
	}

	done := false
	defer func() {
		_ = dst.Close()

		if !done {
			_ = os.Remove(tmp)
		}
	}()

	hash := sha256.New()

	w, err := sealer.Seal(generation, field, io.MultiWriter(dst, hash))
	if err != nil {
		return "", fmt.Errorf("seal the captured %s: %w", from, err)
	}

	var copied int64

	for copied < before.Size {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("sealing the captured %s was canceled: %w", from, err)
		}

		n, err := io.CopyN(w, src, min(copyChunk, before.Size-copied))
		copied += n

		if err != nil {
			return "", fmt.Errorf("seal the captured %s: %w", from, err)
		}
	}

	if err := w.Close(); err != nil {
		return "", fmt.Errorf("end the sealed %s: %w", from, err)
	}

	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || identityOf(from, &after) != identityOf(from, &before) {
		return "", fmt.Errorf("the captured %s changed while it was sealed: %w", from, err)
	}

	if err := p.syncFile(dst); err != nil {
		return "", fmt.Errorf("sync the sealed %s: %w", from, err)
	}

	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return "", fmt.Errorf("install the sealed %s: %w", from, err)
	}

	done = true

	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}

// abortSuspend undoes a suspension whose record was never written (#514), in the order its
// records require: the scratch unmounted inside the VMM and removed, the sealed files removed
// (their directory kept while the jail records the suspension), the disks' snapshots removed,
// the VMM resumed, the guest asked to let go of its barrier, and only then the jail's record
// cleared and the generation's directory removed. It answers ErrSuspendAborted, wrapping
// cause, only once every step is proved; anything else is could-not-tell. Of a VMM proved
// ended (#1800) nothing is asked of the VMM or its guest, and the abort says its VMM ended.
func (p *Provider) abortSuspend(ctx context.Context, suspensions WorkspaceSuspensions, j jail, res resources,
	workspace, generation string, cause error,
) error {
	// THE HOLDERS IT ENDED GO WITH EVERY ANSWER (#514 (d)): they are gone whatever this undo proves.
	var ended *homeHolders
	if res.Suspend != nil {
		ended = res.Suspend.Ended
	}

	err := p.undoSuspend(ctx, suspensions, j, res, workspace, generation, cause)

	return withEnded(err, ended)
}

// withEnded is err carrying the holders a suspension ended (provider.HoldersEnded), err alone for none.
func withEnded(err error, ended *homeHolders) error {
	if err == nil || ended == nil || ended.Empty() {
		return err
	}

	return errors.Join(err, &provider.HoldersEnded{Holders: *ended})
}

// undoSuspend is abortSuspend's undo.
func (p *Provider) undoSuspend(ctx context.Context, suspensions WorkspaceSuspensions, j jail, res resources,
	workspace, generation string, cause error,
) error {
	// ON A CONTEXT OF ITS OWN, bounded: the usual reason a suspend fails is its caller's
	// context ending, and an undo asked on that would undo nothing.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), guestcheckout.SuspendBound+p.bootWait)
	defer cancel()

	// NOTHING IS UNDONE OF A GENERATION WHOSE RECORD MAY BE IN PLACE: only on proof it is not.
	lease, _ := provider.LeaseOf(j.id)

	if complete, err := p.generationComplete(workspace, generation, lease); err != nil || complete {
		return fmt.Errorf("firecracker: %s's suspension %s failed (%w), and whether its record is in place could "+
			"not be told no, so nothing is undone: %w", j.id, generation, cause,
			errors.Join(err, errRecordInPlace(complete)))
	}

	var undo []error

	// A VMM PROVED ENDED (#1800), by its own process as every teardown proves it, has no pause to
	// resume and no guest to let go, and nothing to unmount in: its storage alone is undone, and
	// the abort says its VMM ended, so its workspace needs recovery rather than a suspension asked
	// of a socket nothing answers for ever. Its scratch is removed only once nothing holds its
	// mapping, which the kernel refuses otherwise, so a namespace still pinned is could-not-tell.
	// One that cannot be told is undone as a VMM that runs, and its own steps decide.
	_, ended, endedErr := p.runState(ctx, j)
	ended = endedErr == nil && ended

	var pid int

	var pidErr error

	if !ended {
		pid, pidErr = p.vmmProcess(j)
	}

	if res.Scratch != nil {
		if err := res.Scratch.check(j.id); err != nil {
			undo = append(undo, err)
		} else {
			// A VMM WHOSE PROCESS CANNOT BE TOLD keeps its scratch: its mount is not proved gone.
			if pidErr != nil {
				undo = append(undo, fmt.Errorf("find the VMM to unmount its scratch: %w", pidErr))
			}

			if !ended && pidErr == nil && pid > 0 {
				if err := p.unmountInVMM(pid, vmmIdentityOf(j), "/"+scratchMount); err != nil {
					undo = append(undo, fmt.Errorf("unmount the scratch inside the VMM: %w", err))
				}
			}

			if len(undo) == 0 {
				if err := p.removeScratch(ctx, *res.Scratch); err != nil {
					undo = append(undo, err)
				} else {
					res.Scratch = nil
				}
			}
		}
	}

	// THE MOUNT POINT ONLY ONCE NOTHING IS MOUNTED THERE: a directory that is a mount's root in the
	// VMM's namespace is detached by its removal here, lazily, which no undo of billet's does.
	if res.Scratch == nil {
		if err := os.Remove(filepath.Join(j.root(), scratchMount)); err != nil && !errors.Is(err, os.ErrNotExist) {
			undo = append(undo, fmt.Errorf("remove the scratch's mount point: %w", err))
		}
	}

	if err := p.removeSealedFiles(workspace, generation); err != nil {
		undo = append(undo, err)
	}

	if err := suspensions.UnsnapshotSuspension(ctx, j.id, p.owner, generation); err != nil {
		undo = append(undo, fmt.Errorf("remove the root disk's snapshot: %w", err))
	}

	if err := suspensions.RemoveVolumeGeneration(ctx, workspaceVolumePrefix+workspace, p.owner,
		generation); err != nil {
		undo = append(undo, fmt.Errorf("remove the checkout's snapshot: %w", err))
	}

	// ONLY ONCE ITS STORAGE IS PROVED UNDONE: a crash here tests the boundary between that and its
	// VMM's resume, never one with a snapshot left.
	if len(undo) == 0 {
		crashAt(crashUndoInvalidated)
	}

	// THE GUEST RUNS AGAIN BEFORE IT IS ASKED TO LET GO: a paused one answers nothing. Resumed only
	// once it answers paused, as this jail's, and proved running after.
	// LET GO OF ONCE ITS VMM RUNS, whatever its storage answered: a guest kept frozen for a store's
	// trouble serves no undo. Nothing is answered aborted until everything is.
	var resumeErr error
	if !ended {
		resumeErr = p.resumeProved(ctx, j, p.apiAs(j.socket(), res.UID))
	}

	switch {
	case resumeErr != nil:
		undo = append(undo, resumeErr)
	case !ended && len(undo) == 0:
		// ITS STORAGE UNDONE AND ITS VMM PROVED RUNNING, before its guest is asked to let go; never
		// one proved ended, or one whose storage was left.
		crashAt(crashUndoResumed)
	}

	// A BARRIER NEVER ASKED IS NEVER LET GO OF (#1687): its guest holds none, and a service not
	// listening yet would keep the undo could-not-tell until it did.
	asked := res.Suspend == nil || !res.Suspend.Unasked

	if !ended && resumeErr == nil && asked {
		report, err := p.askBarrier(ctx, j, res, func(stream io.ReadWriter) (guestcheckout.Report, error) {
			return guestcheckout.Unsuspend(stream, generation, time.Now())
		}, guestcheckout.WakeBound)

		switch {
		case err != nil:
			undo = append(undo, fmt.Errorf("ask the guest to let go of its barrier: %w", err))
		case report.State != guestcheckout.Woken:
			undo = append(undo, fmt.Errorf("the guest answered %s to its release", guestStateWord(report.State)))
		}
	}

	if len(undo) > 0 {
		// WHAT WAS UNDONE IS RECORDED, so the undo asked again begins where this one stopped.
		if err := p.writeResources(j, res); err != nil {
			undo = append(undo, fmt.Errorf("record what was undone: %w", err))
		}

		return fmt.Errorf("firecracker: %s's suspension %s failed (%w), and its undo could not be proved: %w", j.id,
			generation, cause, errors.Join(undo...))
	}

	// A PAUSE WHOSE ANSWER WAS LOST MAY LAND AFTER THIS UNDO: the suspension stays recorded, its
	// intent, so the next ask undoes it again and resumes a pause that landed. Never on a VMM
	// proved ended, which lands nothing.
	if !ended && errors.Is(cause, errPauseMayLand) {
		if err := p.writeResources(j, res); err != nil {
			return fmt.Errorf("firecracker: %s's suspension %s was undone, and what was undone is not recorded: %w",
				j.id, generation, errors.Join(cause, err))
		}

		return fmt.Errorf("firecracker: %s's suspension %s was undone, and its pause may yet land, so it is undone "+
			"again by the next ask: %w", j.id, generation, cause)
	}

	res.Suspend = nil

	if err := p.writeResources(j, res); err != nil {
		return fmt.Errorf("firecracker: %s's suspension %s was undone, and its jail still records it: %w", j.id,
			generation, err)
	}

	// ABORTED ONLY ONCE NOTHING OF IT IS LEFT; a directory left is could-not-tell. One left holding the
	// holders its guest ended (ended.json) refuses the same generation asked again as one written
	// before, and that refusal is an abort: the holders were answered with this error already.
	if err := p.discardGenerationFiles(workspace, generation); err != nil {
		return fmt.Errorf("firecracker: %s's suspension %s was undone, and its generation's directory is left: %w",
			j.id, generation, err)
	}

	if ended {
		return fmt.Errorf("firecracker: %w: %w: %s's suspension %s: %w", provider.ErrSuspendAborted,
			provider.ErrSuspendVMMEnded, j.id, generation, cause)
	}

	return fmt.Errorf("firecracker: %w: %s's suspension %s: %w", provider.ErrSuspendAborted, j.id, generation, cause)
}

// askBarrier dials the guest's checkout service and asks it one barrier request within bound.
func (p *Provider) askBarrier(ctx context.Context, j jail, res resources,
	ask func(io.ReadWriter) (guestcheckout.Report, error), bound time.Duration,
) (guestcheckout.Report, error) {
	ctx, cancel := context.WithTimeout(ctx, bound+answerSlack)
	defer cancel()

	stream, err := p.dialCheckout(ctx, j, res)
	if err != nil {
		return guestcheckout.Report{}, err
	}
	defer stream.Close()

	if d, ok := ctx.Deadline(); ok {
		if dl, ok := stream.(deadliner); ok {
			if err := dl.SetDeadline(d); err != nil {
				return guestcheckout.Report{}, fmt.Errorf("bound the guest's answer: %w", err)
			}
		}
	}

	return ask(stream)
}

// answerSlack is what a barrier's answer is given beyond the guest's own bound to reach the
// node.
const answerSlack = 5 * time.Second

// guestStateWord is a guest's state as a word of the closed set, or "an answer billet does not
// read", so nothing the guest wrote is quoted.
func guestStateWord(s guestcheckout.State) string {
	switch s {
	case guestcheckout.Suspended, guestcheckout.Woken, guestcheckout.Unread, guestcheckout.Unsettled:
		return string(s)
	default:
		return "an answer billet does not read"
	}
}

// resumeProved leaves j's VMM running: one that answers running is left so, one that answers
// paused is resumed and proved running after, and any other answer, or one from another VMM, is
// an error. Uncancelled: a resume asked is carried out whatever its caller does.
func (p *Provider) resumeProved(ctx context.Context, j jail, api *vmmAPI) error {
	ctx = context.WithoutCancel(ctx)

	before, err := api.info(ctx)

	switch {
	case err != nil:
		return fmt.Errorf("the VMM did not say its state: %w", err)
	case before.ID != j.id:
		return fmt.Errorf("the vmm answering for %s calls itself %s", j.id, bounded(before.ID))
	case before.State == stateRunning:
		return nil
	case before.State != statePaused:
		return fmt.Errorf("the VMM answers the state %s, and only a paused one is resumed", bounded(before.State))
	}

	if err := api.patch(ctx, "/vm", map[string]string{"state": stateResumed}); err != nil {
		return fmt.Errorf("resume the VMM: %w", err)
	}

	switch after, err := api.info(ctx); {
	case err != nil:
		return fmt.Errorf("the VMM did not say whether it runs again: %w", err)
	case after.ID != j.id || after.State != stateRunning:
		return fmt.Errorf("the VMM reports %s in state %s, not running again", bounded(after.ID), bounded(after.State))
	}

	return nil
}

// generationUnused refuses a generation whose directory holds anything, or cannot be read: a
// suspension writes a generation once.
func (p *Provider) generationUnused(workspace, generation string) error {
	dir, err := p.generationDir(workspace, generation)
	if err != nil {
		return err
	}

	entries, err := os.ReadDir(dir)

	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("firecracker: whether generation %s was written before could not be told: %w", generation,
			err)
	}

	// A SEAL'S TEMPORARY IS NO WRITE: a seal that died leaves one, which the next seal replaces.
	for _, e := range entries {
		if e.Name() != "."+generationStateFile+".partial" && e.Name() != "."+generationMemoryFile+".partial" {
			return fmt.Errorf("firecracker: %w: generation %s was written before, and a generation is written once",
				provider.ErrSuspendAborted, generation)
		}
	}

	return nil
}

// recordedAt reports whether j's directory holds name, an error being taken as one there: a
// suspension refuses rather than resume a VMM a removal may be holding.
func recordedAt(j jail, name string) bool {
	_, err := os.Lstat(filepath.Join(j.dir(), name))

	return !errors.Is(err, os.ErrNotExist)
}

// errPauseMayLand is a pause whose answer was lost, which may land after the undo that follows.
var errPauseMayLand = errors.New("the pause's answer was lost, and it may yet land")

// errRecordInPlace is a generation's record found in place, which no undo touches.
func errRecordInPlace(complete bool) error {
	if !complete {
		return nil
	}

	return errors.New("its record is in place")
}

// errNoVMMProcess is a VMM whose process could not be found.
func errNoVMMProcess(pid int) error {
	if pid > 0 {
		return nil
	}

	return errors.New("no VMM process is running")
}
