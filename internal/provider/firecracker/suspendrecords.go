package firecracker

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/junioryono/billet/internal/provider"
)

// What a jail records of a suspension of its VMM, or of the resume that made it (#514), each
// before what it covers is done, so every teardown, an unwind's, a Destroy's or one after a
// crash, gives the root disk what its records say: a suspension past its point of no return
// keeps its bytes, and a resume never proved running gives them back.
//
// TWO ORDERINGS A SUSPEND AND ITS ABORT KEEP, since a teardown reads a generation whose
// directory is not there as could-not-tell (generationComplete): the directory is made before
// the jail records Suspend, and its files are removed only once no jail records Suspend of it.

// suspendPhase is how far a suspension of a VMM got, recorded before each step it covers. A
// closed set, in order.
type suspendPhase string

const (
	// suspendBegun is a suspension asked of the guest, nothing of its disks touched yet;
	// suspendCaptured its disks' snapshots and its files may exist; suspendComplete its
	// generation's record is durable, which is what makes it complete whatever this says.
	suspendBegun    suspendPhase = "begun"
	suspendCaptured suspendPhase = "captured"
	suspendComplete suspendPhase = "complete"
)

// suspendPhases is the closed set, in the order a suspension moves through it.
var suspendPhases = []suspendPhase{suspendBegun, suspendCaptured, suspendComplete}

// suspendRecord is a suspension of a jail's VMM: the workspace's generation it captures, how far
// it got, and the generations directory its record is written under (WithGenerations), so a
// teardown by a node configured since with another state directory never reads the record's
// absence there as a suspension never complete (#1285's reason).
type suspendRecord struct {
	Workspace   string       `json:"workspace"`
	Generation  string       `json:"generation"`
	Phase       suspendPhase `json:"phase"`
	Generations string       `json:"generations"`
	// Ended are the holders of its owner's home its guest ended at its asking, recorded before
	// its VMM is paused (#514 (d)): gone whatever becomes of the suspension, so an abort answers
	// them as its record would.
	Ended *homeHolders `json:"ended,omitempty"`
	// Unasked says its guest's barrier was never asked (#1687): recorded with the suspension, and
	// let go of, durably, once its guest's service is reached and before its request is written,
	// so an undo asks no guest to let go of a barrier it never held. A record without it, an
	// earlier billet's, reads as asked.
	Unasked bool `json:"unasked,omitempty"`
}

// check refuses a record a suspension would not write, or one of another workspace than res's.
func (s suspendRecord) check(res resources) error {
	if !isWorkspaceID(s.Workspace) || !isWorkspaceID(s.Generation) || !slices.Contains(suspendPhases, s.Phase) {
		return errors.New("firecracker: a jail's record of a suspension is not one billet writes")
	}

	if s.Ended != nil && (s.Ended.Empty() || s.Ended.Check() != nil) {
		return errors.New("firecracker: a jail's record of a suspension names holders billet would not write")
	}

	if res.Workspace == nil || res.Workspace.WorkspaceID != s.Workspace {
		return fmt.Errorf("firecracker: a jail records a suspension of workspace %s, which is not its own", s.Workspace)
	}

	return nil
}

// resumedRecord is the suspension a jail's root disk was renamed from at its resume, recorded
// before the rename, and whether its guest was proved running (woken), after which the disk
// is its own.
type resumedRecord struct {
	Workspace  string `json:"workspace"`
	Generation string `json:"generation"`
	// Generations is the generations directory its suspension was read from (#1687), so its
	// sealed files are let go of only where they were, as a suspension's record says (#1285's
	// reason). Empty, an earlier billet's, reads as this node's.
	Generations string `json:"generations,omitempty"`
	// Opened is its namespace's way out opened for what its resume hands its guest (its home is
	// reached through it), recorded before it is, so every later application of its rules, a
	// recovery's included, keeps it open. Its guest is held at its barrier until its wake, every
	// unit frozen but the barrier's kept list; what PID 1 starts meanwhile (an elapsed timer, an
	// activation) is not frozen, and reaches what its egress list admits from here, as it would
	// from its wake. Its egress list is in force throughout, and a preview or a dial still waits
	// for its release. Waking is its guest's wake asked, recorded before it is: past it the guest
	// may have run its owner's work. Woken is the wake answered.
	Opened bool `json:"opened,omitempty"`
	Waking bool `json:"waking,omitempty"`
	Woken  bool `json:"woken,omitempty"`
}

// removeSealedFilesOf lets go of r's woken resume's sealed files only where its suspension was read
// (#1687): under another generations directory than this node's, they are not here, and what this
// node's says of them is nothing, so they are left where they are, said so, and nothing else waits on
// them. Sealed, under a key the workspace's destroy shreds. Empty, an earlier billet's, is this node's.
func (p *Provider) removeSealedFilesOf(r resumedRecord) error {
	if r.Generations != "" && r.Generations != p.generationsDir {
		p.log.Warn("a woken resume's sealed files were read under another generations directory than this node's, "+
			"and are left there", "workspace", r.Workspace, "generation", r.Generation, "read_under",
			bounded(r.Generations), "generations", p.generationsDir)

		return nil
	}

	return p.removeSealedFiles(r.Workspace, r.Generation)
}

// check refuses a record a resume would not write, or one of another workspace than res's.
func (r resumedRecord) check(res resources) error {
	if !isWorkspaceID(r.Workspace) || !isWorkspaceID(r.Generation) {
		return errors.New("firecracker: a jail's record of a resume is not one billet writes")
	}

	if res.Workspace == nil || res.Workspace.WorkspaceID != r.Workspace {
		return fmt.Errorf("firecracker: a jail records a resume of workspace %s, which is not its own", r.Workspace)
	}

	return nil
}

// releaseRoot lets go of the root disk id, whose VMM is proved gone, as its jail's records say
// (#514): a resume never proved running gives the disk back to its suspension, never discarding
// it; a resume proved running has its suspension's snapshots removed first; a suspension whose
// generation's record is durable renames the disk to its suspension, finishing it, and only
// then is the old name let go of, which finds no disk; one never complete has its snapshots
// removed. Anything else is discarded as any root is (discardRootOf). Each step is asked again
// by a teardown asked again, and a step that fails keeps the jail.
//
// DiscardRoot READS NO STAMP: a root carrying a suspension's snapshot that reached it would go
// to the trash with it, kept there for a person. This is what keeps it from reaching it.
func (p *Provider) releaseRoot(ctx context.Context, id string, res resources) error {
	if res.ResumedFrom == nil && res.Suspend == nil {
		return p.discardRootOf(ctx, id, res.RootStore)
	}

	// A RESUME'S RECORD IS LET GO OF ONCE ITS SUSPENSION'S SNAPSHOTS ARE PROVED GONE, after its
	// guest woke (which Released then says), and a VMM is suspended only once it is: a jail
	// recording both is one no suspension of billet's left, and its root is kept.
	if res.ResumedFrom != nil && res.Suspend != nil {
		return fmt.Errorf("firecracker: %s records both a resume and a suspension, so its root is kept for a person "+
			"to decide", id)
	}

	suspensions, ok := p.disk.(WorkspaceSuspensions)
	if !ok {
		return fmt.Errorf("firecracker: %s records a suspension, and this node's root disk keeps none, so its "+
			"jail is kept for a person to decide", id)
	}

	if r := res.ResumedFrom; r != nil {
		if err := r.check(res); err != nil {
			return err
		}

		if !r.Woken {
			// A RESUME NEVER PROVED RUNNING KEEPS ITS BYTES: the disk goes back to its
			// suspension, its snapshots kept, never to the trash.
			if err := suspensions.ReturnSuspendedRoot(ctx, id, p.owner, r.Generation); err != nil {
				return fmt.Errorf("firecracker: give %s's root back to its suspension %s: %w", id, r.Generation, err)
			}

			return nil
		}

		// PROVED RUNNING, ITS SUSPENSION'S SNAPSHOTS GO BEFORE THE DISK: the trash keeps no
		// image that has one.
		if err := suspensions.RemoveResumedSnapshot(ctx, id, p.owner, r.Generation); err != nil {
			return fmt.Errorf("firecracker: remove the suspension %s from %s's root: %w", r.Generation, id, err)
		}

		if err := suspensions.RemoveVolumeGeneration(ctx, workspaceVolumePrefix+r.Workspace, p.owner,
			r.Generation); err != nil {
			return fmt.Errorf("firecracker: remove the suspension %s from workspace %s's checkout: %w", r.Generation,
				r.Workspace, err)
		}

		// AND ITS SEALED FILES, which its guest, woken, never needs again.
		if err := p.removeSealedFilesOf(*r); err != nil {
			return err
		}
	}

	if s := res.Suspend; s != nil {
		if err := s.check(res); err != nil {
			return err
		}

		lease, _ := provider.LeaseOf(id)

		// ITS RECORD IS READ ONLY WHERE IT WAS WRITTEN: under another generations directory, what
		// this node's says of it is nothing.
		var (
			complete bool
			err      error
		)

		if s.Generations != p.generationsDir {
			err = fmt.Errorf("its record was written under %s, and this node keeps generations under %s",
				bounded(s.Generations), p.generationsDir)
		} else {
			complete, err = p.generationComplete(s.Workspace, s.Generation, lease)
		}

		// RECORDED COMPLETE ONLY ONCE ITS RECORD WAS DURABLE: an absent record is one gone, not one
		// never written.
		if err == nil && !complete && s.Phase == suspendComplete {
			err = errors.New("its jail says it is complete, and its record is not there")
		}

		if err != nil {
			return fmt.Errorf("firecracker: whether %s's suspension %s is complete could not be told, so its root is "+
				"kept: %w", id, s.Generation, err)
		}

		if complete {
			// PAST ITS POINT OF NO RETURN, FINISHED: the rename is asked again until it is made,
			// and nothing is discarded; the old name is let go of below, and holds no disk.
			if err := suspensions.RenameSuspension(ctx, id, p.owner, s.Generation); err != nil {
				return fmt.Errorf("firecracker: finish %s's suspension %s: %w", id, s.Generation, err)
			}
		} else {
			if err := suspensions.UnsnapshotSuspension(ctx, id, p.owner, s.Generation); err != nil {
				return fmt.Errorf("firecracker: remove %s's unfinished suspension %s: %w", id, s.Generation, err)
			}

			if err := suspensions.RemoveVolumeGeneration(ctx, workspaceVolumePrefix+s.Workspace, p.owner,
				s.Generation); err != nil {
				return fmt.Errorf("firecracker: remove the unfinished suspension %s from workspace %s's checkout: %w",
					s.Generation, s.Workspace, err)
			}
		}
	}

	return p.discardRootOf(ctx, id, res.RootStore)
}

// releaseScratch removes the scratches j's record names, a suspension's and a resume's, by
// their names, once the VMM that had them is proved gone; nothing recorded is nothing to do. A
// resume's is judged against j, the jail found, which an earlier VMM build's name may have made.
func (p *Provider) releaseScratch(ctx context.Context, j jail, id string, res resources) error {
	if res.Scratch != nil {
		if err := res.Scratch.check(id); err != nil {
			return err
		}

		if err := p.removeScratch(ctx, *res.Scratch); err != nil {
			return err
		}
	}

	if res.ResumeScratch != nil {
		if err := res.ResumeScratch.checkResume(id, j); err != nil {
			return err
		}

		if err := p.removeScratch(ctx, *res.ResumeScratch); err != nil {
			return err
		}
	}

	return nil
}
