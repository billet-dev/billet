package ceph

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// resumed is a fake and client whose suspension was taken, renamed and resumed as testResumeRoot,
// mapped here.
func resumed(t *testing.T) (*suspendFake, *Client) {
	t.Helper()

	f := newSuspendFake(t)
	c := suspendClient(t, f)

	f.suspended(t, c)

	if _, err := c.ResumeRoot(t.Context(), testSuspension, testDeployment, testWorkspaceID, testResumeRoot); err != nil {
		t.Fatal(err)
	}

	return f, c
}

// unmapAll lets go of every fake mapping of name, as a stopped VMM's teardown would.
func (f *suspendFake) unmapAll(t *testing.T, name string) {
	t.Helper()

	for _, id := range f.kernel(name) {
		if err := os.RemoveAll(filepath.Join(f.sysfs, "bus", "rbd", "devices", id)); err != nil {
			t.Fatal(err)
		}
	}
}

// NOTHING ANOTHER CLIENT HAS OPEN IS RESUMED, DISCARDED OR RENAMED BACK, AND A ROOT THIS HOST STILL
// MAPS IS LET GO OF BEFORE ITS UNWIND ASKS WHO WATCHES IT: a resume of a watched suspension is
// refused unrenamed; a discard while the suspended VMM's mapping is still held, or another client
// watches, is refused with nothing trashed; an unwind another client watches keeps the root.
func TestNothingOpenElsewhereIsResumedDiscardedOrReturned(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)

	f.mapAs(testSuspendRoot, "root1")
	f.suspended(t, c)

	if err := c.DiscardSuspended(t.Context(), testSuspension, testDeployment, testWorkspaceID); err == nil || len(f.trash) != 0 ||
		!slices.Equal(f.images[testSuspendedDisk].snaps, []string{testSuspension}) {
		t.Errorf("a discard while the old root's mapping is held = %v, trash %v", err, f.trash)
	}

	f.unmapAll(t, testSuspendRoot)
	f.watched[testSuspendedDisk] = true

	if _, err := c.ResumeRoot(t.Context(), testSuspension, testDeployment, testWorkspaceID, testResumeRoot); err == nil ||
		f.images[testSuspendedDisk] == nil {
		t.Errorf("a resume of a suspension another client watches = %v, the pool %v", err, f.images)
	}

	if err := c.DiscardSuspended(t.Context(), testSuspension, testDeployment, testWorkspaceID); err == nil || len(f.trash) != 0 {
		t.Errorf("a discard of a suspension another client watches = %v, trash %v", err, f.trash)
	}

	f, c = resumed(t)
	f.watched[testResumeRoot] = true

	if _, err := c.ResumeRoot(t.Context(), testSuspension, testDeployment, testWorkspaceID,
		testResumeRoot); err == nil {
		t.Error("a resume asked again of a root another client also has open was answered its mapping")
	}

	if err := c.ReturnSuspendedRoot(t.Context(), testResumeRoot, testDeployment, testSuspension); err == nil ||
		f.images[testResumeRoot] == nil {
		t.Errorf("an unwind of a root another client watches = %v, the pool %v", err, f.images)
	}
}

// A RENAME THAT FAILS IS ANSWERED AS ONE, AND ONE WHOSE ANSWER WAS LOST AS MADE, in every call that
// renames: the suspension's, the resume's and the unwind's.
func TestEveryRenameIsJudgedByTheListing(t *testing.T) {
	t.Parallel()

	refused := errors.New("rbd: rename error: (110) Connection timed out")

	f := newSuspendFake(t)
	c := suspendClient(t, f)

	if err := c.SnapshotSuspension(t.Context(), testSuspendRoot, testDeployment, testWorkspaceID,
		testSuspension); err != nil {
		t.Fatal(err)
	}

	f.failOn["rename"] = refused

	if err := c.RenameSuspension(t.Context(), testSuspendRoot, testDeployment, testSuspension); err == nil ||
		f.images[testSuspendRoot] == nil || f.images[testSuspendedDisk] != nil {
		t.Errorf("a suspension's rename that failed = %v, the pool %v", err, f.images)
	}

	f, c = resumed(t)
	f.failOn["rename"] = refused

	if err := c.ReturnSuspendedRoot(t.Context(), testResumeRoot, testDeployment, testSuspension); err == nil ||
		f.images[testResumeRoot] == nil || f.images[testSuspendedDisk] != nil {
		t.Errorf("an unwind's rename that failed = %v, the pool %v", err, f.images)
	}

	f.loseRename = true

	if err := c.ReturnSuspendedRoot(t.Context(), testResumeRoot, testDeployment, testSuspension); err != nil ||
		f.images[testSuspendedDisk] == nil {
		t.Errorf("an unwind whose rename's answer was lost = %v, the pool %v", err, f.images)
	}

	f.loseRename = true

	if _, err := c.ResumeRoot(t.Context(), testSuspension, testDeployment, testWorkspaceID,
		testResumeRoot); err != nil || f.images[testResumeRoot] == nil || len(f.kernel(testResumeRoot)) != 1 {
		t.Errorf("a resume whose rename's answer was lost = %v, the pool %v, mapped %v", err, f.images,
			f.kernel(testResumeRoot))
	}
}

// AN ABORT NEVER UNDOES A SUSPENSION THAT WAS RENAMED, OR ONE THE TRASH STILL HOLDS: the root is no
// longer in the pool, so whether its snapshot went with it is the listing's and the trash's to say.
func TestAnAbortDoesNotUndoARenamedOrTrashedSuspension(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)

	f.suspended(t, c)

	if err := c.UnsnapshotSuspension(t.Context(), testSuspendRoot, testDeployment, testSuspension); err == nil {
		t.Error("an abort after the rename was answered undone")
	}

	if disk := f.images[testSuspendedDisk]; !slices.Equal(disk.snaps, []string{testSuspension}) ||
		disk.meta[suspendedGenerationKey] != testSuspension {
		t.Errorf("an abort after the rename left the disk %+v", disk)
	}

	f = newSuspendFake(t)
	c = suspendClient(t, f)

	if err := c.SnapshotSuspension(t.Context(), testSuspendRoot, testDeployment, testWorkspaceID,
		testSuspension); err != nil {
		t.Fatal(err)
	}

	root := f.images[testSuspendRoot]
	delete(f.images, testSuspendRoot)
	f.trash["t-root1"] = root

	if err := c.UnsnapshotSuspension(t.Context(), testSuspendRoot, testDeployment, testSuspension); err == nil {
		t.Error("an abort of a root in the trash carrying its snapshot was answered undone")
	}

	root.snaps = nil

	if err := c.UnsnapshotSuspension(t.Context(), testSuspendRoot, testDeployment, testSuspension); err != nil {
		t.Errorf("an abort of a root in the trash carrying nothing = %v", err)
	}
}

// A STAMP IS ANOTHER'S BY ITS DEPLOYMENT AS BY ITS GENERATION: a suspension over it, an abort or a
// resume's last step removing it, and a rename found made under it are each refused, the stamp and
// snapshot kept.
func TestAnotherDeploymentsStampIsNeitherTakenNorRemoved(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)
	root := f.images[testSuspendRoot]
	root.meta[suspendedDeploymentKey] = "dep-b"

	if err := c.SnapshotSuspension(t.Context(), testSuspendRoot, testDeployment, testWorkspaceID,
		testSuspension); err == nil || len(root.snaps) != 0 {
		t.Errorf("a suspension over another deployment's stamp = %v, snapshots %v", err, root.snaps)
	}

	f, c = resumed(t)

	if err := c.RemoveResumedSnapshot(t.Context(), testResumeRoot, "dep-b", testSuspension); err == nil ||
		!slices.Equal(f.images[testResumeRoot].snaps, []string{testSuspension}) ||
		f.images[testResumeRoot].meta[suspendedDeploymentKey] != testDeployment {
		t.Errorf("another deployment's removal = %v, left %+v", err, f.images[testResumeRoot])
	}

	f = newSuspendFake(t)
	c = suspendClient(t, f)
	f.suspended(t, c)
	f.images[testSuspendedDisk].meta[suspendedGenerationKey] = "dddddddddddddddddddddddddddddddd"

	if err := c.RenameSuspension(t.Context(), testSuspendRoot, testDeployment, testSuspension); err == nil {
		t.Error("a rename found made under another suspension's stamp was answered made")
	}
}

// THE STAMP OUTLIVES THE SNAPSHOT, AND A STAMP THAT DOES NOT READ BACK TAKES NOTHING: a removal whose
// snapshot stays keeps the stamp naming it, and a suspension whose write did not land leaves no
// snapshot and no key.
func TestTheStampOutlivesTheSnapshotAndReadsBack(t *testing.T) {
	t.Parallel()

	f, c := resumed(t)
	f.stickySnap = true

	if err := c.RemoveResumedSnapshot(t.Context(), testResumeRoot, testDeployment, testSuspension); err == nil {
		t.Error("a snapshot still listed was answered removed")
	}

	if root := f.images[testResumeRoot]; !slices.Equal(root.snaps, []string{testSuspension}) ||
		root.meta[suspendedGenerationKey] != testSuspension {
		t.Errorf("a removal whose snapshot stayed left %+v, want the stamp naming it", root)
	}

	f = newSuspendFake(t)
	c = suspendClient(t, f)
	f.dropMetaSet = suspendedWorkspaceKey

	if err := c.SnapshotSuspension(t.Context(), testSuspendRoot, testDeployment, testWorkspaceID,
		testSuspension); err == nil {
		t.Error("a suspension whose stamp did not land was answered taken")
	}

	if root := f.images[testSuspendRoot]; len(root.snaps) != 0 || len(root.meta) != 0 {
		t.Errorf("a suspension whose stamp did not land left %+v", root)
	}
}

// A RESUME ASKED AGAIN AFTER ITS RENAME IS ITS OWN WORKSPACE'S AND UNWRITTEN, AND MAPPED ONCE: asked for
// another workspace it is refused; unmapped and written to since, it is refused unmapped; mapped
// twice here, which mapping is the resume's is not told.
func TestAResumeAskedAgainIsStillJudged(t *testing.T) {
	t.Parallel()

	f, c := resumed(t)
	f.unmapAll(t, testResumeRoot)

	if _, err := c.ResumeRoot(t.Context(), testSuspension, testDeployment, "ffffffffffffffffffffffffffffffff",
		testResumeRoot); err == nil || len(f.kernel(testResumeRoot)) != 0 {
		t.Errorf("another workspace's resume asked after the rename = %v, mapped %v", err, f.kernel(testResumeRoot))
	}

	f.written[testResumeRoot] = true

	if _, err := c.ResumeRoot(t.Context(), testSuspension, testDeployment, testWorkspaceID,
		testResumeRoot); err == nil || len(f.kernel(testResumeRoot)) != 0 {
		t.Errorf("a resume asked again of a root written to = %v, mapped %v", err, f.kernel(testResumeRoot))
	}

	f.written[testResumeRoot] = false

	if _, err := c.ResumeRoot(t.Context(), testSuspension, testDeployment, testWorkspaceID,
		testResumeRoot); err != nil || len(f.kernel(testResumeRoot)) != 1 {
		t.Errorf("a resume asked again unmapped = %v, mapped %v; want it mapped once", err, f.kernel(testResumeRoot))
	}

	f.mapAs(testResumeRoot, f.images[testResumeRoot].id)

	if _, err := c.ResumeRoot(t.Context(), testSuspension, testDeployment, testWorkspaceID,
		testResumeRoot); err == nil {
		t.Error("a resume mapped twice here was answered one of them")
	}
}

// AN UNWIND RENAMES BACK ONLY A ROOT HOLDING ITS SNAPSHOT, AND ONE ALREADY BACK STILL LETS GO OF A
// MAPPING LEFT UNDER THE ROOT'S NAME, by the image's id.
func TestAnUnwindNeedsTheSnapshotAndLetsGoOfWhatIsLeft(t *testing.T) {
	t.Parallel()

	f, c := resumed(t)
	root := f.images[testResumeRoot]
	root.snaps = nil

	if err := c.ReturnSuspendedRoot(t.Context(), testResumeRoot, testDeployment, testSuspension); err == nil ||
		f.images[testResumeRoot] == nil {
		t.Errorf("an unwind of a root without its snapshot = %v, the pool %v", err, f.images)
	}

	f, c = resumed(t)

	if err := c.ReturnSuspendedRoot(t.Context(), testResumeRoot, testDeployment, testSuspension); err != nil {
		t.Fatal(err)
	}

	f.mapAs(testResumeRoot, f.images[testSuspendedDisk].id)

	if err := c.ReturnSuspendedRoot(t.Context(), testResumeRoot, testDeployment, testSuspension); err != nil ||
		len(f.kernel(testResumeRoot)) != 0 {
		t.Errorf("an unwind already back with a mapping left = %v, mapped %v", err, f.kernel(testResumeRoot))
	}
}

// A CHECKOUT'S SUSPENSION IS REMOVED FROM A LIVE VOLUME ONLY ON THE LISTING'S WORD, AND ONLY ITS
// DEPLOYMENT READS OR REMOVES IT.
func TestACheckoutsSuspensionIsRemovedOnProofByItsDeployment(t *testing.T) {
	t.Parallel()

	f := newSuspendFake(t)
	c := suspendClient(t, f)
	volume := f.images[testWorkspaceVolume]

	if err := c.SnapshotVolumeGeneration(t.Context(), testWorkspaceVolume, testDeployment, testSuspension); err != nil {
		t.Fatal(err)
	}

	if _, err := c.VolumeGenerationClean(t.Context(), testWorkspaceVolume, "dep-b", testSuspension); err == nil {
		t.Error("another deployment read whether the volume is clean")
	}

	if err := c.RemoveVolumeGeneration(t.Context(), testWorkspaceVolume, "dep-b", testSuspension); err == nil ||
		len(volume.snaps) != 1 {
		t.Errorf("another deployment's removal = %v, snapshots %v", err, volume.snaps)
	}

	f.stickySnap = true

	if err := c.RemoveVolumeGeneration(t.Context(), testWorkspaceVolume, testDeployment, testSuspension); err == nil {
		t.Error("a volume's suspension still listed was answered removed")
	}

	f.stickySnap = false

	if err := c.RemoveVolumeGeneration(t.Context(), testWorkspaceVolume, testDeployment, testSuspension); err != nil ||
		len(volume.snaps) != 0 {
		t.Errorf("a volume's suspension's removal = %v, snapshots %v", err, volume.snaps)
	}
}

// A VERIFIED GENERATION A SUSPENSION IS CLONED FROM IS KEPT AS VERIFICATION KEEPS IT, counted among
// its contract's rollbacks, so the suspension's reason only keeps what would otherwise go.
func TestASuspensionsReasonKeepsOnlyWhatWouldGo(t *testing.T) {
	t.Parallel()

	gen := Generation{Name: "g20261101000000"}
	plan := PlanReap([]Generation{gen}, map[string]bool{gen.Name: true}, map[string]string{},
		Retention{Keep: 1, Suspended: []string{gen.Name}})

	if len(plan) != 1 || plan[0].Reason == suspendedReason || plan[0].Reason == "" {
		t.Errorf("a verified generation a suspension is cloned from was planned %+v, want verification's reason",
			plan)
	}
}
