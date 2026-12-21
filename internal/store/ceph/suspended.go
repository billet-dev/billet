package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// A suspended workspace's disks (#514): its root, snapshotted as billet-<compute>@<generation>
// while its guest is held and its VMM paused, stamped with whose suspension it is, and then
// renamed suspended-<generation>, under which it waits for its resume; and its checkout volume,
// snapshotted as workspace-<id>@suspend-<generation> in the same hold. A resume renames the root
// to its new compute's name, billet-<compute>, once nothing has been written since either
// snapshot, and removes both snapshots only once its guest is proved running. A generation is
// 32 lowercase hex characters, minted by the control plane and recorded by the node before any
// of these is asked, so a name made here is never made for anything else.
//
// MEASURED ON ubuntu-01 ON 2026-12-06 (Ceph 20.2, the cache pool): `rbd diff --from-snap <snap>
// --format json` prints exactly `[]` with nothing written since and one extent per write after,
// both exiting 0; `rbd rename` keeps an image's snapshots and its image-meta; `rbd info` of a
// clone whose parent went to the trash names that parent with `"trash":true` and its id, by
// which `rbd info -p <pool> --image-id <id>` reads it; and `rbd children` without --all leaves
// a child in the trash out. A rename of a mapped, open clone is PublishRoot's, measured there.

// SuspendedPrefix begins a suspended workspace's root disk's name, which ends in its generation.
const SuspendedPrefix = "suspended-"

// volumeSuspendPrefix begins a suspension's snapshot of a workspace's checkout volume.
const volumeSuspendPrefix = "suspend-"

// The metadata a suspension's root disk carries from its snapshot until its resume's guest is
// proved running: whose suspension it is. Read by the resume, the discard, the reap and the
// orphan report, and never by a guest.
const (
	suspendedMetaPrefix    = "billet.suspended."
	suspendedDeploymentKey = suspendedMetaPrefix + "deployment"
	suspendedWorkspaceKey  = suspendedMetaPrefix + "workspace"
	suspendedGenerationKey = suspendedMetaPrefix + "generation"
)

// suspendedKeys are the suspension's keys, in the order they are written.
var suspendedKeys = []string{suspendedDeploymentKey, suspendedWorkspaceKey, suspendedGenerationKey}

// isSuspendedName reports whether name is suspended-<generation>, the one name a suspension's
// root disk is given, and the only one the trash purge takes as one.
func isSuspendedName(name string) bool {
	generation, ok := strings.CutPrefix(name, SuspendedPrefix)

	return ok && isLeaseID(generation)
}

// suspension is whose suspension a disk's metadata says it holds; zero for none.
type suspension struct {
	deployment, workspace, generation string
}

// suspensionOf reads a disk's suspension from its metadata: zero when it carries none of the
// keys, an error when it carries some but not all, or any that is not one billet writes.
func suspensionOf(handle string, meta map[string]string) (suspension, error) {
	s := suspension{
		deployment: meta[suspendedDeploymentKey],
		workspace:  meta[suspendedWorkspaceKey],
		generation: meta[suspendedGenerationKey],
	}

	if s == (suspension{}) {
		for key := range meta {
			if strings.HasPrefix(key, suspendedMetaPrefix) {
				return suspension{}, fmt.Errorf("ceph: %s carries a suspension's metadata %s billet does not write",
					handle, bounded(key))
			}
		}

		return suspension{}, nil
	}

	if strings.TrimSpace(s.deployment) == "" || !isLeaseID(s.workspace) || !isLeaseID(s.generation) {
		return suspension{}, fmt.Errorf("ceph: %s carries a suspension's metadata that is not whole", handle)
	}

	return s, nil
}

// checkSuspensionCall refuses a root that is not billet-<lease id>, a generation that is not
// one, or no deployment.
func checkSuspensionCall(root, deployment, generation string) error {
	if err := checkBuilderClone(root); err != nil {
		return err
	}

	if !isLeaseID(generation) {
		return fmt.Errorf("ceph: %s does not name a suspension's generation", bounded(generation))
	}

	if strings.TrimSpace(deployment) == "" {
		return errors.New("ceph: a suspension is always named with the deployment it is for")
	}

	return nil
}

// requireSuspension answers nil only when handle's metadata says it is deployment's suspension
// of generation, and, when workspace is not empty, of that workspace.
func (c *Client) requireSuspension(ctx context.Context, handle, deployment, workspace, generation string) error {
	meta, err := c.rawMeta(ctx, handle)
	if err != nil {
		return err
	}

	s, err := suspensionOf(handle, meta)

	switch {
	case err != nil:
		return err
	case s == suspension{}:
		return fmt.Errorf("ceph: %s carries no suspension", handle)
	case s.deployment != deployment:
		return fmt.Errorf("ceph: %s is a suspension of deployment %s, not %s", handle, bounded(s.deployment),
			bounded(deployment))
	case s.generation != generation:
		return fmt.Errorf("ceph: %s is the suspension %s, not %s", handle, s.generation, generation)
	case workspace != "" && s.workspace != workspace:
		return fmt.Errorf("ceph: %s is a suspension of workspace %s, not %s", handle, s.workspace,
			bounded(workspace))
	}

	return nil
}

// noSuspensionBut answers nil when handle's metadata carries no suspension's key that says it
// is another's than deployment's of generation: what a suspension may stamp and what an abort and
// a resume's last step may remove. KEY BY KEY, so a stamp a failure left partway is this
// suspension's to finish or remove, and one naming anything else is refused.
func (c *Client) noSuspensionBut(ctx context.Context, handle, deployment, generation string) error {
	meta, err := c.rawMeta(ctx, handle)
	if err != nil {
		return err
	}

	for key, value := range meta {
		switch {
		case !strings.HasPrefix(key, suspendedMetaPrefix):
		case key == suspendedDeploymentKey && value == deployment:
		case key == suspendedGenerationKey && value == generation:
		case key == suspendedWorkspaceKey && isLeaseID(value):
		default:
			return fmt.Errorf("ceph: %s carries %s %s, so it is not deployment %s's suspension %s", handle,
				bounded(key), bounded(value), bounded(deployment), generation)
		}
	}

	return nil
}

// SnapshotSuspension takes the suspension's snapshot of root, root@generation, while its guest
// is held and its VMM paused, and stamps root with whose suspension it is, each key read back.
// The caller flushes the mapped device first, and records the generation before it asks, so a
// snapshot of the name already there is this suspension's own, from an ask whose answer was lost,
// and is kept: only while nothing was written since it (the guest is paused), so one an earlier
// pause left is never taken for this one's, and with its stamp already whole nothing is written
// again. A failure undoes what this call may have made, on a context of its own: the snapshot and
// the keys.
func (c *Client) SnapshotSuspension(ctx context.Context, root, deployment, workspace, generation string) error {
	// ONE CLUSTER FOR EVERY STEP (#2369): what it reads and what it changes or removes are answered by the
	// cluster it began on.
	ctx, pinErr := c.pinOperation(ctx)
	if pinErr != nil {
		return pinErr
	}

	if err := checkSuspensionCall(root, deployment, generation); err != nil {
		return err
	}

	if !isLeaseID(workspace) {
		return fmt.Errorf("ceph: %s does not name a workspace", bounded(workspace))
	}

	handle := c.cfg.CachePool + "/" + root

	// NEVER OVER ANOTHER'S: a root stamped with another suspension is not this one's to stamp.
	if err := c.noSuspensionBut(ctx, handle, deployment, generation); err != nil {
		return err
	}

	undo := func(cause error) error {
		if undoErr := c.undo(ctx, func(ctx context.Context) error {
			return c.UnsnapshotSuspension(ctx, root, deployment, generation)
		}); undoErr != nil {
			return fmt.Errorf("%w (and what it may have made could not be removed, so %s may still carry the "+
				"suspension %s: %w)", cause, handle, generation, undoErr)
		}

		return cause
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("snap", "create", handle+"@"+generation)...); err != nil {
		if !isFileExists(err) {
			return undo(fmt.Errorf("ceph: snapshot %s as the suspension %s: %w", handle, generation, err))
		}

		switch clean, err := c.diffClean(ctx, handle, generation); {
		case err != nil:
			return undo(err)
		case !clean:
			return undo(fmt.Errorf("ceph: %s already holds the suspension %s with writes since it, so it is not "+
				"this pause's", handle, generation))
		}

		if c.requireSuspension(ctx, handle, deployment, workspace, generation) == nil {
			return nil
		}
	}

	values := map[string]string{
		suspendedDeploymentKey: deployment, suspendedWorkspaceKey: workspace, suspendedGenerationKey: generation,
	}

	for _, key := range suspendedKeys {
		if err := c.metaSet(ctx, handle, key, values[key]); err != nil {
			return undo(err)
		}
	}

	if err := c.requireSuspension(ctx, handle, deployment, workspace, generation); err != nil {
		return undo(fmt.Errorf("ceph: %s does not read back as the suspension %s: %w", handle, generation, err))
	}

	return nil
}

// UnsnapshotSuspension removes the suspension's snapshot of root and its keys: an abort's, before
// the suspension was complete. Answers nil only once root's listing shows no snapshot of the name
// and its metadata no suspension. A root carrying another suspension is refused.
//
// A ROOT NO LONGER IN THE POOL IS NOT PROOF: renamed suspended-<generation>, its suspension was
// complete and is not an abort's to undo; in the trash, its snapshot is gone only as the entry's
// own listing says (snapshotLeftWith).
func (c *Client) UnsnapshotSuspension(ctx context.Context, root, deployment, generation string) error {
	// ONE CLUSTER FOR EVERY STEP (#2369): what it reads and what it changes or removes are answered by the
	// cluster it began on.
	ctx, pinErr := c.pinOperation(ctx)
	if pinErr != nil {
		return pinErr
	}

	if err := checkSuspensionCall(root, deployment, generation); err != nil {
		return err
	}

	handle := c.cfg.CachePool + "/" + root

	switch listed, err := c.imageExists(ctx, handle); {
	case err != nil:
		return fmt.Errorf("ceph: could not tell whether %s still holds the suspension %s: %w", handle, generation,
			err)
	case !listed:
		return c.snapshotLeftWith(ctx, root, generation)
	}

	return c.removeSuspensionFrom(ctx, handle, deployment, generation)
}

// removeSuspensionFrom removes the snapshot generation and then the suspension's keys from
// handle, in the pool, and answers nil only once both are proved gone.
//
// THE STAMP OUTLIVES THE SNAPSHOT: removed only once the listing proves the snapshot gone, so a
// root carrying a suspension's snapshot always says whose it is.
func (c *Client) removeSuspensionFrom(ctx context.Context, handle, deployment, generation string) error {
	if err := c.noSuspensionBut(ctx, handle, deployment, generation); err != nil {
		return err
	}

	if err := c.removeSnapshot(ctx, handle+"@"+generation); err != nil {
		return err
	}

	// GONE ONLY ON THE LISTING'S WORD, as a view's (RemoveWorkspaceView).
	switch held, err := c.holdsSnapshot(ctx, handle, generation); {
	case err != nil:
		return err
	case held:
		return fmt.Errorf("ceph: the suspension %s of %s is still listed after its removal", generation, handle)
	}

	for _, key := range suspendedKeys {
		if err := c.metaRemove(ctx, handle, key); err != nil {
			return err
		}
	}

	meta, err := c.rawMeta(ctx, handle)
	if err != nil {
		return err
	}

	for _, key := range suspendedKeys {
		if _, ok := meta[key]; ok {
			return fmt.Errorf("ceph: %s still carries %s after its removal", handle, key)
		}
	}

	return nil
}

// snapshotLeftWith answers nil when root, no longer in the pool, took no snapshot generation
// with it: not renamed suspended-<generation>, and no trash entry of its name lists one. A
// listing that cannot be read is could-not-tell.
func (c *Client) snapshotLeftWith(ctx context.Context, root, generation string) error {
	images, err := c.cacheImages(ctx)
	if err != nil {
		return fmt.Errorf("ceph: could not tell where %s went: %w", root, err)
	}

	if slices.Contains(images, root) {
		return fmt.Errorf("ceph: %s is in the pool again, so it is asked again", root)
	}

	if slices.Contains(images, SuspendedPrefix+generation) {
		return fmt.Errorf("ceph: %s was renamed %s%s, so its suspension is complete and is not undone", root,
			SuspendedPrefix, generation)
	}

	entries, err := c.trashEntries(ctx)
	if err != nil {
		return fmt.Errorf("ceph: could not tell whether %s went to the trash with the suspension %s: %w", root,
			generation, err)
	}

	for _, e := range entries {
		if e.Name != root {
			continue
		}

		if err := checkTrashEntryID(e.ID); err != nil {
			return err
		}

		snaps, err := c.claimSnapshots(ctx, "-p", c.cfg.CachePool, "--image-id", e.ID)
		if err != nil {
			return err
		}

		if slices.ContainsFunc(snaps, func(s claimSnapshot) bool { return s.Name == generation }) {
			return fmt.Errorf("ceph: %s is in the trash carrying the suspension %s, which is left for an operator "+
				"(`rbd snap rm --image-id %s -p %s --snap %s`)", root, generation, e.ID, c.cfg.CachePool, generation)
		}
	}

	return nil
}

// RenameSuspension renames root, carrying deployment's suspension generation, to
// suspended-<generation>: only once the suspension is complete, since nothing undoes it. Root
// may still be mapped and open, as PublishRoot's clone is; the kernel keeps the name it mapped,
// so the teardown unmaps it by root's name and then finds no root to discard. A rename already
// made, proved by the pool's listing and the suspended disk's metadata, is answered as made.
func (c *Client) RenameSuspension(ctx context.Context, root, deployment, generation string) error {
	// ONE CLUSTER FOR EVERY STEP (#2369): what it reads and what it changes or removes are answered by the
	// cluster it began on.
	ctx, pinErr := c.pinOperation(ctx)
	if pinErr != nil {
		return pinErr
	}

	if err := checkSuspensionCall(root, deployment, generation); err != nil {
		return err
	}

	from := c.cfg.CachePool + "/" + root
	to := c.cfg.CachePool + "/" + SuspendedPrefix + generation

	done, err := c.renamedTo(ctx, root, SuspendedPrefix+generation, deployment, generation)
	if done || err != nil {
		return err
	}

	if err := c.requireSuspension(ctx, from, deployment, "", generation); err != nil {
		return err
	}

	if held, err := c.holdsSnapshot(ctx, from, generation); err != nil || !held {
		return errors.Join(fmt.Errorf("ceph: %s does not hold the suspension's snapshot %s", from, generation), err)
	}

	if _, renameErr := c.rbdCmd(ctx, false, noBlocklist("rename", from, to)...); renameErr != nil {
		// AN ANSWER LOST IS NOT A RENAME UNMADE: the listing says which.
		if done, err := c.renamedTo(ctx, root, SuspendedPrefix+generation, deployment, generation); !done || err != nil {
			return errors.Join(fmt.Errorf("ceph: rename %s to %s: %w", from, to, renameErr), err)
		}
	}

	return nil
}

// renamedTo answers true when the pool lists to and not from, and to carries deployment's
// suspension generation: a rename from from to to already made. false with no error is from
// listed and to not; anything else (both, neither, to carrying another) is an error.
func (c *Client) renamedTo(ctx context.Context, from, to, deployment, generation string) (bool, error) {
	images, err := c.cacheImages(ctx)
	if err != nil {
		return false, fmt.Errorf("ceph: could not tell whether %s was renamed %s: %w", from, to, err)
	}

	hasFrom, hasTo := slices.Contains(images, from), slices.Contains(images, to)

	switch {
	case hasFrom && !hasTo:
		return false, nil
	case hasFrom && hasTo:
		return false, fmt.Errorf("ceph: the pool lists both %s and %s, so which holds the suspension %s is "+
			"not told", from, to, generation)
	case !hasTo:
		return false, fmt.Errorf("ceph: the pool lists neither %s nor %s, so where the suspension %s is cannot "+
			"be told", from, to, generation)
	}

	if err := c.requireSuspension(ctx, c.cfg.CachePool+"/"+to, deployment, "", generation); err != nil {
		return false, err
	}

	return true, nil
}

// diffClean reports whether nothing was written to handle since its snapshot snap: `rbd diff
// --from-snap` answering exactly `[]` is clean, any other list of extents is not, and anything
// else is could-not-tell.
func (c *Client) diffClean(ctx context.Context, handle, snap string) (bool, error) {
	out, err := c.rbdCmd(ctx, true, "diff", "--from-snap", snap, handle)
	if err != nil {
		return false, fmt.Errorf("ceph: read what was written to %s since %s: %w", handle, snap, err)
	}

	var extents []json.RawMessage
	if err := json.Unmarshal(trimSpace(out), &extents); err != nil || extents == nil {
		return false, fmt.Errorf("ceph: %s did not answer with a json list of what was written to %s since %s",
			c.bin, handle, snap)
	}

	return len(extents) == 0, nil
}

// ResumeRoot gives deployment's suspended disk of generation to its resume's compute: it proves
// the disk is that workspace's suspension and nothing was written to it since its snapshot,
// renames it root, billet-<compute>, maps it here, and answers the device. Asked again after a
// rename it made, it maps the disk only when this host maps none of it, answering the one
// mapping it finds while nothing else has it open, never mapping it twice (mapRoot).
//
// ASKED AGAIN ONLY BEFORE THE RESUMED VMM LOADS: the mapping it answers may already hold what a
// loaded guest wrote, which no later load of the suspension's memory may be given (the caller's
// claim phases hold that).
//
// A MAP THAT FAILS RENAMES THE DISK BACK (ReturnSuspendedRoot), never discards it: a failed
// resume keeps its bytes. One that cannot be renamed back is left under root for the launch's
// own unwind, which asks ReturnSuspendedRoot again.
func (c *Client) ResumeRoot(ctx context.Context, generation, deployment, workspace, root string) (string, error) {
	// ONE CLUSTER FOR EVERY STEP (#2369): what it reads and what it changes or removes are answered by the
	// cluster it began on.
	ctx, pinErr := c.pinOperation(ctx)
	if pinErr != nil {
		return "", pinErr
	}

	if err := checkSuspensionCall(root, deployment, generation); err != nil {
		return "", err
	}

	if !isLeaseID(workspace) {
		return "", fmt.Errorf("ceph: %s does not name a workspace", bounded(workspace))
	}

	suspended := SuspendedPrefix + generation
	from := c.cfg.CachePool + "/" + suspended
	to := c.cfg.CachePool + "/" + root

	renamed, err := c.renamedTo(ctx, suspended, root, deployment, generation)
	if err != nil {
		return "", err
	}

	if renamed {
		if err := c.requireSuspension(ctx, to, deployment, workspace, generation); err != nil {
			return "", err
		}

		mapped, err := c.mappingsOfThisImage(ctx, to, root)
		if err != nil {
			return "", err
		}

		switch len(mapped) {
		case 0:
		case 1:
			// ONLY WHILE THIS HOST'S KERNEL ALONE HAS IT OPEN, as MapWorkspaceVolume answers one.
			if err := c.workspaceVolumeWatchedOnlyBy(ctx, to, []int64{mapped[0].client}); err != nil {
				return "", err
			}

			return "/dev/rbd" + mapped[0].id, nil
		default:
			return "", fmt.Errorf("ceph: %s is mapped here more than once, so which is the resume's is unknown", to)
		}

		if err := c.resumable(ctx, to, generation); err != nil {
			return "", err
		}

		return c.mapResumed(ctx, root, deployment, generation)
	}

	if err := c.requireSuspension(ctx, from, deployment, workspace, generation); err != nil {
		return "", err
	}

	if err := c.resumable(ctx, from, generation); err != nil {
		return "", err
	}

	if _, renameErr := c.rbdCmd(ctx, false, noBlocklist("rename", from, to)...); renameErr != nil {
		if done, err := c.renamedTo(ctx, suspended, root, deployment, generation); !done || err != nil {
			return "", errors.Join(fmt.Errorf("ceph: rename %s to %s: %w", from, to, renameErr), err)
		}
	}

	return c.mapResumed(ctx, root, deployment, generation)
}

// resumable answers nil only when nothing has handle open and nothing was written to it since
// its suspension's snapshot.
func (c *Client) resumable(ctx context.Context, handle, generation string) error {
	if err := c.workspaceVolumeWatchedOnlyBy(ctx, handle, nil); err != nil {
		return err
	}

	switch clean, err := c.diffClean(ctx, handle, generation); {
	case err != nil:
		return err
	case !clean:
		return fmt.Errorf("ceph: %s was written to since its suspension %s, so it is not resumed", handle,
			generation)
	}

	return nil
}

// mapResumed maps root, renamed from a suspension, and on a failure renames it back.
func (c *Client) mapResumed(ctx context.Context, root, deployment, generation string) (string, error) {
	device, err := c.mapRoot(ctx, root)
	if err == nil {
		return device, nil
	}

	if undoErr := c.undo(ctx, func(ctx context.Context) error {
		return c.ReturnSuspendedRoot(ctx, root, deployment, generation)
	}); undoErr != nil {
		return "", fmt.Errorf("%w (and %s could not be renamed back to %s%s, so it is left for the launch's "+
			"unwind: %w)", err, root, SuspendedPrefix, generation, undoErr)
	}

	return "", err
}

// ReturnSuspendedRoot undoes a resume whose guest was never proved running: every mapping of
// root on this host is let go of, never forced, and root is renamed back to
// suspended-<generation>, keeping its snapshot and metadata for a later resume or discard. It
// never discards. Only a root still carrying deployment's suspension generation and its
// snapshot is renamed: one whose resume finished (RemoveResumedSnapshot) is refused. One already
// back, proved by the listing, is answered as made once this host maps nothing of it.
func (c *Client) ReturnSuspendedRoot(ctx context.Context, root, deployment, generation string) error {
	// ONE CLUSTER FOR EVERY STEP (#2369): what it reads and what it changes or removes are answered by the
	// cluster it began on.
	ctx, pinErr := c.pinOperation(ctx)
	if pinErr != nil {
		return pinErr
	}

	if err := checkSuspensionCall(root, deployment, generation); err != nil {
		return err
	}

	suspended := SuspendedPrefix + generation
	from := c.cfg.CachePool + "/" + root
	to := c.cfg.CachePool + "/" + suspended

	back, err := c.renamedTo(ctx, root, suspended, deployment, generation)
	if err != nil {
		return err
	}

	// ALREADY BACK: a mapping left of root's name is let go of only as this disk's, by its id (the
	// kernel keeps the name it mapped through a rename).
	if back {
		mapped, err := c.mappingsOfThisImage(ctx, to, root)
		if err != nil {
			return err
		}

		return c.unmapByName(ctx, from, root, len(mapped))
	}

	if err := c.requireSuspension(ctx, from, deployment, "", generation); err != nil {
		return err
	}

	if held, err := c.holdsSnapshot(ctx, from, generation); err != nil || !held {
		return errors.Join(fmt.Errorf("ceph: %s does not hold the suspension's snapshot %s, so it is not "+
			"renamed back", from, generation), err)
	}

	mapped, err := c.mappingsOfThisImage(ctx, from, root)
	if err != nil {
		return err
	}

	if err := c.unmapByName(ctx, from, root, len(mapped)); err != nil {
		return err
	}

	if err := c.workspaceVolumeWatchedOnlyBy(ctx, from, nil); err != nil {
		return err
	}

	if _, renameErr := c.rbdCmd(ctx, false, noBlocklist("rename", from, to)...); renameErr != nil {
		if done, err := c.renamedTo(ctx, root, suspended, deployment, generation); !done || err != nil {
			return errors.Join(fmt.Errorf("ceph: rename %s back to %s: %w", from, to, renameErr), err)
		}
	}

	return nil
}

// RemoveResumedSnapshot removes the suspension's snapshot of root and its keys once its resumed
// guest is proved running, so the root is an ordinary one again that DiscardRoot may move to the
// trash (which keeps no image with a snapshot). Answers nil only once both are proved gone; a
// root no longer in the pool took no snapshot of generation with it (snapshotLeftWith).
func (c *Client) RemoveResumedSnapshot(ctx context.Context, root, deployment, generation string) error {
	// ONE CLUSTER FOR EVERY STEP (#2369): what it reads and what it removes are answered by the cluster
	// it began on, or nothing is removed.
	ctx, pinErr := c.pinOperation(ctx)
	if pinErr != nil {
		return pinErr
	}

	return c.UnsnapshotSuspension(ctx, root, deployment, generation)
}

// DiscardSuspended removes deployment's suspended disk of generation: its snapshot by its exact
// name, proved gone by the listing, then the disk to the trash, where the purge deletes it. A
// snapshot that cannot be proved gone keeps the disk out of the trash, which would keep it for
// ever (`trash rm` refuses an image with snapshots, exit 39, measured on Ceph 20.2.0). One
// already gone, by the pool's listing and no root disk carrying its stamp, is success; one
// carrying another deployment's or another workspace's suspension, or none, is refused, as is
// one anything has open.
func (c *Client) DiscardSuspended(ctx context.Context, generation, deployment, workspace string) error {
	// ONE CLUSTER FOR EVERY STEP (#2369): what it reads and what it removes are answered by the cluster
	// it began on, or nothing is removed.
	ctx, pinErr := c.pinOperation(ctx)
	if pinErr != nil {
		return pinErr
	}

	if !isLeaseID(generation) || !isLeaseID(workspace) {
		return fmt.Errorf("ceph: %s of %s does not name a workspace's suspension", bounded(generation),
			bounded(workspace))
	}

	if strings.TrimSpace(deployment) == "" {
		return errors.New("ceph: a suspension is always named with the deployment it is for")
	}

	handle := c.cfg.CachePool + "/" + SuspendedPrefix + generation

	switch listed, err := c.imageExists(ctx, handle); {
	case err != nil:
		return fmt.Errorf("ceph: could not tell whether %s is still in the pool: %w", handle, err)
	case !listed:
		// GONE ONLY WHILE NO ROOT CARRIES IT: a resume in flight, or one whose rename back
		// failed, holds the suspension under its compute's name.
		return c.noRootCarries(ctx, generation)
	}

	if err := c.requireSuspension(ctx, handle, deployment, workspace, generation); err != nil {
		return err
	}

	if err := c.workspaceVolumeWatchedOnlyBy(ctx, handle, nil); err != nil {
		return err
	}

	if err := c.removeSnapshot(ctx, handle+"@"+generation); err != nil {
		return err
	}

	switch held, err := c.holdsSnapshot(ctx, handle, generation); {
	case err != nil:
		return err
	case held:
		return fmt.Errorf("ceph: the suspension %s of %s is still listed after its removal, so it is kept out "+
			"of the trash", generation, handle)
	}

	if err := c.recordDiscard(ctx, handle, deployment); err != nil {
		return err
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("trash", "mv", handle)...); err != nil {
		if !isNoSuchFile(err) {
			return fmt.Errorf("ceph: move %s to the trash: %w", handle, err)
		}

		if gone, goneErr := c.goldenGone(ctx, handle); !gone {
			return goneErr
		}

		// GONE FROM ITS NAME IS NOT GONE: a resume may have renamed it meanwhile.
		return c.noRootCarries(ctx, generation)
	}

	return nil
}

// checkVolumeGenerationCall refuses a call naming a volume or a deployment checkWorkspaceCall
// refuses, or a generation that is not one.
func checkVolumeGenerationCall(volume, deployment, generation string) error {
	if err := checkWorkspaceCall(volume, deployment); err != nil {
		return err
	}

	if !isLeaseID(generation) {
		return fmt.Errorf("ceph: %s does not name a suspension's generation", bounded(generation))
	}

	return nil
}

// SnapshotVolumeGeneration takes the suspension's snapshot of deployment's checkout volume,
// suspend-<generation>, in the same hold as its root's. One of the name already there is this
// suspension's own while nothing was written since it, as SnapshotSuspension's is; a failure, or
// one written to since, removes what it may have made.
func (c *Client) SnapshotVolumeGeneration(ctx context.Context, volume, deployment, generation string) error {
	// ONE CLUSTER FOR EVERY STEP (#2369): what it reads and what it changes or removes are answered by the
	// cluster it began on.
	ctx, pinErr := c.pinOperation(ctx)
	if pinErr != nil {
		return pinErr
	}

	if err := checkVolumeGenerationCall(volume, deployment, generation); err != nil {
		return err
	}

	handle := c.cfg.CachePool + "/" + volume

	if err := c.requireWorkspaceOwner(ctx, handle, deployment); err != nil {
		return err
	}

	spec := handle + "@" + volumeSuspendPrefix + generation

	_, err := c.rbdCmd(ctx, false, noBlocklist("snap", "create", spec)...)

	// ONE ALREADY THERE IS THIS PAUSE'S ONLY WHILE NOTHING WAS WRITTEN SINCE IT, as a root's is.
	if isFileExists(err) {
		switch clean, cleanErr := c.diffClean(ctx, handle, volumeSuspendPrefix+generation); {
		case cleanErr != nil:
			err = cleanErr
		case !clean:
			err = fmt.Errorf("ceph: %s already holds the suspension %s with writes since it, so it is not this "+
				"pause's", handle, generation)
		default:
			err = nil
		}
	}

	if err != nil {
		err = fmt.Errorf("ceph: snapshot %s as the suspension %s: %w", handle, generation, err)

		if undoErr := c.undo(ctx, func(ctx context.Context) error { return c.removeSnapshot(ctx, spec) }); undoErr != nil {
			return fmt.Errorf("%w (and the snapshot it may have made could not be removed: %w)", err, undoErr)
		}

		return err
	}

	return nil
}

// VolumeGenerationClean reports whether nothing was written to deployment's checkout volume since
// its suspension's snapshot: what a resume proves before its guest is given the volume again.
func (c *Client) VolumeGenerationClean(ctx context.Context, volume, deployment, generation string) (bool, error) {
	if err := checkVolumeGenerationCall(volume, deployment, generation); err != nil {
		return false, err
	}

	handle := c.cfg.CachePool + "/" + volume

	if err := c.requireWorkspaceOwner(ctx, handle, deployment); err != nil {
		return false, err
	}

	return c.diffClean(ctx, handle, volumeSuspendPrefix+generation)
}

// RemoveVolumeGeneration removes the suspension's snapshot of deployment's checkout volume, once
// its resume's guest is proved running or its generation is discarded, answering nil only once
// the listing shows it gone. A volume the pool no longer holds holds none: a discarded volume's
// snapshots go with it (DiscardWorkspaceVolume).
func (c *Client) RemoveVolumeGeneration(ctx context.Context, volume, deployment, generation string) error {
	// ONE CLUSTER FOR EVERY STEP (#2369): what it reads and what it removes are answered by the cluster
	// it began on, or nothing is removed.
	ctx, pinErr := c.pinOperation(ctx)
	if pinErr != nil {
		return pinErr
	}

	if err := checkVolumeGenerationCall(volume, deployment, generation); err != nil {
		return err
	}

	handle := c.cfg.CachePool + "/" + volume

	switch err := c.requireWorkspaceOwner(ctx, handle, deployment); {
	case errors.Is(err, ErrNoSuchGolden):
		if gone, goneErr := c.goldenGone(ctx, handle); !gone {
			return goneErr
		}

		return nil
	case err != nil:
		return err
	}

	if err := c.removeSnapshot(ctx, handle+"@"+volumeSuspendPrefix+generation); err != nil {
		return err
	}

	switch held, err := c.holdsSnapshot(ctx, handle, volumeSuspendPrefix+generation); {
	case err != nil:
		return err
	case held:
		return fmt.Errorf("ceph: the suspension %s of %s is still listed after its removal", generation, handle)
	}

	return nil
}

// suspendedScanRounds bounds how many listings SuspendedGenerations reads before a disk that
// keeps vanishing between its listing and its reading is could-not-tell.
const suspendedScanRounds = 4

// suspendedChainDepth bounds how many parents a suspended disk's chain is followed through: its
// golden's disk, then the image's generation.
const suspendedChainDepth = 4

// errDiskVanished is a root disk the pool listed whose own metadata rbd then answered ENOENT
// for, which a fresh listing judges; errHolderVanished is a disk known to hold a suspension (a
// suspended disk, or a stamped root) rbd answered ENOENT for at any read, which a fresh listing
// judges too and which is never passed over.
var (
	errDiskVanished   = errors.New("vanished after it was listed")
	errHolderVanished = errors.New("a suspension's disk vanished after it was listed")
)

// SuspendedGenerations lists the generations of image that a suspended workspace's root disk in
// the cache pool is cloned from, through its golden: every suspended-<generation> disk, and every
// root disk, billet-<lease id>, carrying a suspension's metadata (snapshotted, not yet renamed, or
// resumed and not yet woken). Each disk's parents are followed by `rbd info`, a parent in the
// trash by its id, never by `rbd children`, which leaves a child in the trash out.
//
// A resume resolves its kernel through its generation's pairing, which a reap removes with the
// generation; a golden keeps its generation only while it is live (GoldenGenerations), and a
// suspended workspace outlives its golden's reclaim.
//
// IT ERRORS RATHER THAN ANSWERING SHORT. A disk that vanishes between a listing and its reading
// (a root discarded, a suspension renamed either way) is read again from a fresh listing, until a
// listing names no disk left unread; one still listed and still unreadable after
// suspendedScanRounds listings is could-not-tell.
func (c *Client) SuspendedGenerations(ctx context.Context, image string) ([]string, error) {
	name, _, _ := strings.Cut(strings.TrimSpace(image), "@")
	if name == "" {
		return nil, errors.New("ceph: no image to read the suspended generations of")
	}

	held := map[string]bool{}

	err := c.scanSuspensions(ctx, func(disk string) error {
		generation, err := c.suspendedGeneration(ctx, disk, name)
		if generation != "" {
			held[generation] = true
		}

		return err
	})
	if err != nil {
		return nil, err
	}

	generations := make([]string, 0, len(held))
	for generation := range held {
		generations = append(generations, generation)
	}

	slices.Sort(generations)

	return generations, nil
}

// scanSuspensions asks read of every disk the cache pool lists that may hold a suspension (a
// suspended disk, or a root disk), each once, until a listing names none unread. A disk read
// answers errDiskVanished or errHolderVanished for is read again from a fresh listing,
// suspendedScanRounds at most.
//
// A ROOT DISK WHOSE OWN METADATA RBD STILL CANNOT OPEN BY THEN (errDiskVanished) HOLDS NOTHING A
// RESUME COULD USE: opening it opens its parents, so its header or a parent is gone (a removal
// cut short, a clone not yet written), and with them whatever a resume would boot. A disk known
// to hold a suspension (errHolderVanished) is never taken for that: one that stays unreadable is
// could-not-tell, named.
func (c *Client) scanSuspensions(ctx context.Context, read func(disk string) error) error {
	done := map[string]bool{}

	var unread, holders []string

	for range suspendedScanRounds {
		images, err := c.cacheImages(ctx)
		if err != nil {
			return fmt.Errorf("ceph: list the cache pool for its suspended disks: %w", err)
		}

		unread, holders = unread[:0], holders[:0]

		for _, disk := range images {
			if done[disk] || (!isSuspendedName(disk) && checkBuilderClone(disk) != nil) {
				continue
			}

			switch err := read(disk); {
			case errors.Is(err, errHolderVanished):
				holders = append(holders, disk)
			case errors.Is(err, errDiskVanished):
				unread = append(unread, disk)
			case err != nil:
				return err
			default:
				done[disk] = true
			}
		}

		if len(unread) == 0 && len(holders) == 0 {
			return nil
		}
	}

	if len(holders) > 0 {
		return fmt.Errorf("ceph: %s stayed listed and unreadable through %d listings, so what it holds could not "+
			"be told", strings.Join(holders, ", "), suspendedScanRounds)
	}

	return nil
}

// noRootCarries answers nil only when no disk in the cache pool carries the suspension
// generation, read as scanSuspensions reads them: suspended-<generation> back in the pool (a
// resume's unwind renaming it back meanwhile), a root stamped with it, or a root stamped partway
// whose snapshot of it is still listed. A root whose own metadata rbd cannot open holds nothing a
// resume could use, as scanSuspensions passes it over.
func (c *Client) noRootCarries(ctx context.Context, generation string) error {
	var carriers []string

	err := c.scanSuspensions(ctx, func(disk string) error {
		if isSuspendedName(disk) {
			if disk == SuspendedPrefix+generation {
				carriers = append(carriers, disk)
			}

			return nil
		}

		handle := c.cfg.CachePool + "/" + disk

		meta, err := c.rawMeta(ctx, handle)

		switch {
		case errors.Is(err, ErrNoSuchGolden):
			return errDiskVanished
		case err != nil:
			return err
		case meta[suspendedGenerationKey] == generation:
			carriers = append(carriers, disk)
		case stamped(meta) && meta[suspendedGenerationKey] == "":
			held, err := c.holdsSnapshot(ctx, handle, generation)
			if err != nil && isNoSuchFile(err) {
				return errHolderVanished
			}

			if held {
				carriers = append(carriers, disk)
			}

			return err
		}

		return nil
	})
	if err != nil {
		return err
	}

	if len(carriers) > 0 {
		return fmt.Errorf("ceph: the suspension %s is carried by %s, so it is not discarded", generation,
			strings.Join(carriers, ", "))
	}

	return nil
}

// stamped reports whether metadata carries any key of a suspension's stamp: a whole one, or one a
// write or a removal left partway, either of which may still hold its generation.
func stamped(meta map[string]string) bool {
	for key := range meta {
		if strings.HasPrefix(key, suspendedMetaPrefix) {
			return true
		}
	}

	return false
}

// suspendedGeneration answers the generation of image that disk is cloned from when disk holds a
// suspension (suspended-<generation>, or a root carrying a suspension's metadata), "" when it is
// not one or not cloned from image, errDiskVanished when rbd answers ENOENT for a root's own
// metadata, and errHolderVanished for an ENOENT at any read once disk is known to hold one.
func (c *Client) suspendedGeneration(ctx context.Context, disk, image string) (string, error) {
	handle := c.cfg.CachePool + "/" + disk

	if !isSuspendedName(disk) {
		meta, err := c.rawMeta(ctx, handle)
		if err != nil {
			if errors.Is(err, ErrNoSuchGolden) {
				return "", errDiskVanished
			}

			return "", err
		}

		// ANY KEY KEEPS ITS GENERATION: a stamp partway through its write or its removal is still a
		// suspension's, which only a resume or a discard reads strictly.
		if !stamped(meta) {
			return "", nil
		}
	}

	selector := []string{handle}

	for range suspendedChainDepth {
		out, err := c.rbdCmd(ctx, true, append([]string{"info"}, selector...)...)
		if err != nil {
			if isNoSuchFile(err) {
				return "", errHolderVanished
			}

			return "", fmt.Errorf("ceph: read the parent of %s: %w", strings.Join(selector, " "), err)
		}

		var info struct {
			Parent *struct {
				Pool      string `json:"pool"`
				Namespace string `json:"pool_namespace"`
				Image     string `json:"image"`
				ID        string `json:"id"`
				Snapshot  string `json:"snapshot"`
				Trash     bool   `json:"trash"`
			} `json:"parent"`
		}

		if err := json.Unmarshal(out, &info); err != nil {
			return "", fmt.Errorf("ceph: %s did not describe %s as json", c.bin, strings.Join(selector, " "))
		}

		p := info.Parent

		switch {
		// FLATTENED, OR NEVER A CLONE: it reads no generation.
		case p == nil:
			return "", nil
		case p.Image == "" || p.Snapshot == "" || p.Namespace != "":
			return "", fmt.Errorf("ceph: %s names a parent that is not whole", strings.Join(selector, " "))
		case p.Pool == c.cfg.ImagePool:
			if p.Image == image {
				return p.Snapshot, nil
			}

			return "", nil
		case p.Pool != c.cfg.CachePool:
			return "", fmt.Errorf("ceph: %s is cloned from %s/%s, a pool billet keeps no golden in",
				strings.Join(selector, " "), bounded(p.Pool), bounded(p.Image))
		case p.Trash:
			if err := checkTrashEntryID(p.ID); err != nil {
				return "", err
			}

			selector = []string{"-p", c.cfg.CachePool, "--image-id", p.ID}
		default:
			if err := checkCloneName(p.Image); err != nil {
				return "", err
			}

			selector = []string{c.cfg.CachePool + "/" + p.Image}
		}
	}

	return "", fmt.Errorf("ceph: %s is more than %d clones from an image's generation", handle, suspendedChainDepth)
}

// suspensionVerdict judges a cache image no other verdict names, for the orphan report: a
// suspended disk, or a root disk carrying a suspension's metadata, is OrphanSuspended with its
// workspace; any other is "". A disk gone by the pool's listing is OrphanGone; one that cannot be
// read is OrphanUnknown.
func (c *Client) suspensionVerdict(ctx context.Context, name string) (OrphanVerdict, string, error) {
	if rootDisk := checkBuilderClone(name) == nil; !rootDisk && !isSuspendedName(name) {
		return "", "", nil
	}

	handle := c.cfg.CachePool + "/" + name

	meta, err := c.rawMeta(ctx, handle)

	switch {
	// A ROOT DISK RBD CANNOT OPEN STAYS FOREIGN, as before: it holds nothing a resume could use
	// (scanSuspensions), and is never a candidate.
	case errors.Is(err, ErrNoSuchGolden) && !isSuspendedName(name):
		return "", "", nil
	case errors.Is(err, ErrNoSuchGolden):
		if gone, goneErr := c.goldenGone(ctx, handle); gone {
			return OrphanGone, "", nil
		} else if goneErr != nil {
			return OrphanUnknown, "", goneErr
		}

		return OrphanUnknown, "", err
	case err != nil:
		return OrphanUnknown, "", err
	case stamped(meta):
		// THE WORKSPACE AS THE STAMP SAYS IT, when it says one billet writes.
		workspace := meta[suspendedWorkspaceKey]
		if !isLeaseID(workspace) {
			workspace = ""
		}

		return OrphanSuspended, workspace, nil
	case isSuspendedName(name):
		return OrphanUnknown, "", fmt.Errorf("ceph: %s carries no suspension's metadata", handle)
	}

	return "", "", nil
}

// rootTrashName reports whether a trash entry is a root disk's, which the purge deletes and
// counts in rootPurges, so a golden held for the clones reading it is asked about again once
// one goes: a root disk, billet-<...>, or a suspended one, exactly suspended-<generation>, never
// through a claim (#1282), whose names a suspended disk's never take.
func rootTrashName(name string) bool {
	return strings.HasPrefix(name, "billet-") || isSuspendedName(name)
}
