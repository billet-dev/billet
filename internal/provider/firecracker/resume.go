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
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/guestcheckout"
	"github.com/billet-dev/billet/internal/provider"
)

// The files a resume loads its generation from, inside its scratch's mount in the jail (#514).
const (
	resumeStateFile  = "state"
	resumeMemoryFile = "memory"
)

// resumeSource is a resume's generation (#514), read and proved before anything is claimed:
// its record and the digest it was answered under, the kernel its guest booted, what the
// guest's network was, the sealer its files open under, and what the resume delivers once the
// VMM runs, which never reaches its metadata.
type resumeSource struct {
	rec        generationRecord
	kernel     string
	golden     compatibility
	sealer     provider.GenerationSealer
	deliveries provider.WorkspaceDeliveries
}

// errResumedRanEnded is a resume whose guest may have run its owner's work (its wake asked, or it
// recorded released) and whose VMM is not executing: could-not-tell, its VMM left for its
// workspace's destroy, never answered as one that started nothing.
var errResumedRanEnded = errors.New("the resumed guest may have run, and its VMM is not executing")

// errResumeEnded is a resume whose VMM was found not executing before its guest was asked to
// wake, and was torn down, its root disk given back to its suspension: nothing of it ran, and its
// generation, claimed, never runs again.
var errResumeEnded = errors.New("the resume's VMM was not executing before its guest was woken, and was " +
	"torn down, its disk given back to its suspension")

// ResumeWorkspace runs the generation want names in a new VMM for spec (#514), opened through
// sealer: every proof that can refuse it is asked before its generation is claimed, a claim is
// never undone, and a generation whose resume ever began to load never runs again.
//
// A RESUME IS ITS SOURCE'S OWN GUEST: never a fork's barrier again, its uniqueness carried
// from its record; its root disk is its suspension's, renamed back, its checkout the volume it
// held, in slot 0 before its VMM starts, its memory and state decrypted into a scratch of its
// own, and its guest, held at its barrier, given its home and woken only once its VMM runs.
func (p *Provider) ResumeWorkspace(
	ctx context.Context, spec provider.Spec, want provider.GenerationEvidence, sealer provider.GenerationSealer,
) (*Instance, error) {
	switch {
	case sealer == nil:
		return nil, fmt.Errorf("firecracker: a resume of %s is given no sealer to open its generation with",
			spec.Name)
	case spec.Workspace == nil || spec.Browser != nil || spec.Workload != provider.WorkloadWorkspace:
		return nil, fmt.Errorf("firecracker: %s is not a workspace's VMM, and only a workspace resumes", spec.Name)
	case spec.Disk > 0 || len(spec.Volumes) != 0:
		return nil, fmt.Errorf("firecracker: %s asks for a root of its own size or cache volumes, and a resume "+
			"keeps the disks its suspension held", spec.Name)
	}

	if missing := want.Missing(); missing != "" {
		return nil, fmt.Errorf("firecracker: %w: no %s", provider.ErrGenerationNotExpected, missing)
	}

	// CARRIED BY THIS CALL until it returns: a release check meanwhile ends no resume of it.
	p.resuming.Store(spec.Name, struct{}{})
	defer p.resuming.Delete(spec.Name)

	suspensions, ok := p.disk.(WorkspaceSuspensions)
	if !ok {
		return nil, fmt.Errorf("firecracker: %s's resume is on a root disk that keeps no suspension", spec.Name)
	}

	// THE SAME INSTANCE, FOUND, IS FINISHED OR UNWOUND, NEVER STARTED TWICE; another's claim, or
	// one that began to load with no VMM left, is refused for good. Judged by its record and its
	// claim alone: a generation whose guest woke has let go of its sealed files.
	// BOUND TO THE STORE ITS SUSPENSION WAS MADE IN (#2397), as its record is read, before anything of the store is
	// (resumeSourceFor): the rest of it runs under that binding.
	src, ctx, err := p.resumeSourceFor(ctx, spec, want, sealer, false)
	if err != nil {
		return nil, err
	}

	inst, found, err := p.Find(ctx, spec.Name)
	if err != nil {
		return nil, fmt.Errorf("firecracker: %w: %w", provider.ErrWorkspaceNotReady, err)
	}

	claim, claimed, err := p.readGenerationClaim(want.Workspace, want.Generation)
	if err != nil {
		return nil, fmt.Errorf("firecracker: %w: %w", provider.ErrWorkspaceNotReady, err)
	}

	switch {
	case claimed && claim.Instance != spec.Name:
		return nil, fmt.Errorf("firecracker: generation %s is claimed by %s, and runs at most once",
			want.Generation, claim.Instance)
	case found:
		return p.resumeFound(ctx, spec, src, inst)
	case claimed && claim.Phase != claimClaimed:
		return nil, fmt.Errorf("firecracker: generation %s began to load in %s, which is gone, and runs at most "+
			"once", want.Generation, spec.Name)
	}

	// AND BEFORE IT IS CLAIMED, ITS SEALED FILES: the ones recorded, its state whole under this key.
	if src, ctx, err = p.resumeSourceFor(ctx, spec, want, sealer, true); err != nil {
		return nil, err
	}

	// ITS SCRATCH'S ROOM HELD UNTIL IT RETURNS, beside every suspension's and resume's in flight (#1687),
	// before it is claimed: one refused for room is asked again.
	release, err := p.reserve("a resume", src.rec.Host.Memory, scratchSize(src.rec.Host.Memory), 0)
	if err != nil {
		return nil, fmt.Errorf("firecracker: %w: generation %s is not resumed on this host: %w",
			provider.ErrWorkspaceNotReady, want.Generation, err)
	}
	defer release()

	if err := p.writeGenerationClaim(want.Workspace, want.Generation,
		generationClaim{Instance: spec.Name, Phase: claimClaimed}); err != nil {
		return nil, err
	}

	crashAt(crashResumeClaimed)

	// THE CHECKOUT AS IT WAS SUSPENDED, before anything is made: written since, it is not the
	// one the guest's memory holds.
	clean, err := suspensions.VolumeGenerationClean(ctx, src.rec.Volume, p.owner, want.Generation)
	if err != nil {
		// ASKED AGAIN, ITS CLAIM STILL CLAIMED, which the same instance may take up again.
		return nil, fmt.Errorf("firecracker: %w: whether %s's checkout is as it was suspended could not be told: %w",
			provider.ErrWorkspaceNotReady, spec.Name, err)
	}

	if !clean {
		return nil, fmt.Errorf("firecracker: %s's checkout %s was written since its suspension %s, so it does not "+
			"resume", spec.Name, src.rec.Volume, want.Generation)
	}

	// STARTED WITH NOTHING DELIVERED IN ITS METADATA, as a fork is: what it is given is pushed to
	// its receivers once its VMM runs.
	restore := spec
	ws := *spec.Workspace
	ws.Volume = ""
	ws.Deliveries = ws.Deliveries.Withheld()
	restore.Workspace = &ws

	if _, err := p.start(ctx, restore, "", provider.SnapshotEvidence{}, &src); err != nil {
		return nil, err
	}

	// ONE ASK IS CONCLUSIVE: the plane sends a resume once, and settles one whose answer was lost by
	// whether its VMM runs released (#514). A guest not woken is ended, its disk given back to its
	// suspension, so the plane finds no VMM and sends the workspace to recovery with its bytes kept,
	// rather than find one running unreleased for ever.
	woken, err := p.wakeResumed(ctx, spec.Name, &src)
	if err != nil {
		if ended := p.endUnwoken(ctx, spec.Name); ended != nil {
			return nil, errors.Join(err, ended)
		}

		return nil, err
	}

	return woken, nil
}

// endUnwoken destroys name's VMM unless its record says its guest was woken: a resume whose guest
// was never woken is ended, its root given back to its suspension (releaseRoot). One woken, or one
// whose record cannot be read, is left as it is.
func (p *Provider) endUnwoken(ctx context.Context, name string) error {
	j, err := p.jailOf(name)
	if err != nil {
		return err
	}

	res, err := resourcesOf(j)
	if err != nil {
		return err
	}

	if res.ResumedFrom == nil || res.ResumedFrom.Woken {
		return nil
	}

	// ITS WAKE ASKED, its guest may have run, which its answer says whether or not its end finished.
	var ran error
	if res.ResumedFrom.Waking {
		ran = fmt.Errorf("firecracker: %s's guest was asked to wake: %w", name, provider.ErrResumeMayHaveRun)
	}

	if _, err := p.Destroy(context.WithoutCancel(ctx), name); err != nil {
		return errors.Join(fmt.Errorf("firecracker: end %s, whose guest was never woken: %w", name, err), ran)
	}

	return ran
}

// resumeSourceFor proves, before anything is claimed, that want is this deployment's
// generation of spec's workspace whose record is in place and answers want, and that this host
// can run it; and with files, that its sealed files are the ones recorded and its state opens
// whole.
//
// AND ANSWERS CTX BOUND TO THE STORE THE RECORD NAMES (#2397), bound once the record is read and before anything of
// the store is: the kernel its guest booted, its host's readiness and what follows are that one cluster's. Another
// store never clears, and is refused; one that cannot be read is asked again.
func (p *Provider) resumeSourceFor(
	ctx context.Context, spec provider.Spec, want provider.GenerationEvidence, sealer provider.GenerationSealer,
	files bool,
) (resumeSource, context.Context, error) {
	if want.Workspace != spec.Workspace.WorkspaceID {
		return resumeSource{}, ctx, fmt.Errorf("firecracker: %w: generation %s is workspace %s's, not %s",
			provider.ErrGenerationNotExpected, want.Generation, bounded(want.Workspace), spec.Workspace.WorkspaceID)
	}

	raw, rec, found, err := p.readGenerationRecord(want.Workspace, want.Generation)

	switch {
	case err != nil:
		return resumeSource{}, ctx, fmt.Errorf("firecracker: %w: %w", provider.ErrWorkspaceNotReady, err)
	case !found:
		return resumeSource{}, ctx, fmt.Errorf("firecracker: %w: generation %s has no record on this node",
			provider.ErrGenerationNotExpected, want.Generation)
	case rec.evidence(recordDigestOf(raw)) != want:
		return resumeSource{}, ctx, fmt.Errorf("firecracker: %w: generation %s's record is not the evidence the resume "+
			"names", provider.ErrGenerationNotExpected, want.Generation)
	case rec.Volume != spec.Workspace.Volume:
		return resumeSource{}, ctx, fmt.Errorf("firecracker: %w: generation %s holds the checkout %s, and the resume "+
			"names %s", provider.ErrGenerationNotExpected, want.Generation, bounded(rec.Volume),
			bounded(spec.Workspace.Volume))
	case rec.Unique == nil || !rec.Unique.proved() || rec.Unique.Barrier < 1:
		return resumeSource{}, ctx, fmt.Errorf("firecracker: %w: generation %s's source was never proved unique",
			provider.ErrGenerationNotExpected, want.Generation)
	}

	// THE HOME ITS GUEST HELD, BY WHERE IT IS, judged before anything is claimed: a resume is given
	// that home again, under a key of its own compute's, and one that held none is given none.
	if err := homeHeldBy(rec.MountedHome, spec.Workspace.Deliveries.Home); err != nil {
		return resumeSource{}, ctx, fmt.Errorf("firecracker: generation %s: %w", want.Generation, err)
	}

	// THE SHAPE ITS MEMORY FIXES, AND THE DRIVES ITS STATE NAMES.
	switch {
	case rec.Host.VCPUs != spec.VCPU || rec.Host.Memory != int64(spec.Memory):
		return resumeSource{}, ctx, fmt.Errorf("firecracker: %w: generation %s is a guest of %d vCPUs and %d bytes, "+
			"and the resume asks for %d and %d", errSnapshotIncompatible, want.Generation, rec.Host.VCPUs,
			rec.Host.Memory, spec.VCPU, int64(spec.Memory))
	case rec.Host.DriveSlots != provider.MaxVolumes:
		return resumeSource{}, ctx, fmt.Errorf("firecracker: %w: generation %s's VMM had %d drive slots, and one here "+
			"has %d", errSnapshotIncompatible, want.Generation, rec.Host.DriveSlots, provider.MaxVolumes)
	}

	bound, err := p.bindResume(ctx, spec, rec)
	if err != nil {
		return resumeSource{}, ctx, fmt.Errorf("firecracker: generation %s is not resumed on this host: %w",
			want.Generation, err)
	}

	ctx = bound

	// THIS HOST, THIS VMM AND THE KERNEL ITS GUEST BOOTED, as its record describes them.
	kernel, err := p.kernelForOn(ctx, p.launchDisk(rootUseOf(spec, true)), rec.Host.Image)
	if err != nil {
		return resumeSource{}, ctx, fmt.Errorf("firecracker: %w: %w", provider.ErrWorkspaceNotReady, err)
	}

	guest, err := p.digests.of(kernel)
	if err != nil {
		return resumeSource{}, ctx, fmt.Errorf("firecracker: %w: could not tell whether generation %s runs here: "+
			"digest the guest kernel %s: %w", provider.ErrWorkspaceNotReady, want.Generation, kernel, err)
	}

	host, err := p.hostCompatibility(guest)
	if err != nil {
		return resumeSource{}, ctx, fmt.Errorf("firecracker: %w: could not tell whether generation %s runs here: %w",
			provider.ErrWorkspaceNotReady, want.Generation, err)
	}

	if diff := rec.Host.mismatch(host); diff != "" {
		return resumeSource{}, ctx, fmt.Errorf("firecracker: %w: generation %s differs from this host in %s",
			errSnapshotIncompatible, want.Generation, diff)
	}

	// THE NETWORK ITS GUEST'S MEMORY HOLDS, which its namespace gives it again.
	golden := rec.Host
	golden.Network = &goldenNetwork{Address: rec.Network.Address, MAC: rec.Network.MAC,
		Gateway: rec.Network.Gateway, GatewayMAC: rec.Network.GatewayMAC}

	src := resumeSource{rec: rec, kernel: kernel, golden: golden, sealer: sealer,
		deliveries: spec.Workspace.Deliveries}

	if !files {
		return src, ctx, nil
	}

	// THIS HOST CAN MAKE ITS SCRATCH, HAS ROOM FOR IT, AND HOLDS ITS DISK'S STORE, before it is claimed:
	// a resume refused for any after its claim would spend its generation for nothing.
	if err := p.resumeHostReady(ctx, spec, rec); err != nil {
		// A STORE THAT IS NOT ITS SUSPENSION'S NEVER CLEARS, and is refused; anything else may.
		if errors.Is(err, errSnapshotIncompatible) {
			return resumeSource{}, ctx, fmt.Errorf("firecracker: generation %s is not resumed on this host: %w",
				want.Generation, err)
		}

		return resumeSource{}, ctx, fmt.Errorf("firecracker: %w: generation %s is not resumed on this host: %w",
			provider.ErrWorkspaceNotReady, want.Generation, err)
	}

	// THE SEALED FILES RECORDED, BYTE FOR BYTE, AND THE STATE WHOLE UNDER THE RESUME'S KEY: a key
	// that does not open it leaves the generation unclaimed.
	dir, err := p.generationDir(want.Workspace, want.Generation)
	if err != nil {
		return resumeSource{}, ctx, err
	}

	for _, f := range []struct{ name, want string }{
		{generationStateFile, rec.Host.StateDigest}, {generationMemoryFile, rec.Host.MemoryDigest},
	} {
		got, err := sealedDigest(filepath.Join(dir, f.name))

		switch {
		case errors.Is(err, os.ErrNotExist):
			// PROVED ABSENT, never could-not-tell: a generation without its sealed files never resumes.
			return resumeSource{}, ctx, fmt.Errorf("firecracker: %w: generation %s has no %s", provider.ErrGenerationNotExpected,
				want.Generation, f.name)
		case err != nil:
			return resumeSource{}, ctx, fmt.Errorf("firecracker: %w: read generation %s's %s: %w",
				provider.ErrWorkspaceNotReady, want.Generation, f.name, err)
		}

		if got != f.want {
			return resumeSource{}, ctx, fmt.Errorf("firecracker: %w: generation %s's %s is not the one its record names",
				provider.ErrGenerationNotExpected, want.Generation, f.name)
		}
	}

	if err := opensWhole(sealer, want.Generation, provider.GenerationState,
		filepath.Join(dir, generationStateFile)); err != nil {
		return resumeSource{}, ctx, fmt.Errorf("firecracker: generation %s's state does not open under the resume's "+
			"key: %w", want.Generation, err)
	}

	return src, ctx, nil
}

// sealedDigest is the digest of a sealed file's bytes, as a suspension recorded it, read
// following no link.
func sealedDigest(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", err
	}

	if !info.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}

	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return "", err
	}

	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}

// opensWhole reads the sealed file at path through sealer to its end: a stream that does not
// open, or is not whole, is an error.
func opensWhole(sealer provider.GenerationSealer, generation, field, path string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer f.Close()

	plain, err := sealer.Open(generation, field, f)
	if err != nil {
		return err
	}

	_, err = io.Copy(io.Discard, plain)

	return err
}

// resumeFound finishes or unwinds a resume of spec found on this host: one whose VMM runs is
// woken (wakeResumed), one recorded woken is answered, and one not executing is torn down, its
// root disk given back to its suspension (errResumeEnded).
func (p *Provider) resumeFound(ctx context.Context, spec provider.Spec, src resumeSource, inst *Instance,
) (*Instance, error) {
	j, err := p.jailOf(spec.Name)
	if err != nil {
		return nil, err
	}

	res, err := resourcesOf(j)
	if err != nil {
		return nil, err
	}

	switch {
	case res.Workspace == nil || res.Workspace.WorkspaceID != spec.Workspace.WorkspaceID:
		return nil, fmt.Errorf("firecracker: %s is not recorded as workspace %s's VMM: %w", spec.Name,
			spec.Workspace.WorkspaceID, errNotThisWorkspace)
	case res.Released && res.ResumedFrom == nil && inst.Running:
		return inst, nil
	case res.Released && res.ResumedFrom == nil:
		return nil, fmt.Errorf("firecracker: %s's resumed guest ran, and its VMM is not executing: %w", spec.Name,
			errResumedRanEnded)
	case res.ResumedFrom == nil || res.ResumedFrom.Generation != src.rec.Generation:
		return nil, fmt.Errorf("firecracker: %s records no resume of generation %s", spec.Name, src.rec.Generation)
	case !inst.Running && (res.ResumedFrom.Woken || res.ResumedFrom.Waking):
		// ITS GUEST MAY HAVE RUN its owner's work once its wake was asked: never answered as one
		// that started nothing, its VMM is left for its workspace's destroy, which proves it gone.
		return nil, fmt.Errorf("firecracker: %s's guest was asked to wake, and its VMM is not executing: %w",
			spec.Name, errResumedRanEnded)
	}

	if !inst.Running {
		err := p.destroyNotExecuting(context.WithoutCancel(ctx), spec.Name)

		switch {
		case errors.Is(err, errExecutingNow):
		case err != nil:
			return nil, fmt.Errorf("firecracker: %s exists and is not running, and could not be torn down: %w",
				spec.Name, err)
		default:
			return nil, fmt.Errorf("firecracker: %s: %w", spec.Name, errResumeEnded)
		}
	}

	return p.wakeResumed(ctx, spec.Name, &src)
}

// wakeResumed gives a resumed VMM's guest, held at its barrier since its suspension, what its
// resume delivers, then wakes it, and only then records it released, its generation woken, and
// lets go of what kept its suspension. Under the lease's lock, its record read again; asked again
// after any step, it does every step again, each answered the same.
//
// ITS PUSHES ARE JUDGED AS A RELEASED FORK'S: its uniqueness is its source's, carried from its
// record, and its guest runs nothing of its owner's until its barrier lets go, as a fork held at
// its hold does. Its network is opened first, since an nfs home is reached through it.
func (p *Provider) wakeResumed(ctx context.Context, name string, src *resumeSource) (*Instance, error) {
	unlock, err := p.lockLease(ctx, name)
	if err != nil {
		return nil, err
	}
	defer unlock()

	j, err := p.jailOf(name)
	if err != nil {
		return nil, err
	}

	res, err := resourcesOf(j)
	if err != nil {
		return nil, err
	}

	generation, workspace := src.rec.Generation, src.rec.Workspace

	switch {
	case res.Workspace == nil || res.Workspace.WorkspaceID != workspace:
		return nil, fmt.Errorf("firecracker: %s is not recorded as workspace %s's VMM: %w", name, workspace,
			errNotThisWorkspace)
	case res.Released && res.ResumedFrom == nil:
		return &Instance{ID: name, Name: name, Running: true}, nil
	case res.ResumedFrom == nil || res.ResumedFrom.Generation != generation:
		return nil, fmt.Errorf("firecracker: %s records no resume of generation %s", name, generation)
	case !res.Unique.proved():
		return nil, fmt.Errorf("firecracker: %s's record holds no proof that it is unique", name)
	}

	suspensions, ok := p.disk.(WorkspaceSuspensions)
	if !ok {
		return nil, fmt.Errorf("firecracker: %s's resume is on a root disk that keeps no suspension", name)
	}

	inst := &Instance{ID: name, Name: name, Running: true}

	if !res.ResumedFrom.Woken {
		if err := p.deliverResumedLocked(ctx, j, &res, src, inst); err != nil {
			return nil, err
		}

		// THE WAKE IS RECORDED ASKED BEFORE IT IS: past it the guest may run its owner's work, and
		// a VMM found dead after is never answered as one that started nothing.
		if !res.ResumedFrom.Waking {
			res.ResumedFrom.Waking = true

			if err := p.writeResources(j, res); err != nil {
				return nil, err
			}

			// ONLY AS IT IS FIRST RECORDED: a wake asked again may follow one its guest already heard.
			crashAt(crashResumeWaking)
		}

		// ASKED AS A RELEASED FORK IS, as its pushes are: held at its barrier, it runs nothing of
		// its owner's until this answer.
		held := res
		held.Released = true

		report, err := p.askBarrier(ctx, j, held, func(stream io.ReadWriter) (guestcheckout.Report, error) {
			return guestcheckout.Wake(stream, generation, time.Now())
		}, guestcheckout.WakeBound)

		switch {
		case err != nil:
			return nil, fmt.Errorf("firecracker: wake %s's guest: %w", name, err)
		case report.State != guestcheckout.Woken:
			return nil, fmt.Errorf("firecracker: %s's guest answered %s to its wake", name,
				guestStateWord(report.State))
		}

		if err := p.writeGenerationClaim(workspace, generation,
			generationClaim{Instance: name, Phase: claimWoken}); err != nil {
			return nil, err
		}

		crashAt(crashResumeClaimWoken)

		res.ResumedFrom.Woken = true
		res.Released, res.CheckoutMarked = true, true

		if err := p.writeResources(j, res); err != nil {
			return nil, err
		}

		crashAt(crashResumeWoken)
	}

	// A WOKEN GUEST RUNS ITS OWNER'S WORK, and is answered running whatever its cleanup answers: one
	// that fails is finished by the next suspension of it, or its teardown (releaseRoot).
	if err := p.finishResumedLocked(ctx, j, &res, suspensions); err != nil {
		p.log.Warn("a resumed workspace's guest woke, and what kept its suspension was not let go of yet",
			"instance", name, "generation", generation, "error", err)
	}

	return inst, nil
}

// finishResumedLocked lets go of what kept a woken resume's suspension, under the lease's lock: its
// root's and its checkout's snapshots, then its record of the resume, then the sealed files. The
// generation's record and its claim stay, which keep it spent.
func (p *Provider) finishResumedLocked(ctx context.Context, j jail, res *resources,
	suspensions WorkspaceSuspensions,
) error {
	r := res.ResumedFrom
	if r == nil {
		return nil
	}

	// BOUND TO THE STORE ITS ROOT WAS MADE IN (#2369): both snapshots proved gone where they were made, or the
	// sealed files and the record that owes them are kept.
	ctx, err := p.rootStoreHolds(ctx, j.id, *res)
	if err != nil {
		return err
	}

	if err := suspensions.RemoveResumedSnapshot(ctx, j.id, p.owner, r.Generation); err != nil {
		return fmt.Errorf("remove the suspension %s from %s's root: %w", r.Generation, j.id, err)
	}

	if err := suspensions.RemoveVolumeGeneration(ctx, workspaceVolumePrefix+r.Workspace, p.owner,
		r.Generation); err != nil {
		return fmt.Errorf("remove the suspension %s from workspace %s's checkout: %w", r.Generation, r.Workspace, err)
	}

	// THE SEALED FILES BEFORE THE RECORD THAT OWES THEM, so a removal that fails is asked again.
	if err := p.removeSealedFilesOf(*r); err != nil {
		return err
	}

	res.ResumedFrom = nil

	return p.writeResources(j, *res)
}

// deliverResumedLocked opens a resumed guest's network and hands it its secrets, its home and
// its repository token, judged as a released fork's (wakeResumed). A home its guest is recorded
// to hold is the only one it is given, and a guest recorded holding one is given it again, since
// its barrier unmounted it.
func (p *Provider) deliverResumedLocked(ctx context.Context, j jail, res *resources, src *resumeSource,
	inst *Instance,
) error {
	workspace := src.rec.Workspace
	deliveries := src.deliveries

	// ITS WAY OUT OPENED, RECORDED FIRST (#514): its rules are held until its record says it is
	// released or opened, and a resume records it released only once it is woken, so an open read
	// from the record alone would put the held rules in force again and its home, reached through
	// them, would never mount.
	if !res.ResumedFrom.Opened {
		res.ResumedFrom.Opened = true

		if err := p.writeResources(j, *res); err != nil {
			return fmt.Errorf("firecracker: record that %s's network is opened for its resume: %w", j.id, err)
		}
	}

	if err := p.openWorkspaceNetwork(ctx, j.id); err != nil {
		return err
	}

	// THE HOME ITS GUEST HELD, BY WHERE IT IS, under this compute's own key: recorded as the one the
	// guest holds before it is pushed, as a launch records its home.
	if err := homeHeldBy(res.MountedHome, deliveries.Home); err != nil {
		return fmt.Errorf("firecracker: %s: %w", j.id, err)
	}

	if home := deliveries.Home; home != nil && res.MountedHome != mountedHomeOf(*home) {
		res.MountedHome = mountedHomeOf(*home)

		if err := p.writeResources(j, *res); err != nil {
			return fmt.Errorf("firecracker: record that %s is given its home: %w", j.id, err)
		}
	}

	held := *res
	held.Released = true

	if deliveries.Secrets != nil {
		out, err := p.pushSecretsLocked(ctx, j, held, workspace, *deliveries.Secrets)
		if err != nil {
			return err
		}

		inst.Secrets = out
	}

	if home := deliveries.Home; home != nil {
		if err := home.Validate(); err != nil {
			return fmt.Errorf("firecracker: %s's home is not one a guest mounts: %w", j.id, err)
		}

		given := *home

		if given.Kind == agentauth.HomeKindNFS {
			served, err := p.serveHomeLocked(ctx, j, held, workspace, given, deliveries.HomeTunnel)
			if err != nil {
				return err
			}

			given = served
		}

		if err := p.pushHomeLocked(ctx, j, held, workspace, given); err != nil {
			return err
		}
	}

	if tok := deliveries.RepositoryToken; tok != nil {
		err := p.repositoryTokenLocked(ctx, j, held, workspace, *tok)

		switch {
		case errors.Is(err, errTokenUnsupported):
			inst.TokenUnsupported = true
		case err != nil:
			return err
		}
	}

	return nil
}

// homeHeldBy refuses home for a guest recorded holding recorded (mountedHomeOf, "" for none): a
// guest that held a home is given that one, wherever it is, and one that held none is given none.
// A CephFS home is judged without its entity, which names the compute its key was made for.
func homeHeldBy(recorded string, home *agentauth.GuestHome) error {
	switch {
	case home == nil && recorded != "":
		return errors.New("its guest held a home that this resume does not carry, so it is not woken without it")
	case home != nil && recorded == "":
		return errors.New("its guest held no home, and this resume carries one")
	case home != nil && homeWhere(recorded) != homeWhere(mountedHomeOf(*home)):
		return errors.New("its guest held another home than this resume carries, so it is not given this one")
	}

	return nil
}

// homeWhere is a recorded home's identity without the compute its key was made for.
func homeWhere(recorded string) string {
	// ITS ENTITY IS ITS LAST FIELD, which holds no space, whatever its path does.
	if strings.HasPrefix(recorded, agentauth.HomeKindCephFS+" ") {
		if at := strings.LastIndex(recorded, " "); at > len(agentauth.HomeKindCephFS) {
			return recorded[:at]
		}
	}

	return recorded
}

// resumeHostReady refuses a host that cannot make a resume's scratch, has no room for one the
// size rec's memory needs, or holds its root disks in another store than rec's.
// bindResume is ctx bound to the store rec was made in, where the resume's disk binds, or, for a record naming none,
// to the store its disk is in now, which proves nothing of where it was made (resumeHostReady judges that): a
// store measured to be another is errSnapshotIncompatible, never asked again, and one that cannot be read is
// provider.ErrWorkspaceNotReady.
func (p *Provider) bindResume(ctx context.Context, spec provider.Spec, rec generationRecord) (context.Context, error) {
	binder, ok := p.launchDisk(rootUseOf(spec, true)).(storeBinder)
	if !ok {
		return ctx, nil
	}

	pinned, _, err := binder.PinStore(ctx, rec.RootStore)

	switch {
	case err == nil:
		return pinned, nil
	case provider.IsStoreElsewhere(err):
		return ctx, fmt.Errorf("%w: its suspension was made in the store %s: %w", errSnapshotIncompatible,
			bounded(rec.RootStore), err)
	default:
		return ctx, fmt.Errorf("%w: bind it to its suspension's store (%q): %w", provider.ErrWorkspaceNotReady,
			bounded(rec.RootStore), err)
	}
}

func (p *Provider) resumeHostReady(ctx context.Context, spec provider.Spec, rec generationRecord) error {
	if err := p.ScratchReady(); err != nil {
		return err
	}

	if err := os.MkdirAll(p.scratchDir, 0o700); err != nil {
		return fmt.Errorf("make the scratch directory: %w", err)
	}

	free, _, err := p.freeBytes(p.scratchDir)

	switch need := uint64(scratchSize(rec.Host.Memory)); {
	case err != nil:
		return fmt.Errorf("whether the scratch directory has room could not be told: %w", err)
	case free < need:
		return fmt.Errorf("the scratch directory has %d bytes free, and the resume's scratch needs %d", free, need)
	}

	disk := p.launchDisk(rootUseOf(spec, true))

	if _, ok := disk.(WorkspaceSuspensions); !ok {
		return fmt.Errorf("%w: this node's root disk keeps no suspension", errSnapshotIncompatible)
	}

	// THE RULE start APPLIES: a disk that names its store names one, and it is the suspension's.
	id := ""

	if stores, ok := disk.(RootStores); ok {
		var err error
		if id, err = stores.RootStoreID(ctx); err == nil && id == "" {
			err = errors.New("the disk named none")
		}

		if err != nil {
			return fmt.Errorf("name the store this node's root disks are in: %w", err)
		}
	}

	if id != rec.RootStore {
		return fmt.Errorf("%w: its suspension was made in the store %s, and this node's root disks are in %s",
			errSnapshotIncompatible, bounded(rec.RootStore), bounded(id))
	}

	return nil
}

// RestoredReleased reports whether instance's guest runs released: a restored fork once proved
// unique and released, a resume once its guest woke, and a VMM never restored at once; false
// while it is not, or there is no such VMM here; an error for a record that cannot be read.
func (p *Provider) RestoredReleased(ctx context.Context, instance string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}

	j, err := p.jailOf(instance)
	if err != nil {
		return false, err
	}

	// NO JAIL, NOTHING RELEASED.
	if _, err := os.Lstat(j.dir()); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}

		return false, err
	}

	res, err := resourcesOf(j)

	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	}

	switch {
	case res.ResumedFrom != nil && !res.ResumedFrom.Woken:
		// A RESUME NO CALL OF THIS PROCESS CARRIES, ITS GUEST NEVER WOKEN, IS ENDED: the plane sends a
		// resume once and asks only whether its VMM runs, so one left by a process that died between
		// its load and its wake would be held for ever (#514). Its disk goes back to its suspension.
		if _, carried := p.resuming.Load(instance); !carried {
			if err := p.endUnwoken(ctx, instance); err != nil && !errors.Is(err, provider.ErrResumeMayHaveRun) {
				return false, err
			}
		}

		return false, nil
	case res.ResumedFrom != nil:
		// A RESUME IS RELEASED ONCE ITS GUEST WOKE; what kept its suspension may be let go of later.
		return res.Released, nil
	case res.Workspace == nil:
		// A VMM NEVER RESTORED (a golden build's, a job's) is held at no barrier.
		return true, nil
	default:
		return res.Released, nil
	}
}

// resumeRoot records the resume of src's generation in j before its suspended disk is renamed
// to j's root and mapped here, and answers the device.
func (p *Provider) resumeRoot(ctx context.Context, j jail, res *resources, suspensions WorkspaceSuspensions,
	src *resumeSource,
) (string, error) {
	res.ResumedFrom = &resumedRecord{Workspace: src.rec.Workspace, Generation: src.rec.Generation,
		Generations: p.generationsDir}
	res.MountedHome = src.rec.MountedHome

	if err := p.writeResources(j, *res); err != nil {
		return "", err
	}

	device, err := suspensions.ResumeRoot(ctx, src.rec.Generation, p.owner, src.rec.Workspace, j.id)
	if err != nil {
		return "", err
	}

	crashAt(crashResumeRoot)

	return device, nil
}

// mapResumedCheckout claims and maps a resume's checkout, recorded before it is mapped, and
// answers the device its jail's slot 0 is made of before the VMM starts.
func (p *Provider) mapResumedCheckout(ctx context.Context, j jail, res *resources, volume string) (string, error) {
	volumes, err := p.workspaceVolumes()
	if err != nil {
		return "", err
	}

	unlock, err := p.lockCheckout(ctx, volume)
	if err != nil {
		return "", err
	}
	defer unlock()

	if err := volumes.ClaimWorkspaceVolume(ctx, volume, p.owner, int64(p.cfg.WorkspaceVolume)); err != nil {
		return "", fmt.Errorf("firecracker: claim the checkout of %s: %w", j.id, err)
	}

	res.Checkout = volume

	if err := p.writeResources(j, *res); err != nil {
		return "", err
	}

	device, err := volumes.MapWorkspaceVolume(ctx, volume, p.owner)
	if err != nil {
		return "", fmt.Errorf("firecracker: map the checkout of %s: %w", j.id, err)
	}

	if err := p.checkoutHeldOnlyBy(volume, j.id); err != nil {
		return "", err
	}

	return device, nil
}

// placeResume makes j's resume scratch, recorded before any of it is made, mounts it on the host
// at its place in the jail, before the jailer copies the host's mounts, and writes src's state
// and memory into it opened through src's sealer, each the VMM's account's to read alone.
func (p *Provider) placeResume(ctx context.Context, j jail, res *resources, src *resumeSource) error {
	s, err := p.resumeScratchFor(j.id, j)
	if err != nil {
		return err
	}

	s = s.withIdentityOf(res.ResumeScratch)
	res.ResumeScratch = &s

	if err := p.writeResources(j, *res); err != nil {
		return err
	}

	if err := p.makeScratch(ctx, s, scratchSize(src.rec.Host.Memory), func(made scratchRecord) error {
		s, res.ResumeScratch = made, &made

		return p.writeResources(j, *res)
	}); err != nil {
		return err
	}

	if err := os.Mkdir(s.Mount, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("firecracker: make the resume's mount point in %s: %w", j.id, err)
	}

	if err := p.mountResume(p.scratchDevice(s), s.Mount, res.UID, res.GID); err != nil {
		return err
	}

	dir, err := p.generationDir(src.rec.Workspace, src.rec.Generation)
	if err != nil {
		return err
	}

	for _, f := range []struct {
		from, field, to string
		limit           int64
	}{
		{generationStateFile, provider.GenerationState, resumeStateFile, maxCapturedState},
		{generationMemoryFile, provider.GenerationMemory, resumeMemoryFile, src.rec.Host.Memory},
	} {
		if err := p.openInto(ctx, filepath.Join(dir, f.from), filepath.Join(s.Mount, f.to), src, f.field, f.limit,
			res.UID, res.GID); err != nil {
			return fmt.Errorf("firecracker: open generation %s's %s for %s: %w", src.rec.Generation, f.from, j.id, err)
		}
	}

	crashAt(crashResumePlaced)

	return nil
}

// openInto writes the sealed file from, opened through src's sealer as field, into a new file
// to, refusing more than limit bytes, synced, and the account uid's to read alone.
func (p *Provider) openInto(ctx context.Context, from, to string, src *resumeSource, field string, limit int64,
	uid, gid int,
) error {
	in, err := os.OpenFile(from, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer in.Close()

	plain, err := src.sealer.Open(src.rec.Generation, field, in)
	if err != nil {
		return err
	}

	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o400)
	if err != nil {
		return err
	}

	n, err := copyBounded(ctx, out, plain, limit+1)

	switch {
	case err != nil:
	case n > limit:
		err = fmt.Errorf("it opens to more than %d bytes", limit)
	case n == 0:
		err = errors.New("it opens to nothing")
	default:
		err = p.syncFile(out)
	}

	if err := errors.Join(err, out.Close()); err != nil {
		return err
	}

	// THE VMM'S ACCOUNT'S TO READ, given before that account runs anything: its jailer has not
	// started, so nothing can have put a link at the name this call made.
	return p.chownOne(to, uid, gid)
}

// copyBounded copies from src to dst, at most limit bytes, a chunk at a time, ending once ctx
// does, and answers how many it copied.
func copyBounded(ctx context.Context, dst io.Writer, src io.Reader, limit int64) (int64, error) {
	var copied int64

	for copied < limit {
		if err := ctx.Err(); err != nil {
			return copied, err
		}

		n, err := io.CopyN(dst, src, min(copyChunk, limit-copied))
		copied += n

		switch {
		case errors.Is(err, io.EOF):
			return copied, nil
		case err != nil:
			return copied, err
		}
	}

	return copied, nil
}

// startAndResume starts a resume's VMM in its namespace and loads its generation from its
// scratch, its claim moved to loading first: a generation whose load began never runs again.
// Its guest comes back held at its barrier, as it was suspended, never at a fork's hold: it is
// neither proved unique again nor released here (wakeResumed). checkout is the device its slot 0
// was made of, recorded once the VMM has loaded it.
//
// THE CLOCK IS ITS WAKE'S TO SET, never the load's, as a fork's is its barrier's; the network
// and the vsock are the jail's own, named again over what the state file holds.
func (p *Provider) startAndResume(ctx context.Context, j jail, spec provider.Spec, res resources, netns string,
	src *resumeSource, checkout string,
) (*Instance, error) {
	if err := p.startVMM(ctx, j, res, netns); err != nil {
		return nil, err
	}

	api, err := p.awaitAPI(ctx, j, res)
	if err != nil {
		return nil, err
	}

	md, err := metadata(spec, nil)
	if err != nil {
		return nil, err
	}

	if err := p.writeGenerationClaim(src.rec.Workspace, src.rec.Generation,
		generationClaim{Instance: j.id, Phase: claimLoading}); err != nil {
		return nil, err
	}

	crashAt(crashResumeLoading)

	if err := restore(ctx, api, restoreSpec{
		ID: spec.Name,
		Files: snapshotFiles{State: "/" + resumeMount + "/" + resumeStateFile,
			Memory: "/" + resumeMount + "/" + resumeMemoryFile},
		Tap:           res.Tap,
		Vsock:         "/" + guestVsockSocket,
		Metadata:      md,
		ClockRealtime: false,
		VCPUs:         spec.VCPU,
		MemoryMiB:     int64(spec.Memory) >> 20,
	}); err != nil {
		return nil, err
	}

	// ITS CHECKOUT IS THE ONE ITS GUEST HELD, in the slot its state names, opened by the load.
	recorded, err := claimedResources(j, res)
	if err != nil {
		return nil, err
	}

	recorded.CheckoutDevice = checkout

	if err := p.writeResources(j, recorded); err != nil {
		return nil, err
	}

	crashAt(crashResumeLoaded)

	return &Instance{ID: spec.Name, Name: spec.Name, Running: true}, nil
}
