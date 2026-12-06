package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/provider"
)

const theSuspension = "5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a"

func (d *fakeDisk) suspensionCall(call string) error {
	d.suspensionCalls = append(d.suspensionCalls, call)

	if d.suspended == nil {
		d.suspended = map[string]string{}
	}

	return d.suspensionErr
}

func (d *fakeDisk) calledSuspensions() []string {
	d.mu.Lock()
	defer d.mu.Unlock()

	return slices.Clone(d.suspensionCalls)
}

func (d *fakeDisk) stamp(disk, generation string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.suspended == nil {
		d.suspended = map[string]string{}
	}

	d.suspended[disk] = generation
}

func (d *fakeDisk) stampOf(disk string) string {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.suspended[disk]
}

func (d *fakeDisk) SnapshotSuspension(_ context.Context, root, deployment, workspace, generation string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.suspensionCall("snapshot " + root + " " + generation); err != nil {
		return err
	}

	d.suspended[root] = generation

	return nil
}

func (d *fakeDisk) UnsnapshotSuspension(_ context.Context, root, deployment, generation string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.suspensionCall("unsnapshot " + root + " " + generation); err != nil {
		return err
	}

	if d.suspended[root] == generation {
		delete(d.suspended, root)
	}

	return nil
}

func (d *fakeDisk) RenameSuspension(_ context.Context, root, deployment, generation string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.suspensionCall("rename " + root + " " + generation); err != nil {
		return err
	}

	switch {
	case d.suspended[root] == generation:
		delete(d.suspended, root)
		d.suspended[suspendedPrefix+generation] = generation
	case d.suspended[suspendedPrefix+generation] != generation:
		return fmt.Errorf("the fake store holds no suspension %s of %s", generation, root)
	}

	return nil
}

func (d *fakeDisk) ResumeRoot(_ context.Context, generation, deployment, workspace, root string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.suspensionCall("resume " + generation + " " + root); err != nil {
		return "", err
	}

	delete(d.suspended, suspendedPrefix+generation)
	d.suspended[root] = generation

	return d.device, nil
}

func (d *fakeDisk) ReturnSuspendedRoot(_ context.Context, root, deployment, generation string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.suspensionCall("return " + root + " " + generation); err != nil {
		return err
	}

	if d.suspended[root] == generation {
		delete(d.suspended, root)
		d.suspended[suspendedPrefix+generation] = generation
	}

	return nil
}

func (d *fakeDisk) RemoveResumedSnapshot(_ context.Context, root, deployment, generation string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.suspensionCall("unresume " + root + " " + generation); err != nil {
		return err
	}

	if d.suspended[root] == generation {
		delete(d.suspended, root)
	}

	return nil
}

func (d *fakeDisk) DiscardSuspended(_ context.Context, generation, deployment string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.suspensionCall("discard " + generation); err != nil {
		return err
	}

	delete(d.suspended, suspendedPrefix+generation)

	return nil
}

func (d *fakeDisk) SnapshotVolumeGeneration(_ context.Context, volume, deployment, generation string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.suspensionCall("snapshot-volume " + volume + " " + generation)
}

func (d *fakeDisk) VolumeGenerationClean(_ context.Context, volume, deployment, generation string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return true, d.suspensionCall("clean " + volume + " " + generation)
}

func (d *fakeDisk) RemoveVolumeGeneration(_ context.Context, volume, deployment, generation string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.suspensionCall("unsnapshot-volume " + volume + " " + generation)
}

var _ WorkspaceSuspensions = (*fakeDisk)(nil)

// suspendedHarness is a workspace launched on a node that keeps generations and makes
// scratch, its root stamped with theSuspension as a suspension's snapshot would leave it,
// and its jail's record changed by mark.
func suspendedHarness(t *testing.T, mark func(res *resources)) *harness {
	t.Helper()

	h, _ := checkoutHarness(t)
	h.p.generationsDir, h.p.scratchDir = t.TempDir(), t.TempDir()
	want := publishWorkspaceGolden(t, h)

	if _, err := launchWorkspace(t, h, aCheckoutSpec(t), want); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	h.disk.stamp(theInstance, theSuspension)

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	mark(&res)

	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	return h
}

// aGenerationRecord is a whole record of theSuspension of h's workspace, whose proof is its
// jail's own.
func aGenerationRecord(t *testing.T, h *harness) generationRecord {
	t.Helper()

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatal(err)
	}

	names := generationNames(theLease, theWorkspaceID, theSuspension)

	return generationRecord{
		Format: generationRecordFormat, Deployment: h.p.owner, Workspace: theWorkspaceID, Generation: theSuspension,
		Source: theLease,
		Host: compatibility{Fingerprint: "sha256:fp", StateDigest: "sha256:state", MemoryDigest: "sha256:memory",
			Image: "ubuntu@g20261101000000", VCPUs: 2, Memory: 1 << 30},
		RootSnap: names.rootSnap, Suspended: names.suspended, Volume: names.volume, VolumeSnap: names.volumeSnap,
		Network: workspaceRecord{WorkspaceID: theWorkspaceID}, Unique: res.Unique,
	}
}

// A TEARDOWN GIVES A ROOT WHAT ITS SUSPENSION'S RECORDS SAY, AND NEVER THE TRASH WHILE IT CARRIES
// ONE (#514): a suspension whose record is durable is renamed, finished, before the old name is
// let go of; one never complete has its snapshots removed first; a resume never proved running
// gives its disk back to its suspension and discards nothing; one proved running has its
// suspension's snapshots removed first. A disk the fake store holds stamped refuses a discard,
// so a teardown that reached one fails.
func TestATeardownGivesARootWhatItsSuspensionSays(t *testing.T) {
	t.Parallel()

	volume := workspaceVolumePrefix + theWorkspaceID

	for name, tc := range map[string]struct {
		mark     func(res *resources)
		complete bool
		calls    []string
		// discarded says the root's name was let go of by a discard; kept is the
		// suspended disk left holding the generation.
		discarded, kept bool
	}{
		"a suspension complete": {
			mark: func(res *resources) {
				res.Suspend = &suspendRecord{Workspace: theWorkspaceID, Generation: theSuspension, Phase: suspendCaptured}
			},
			complete: true, calls: []string{"rename " + theInstance + " " + theSuspension}, discarded: true, kept: true,
		},
		"a suspension never complete": {
			mark: func(res *resources) {
				res.Suspend = &suspendRecord{Workspace: theWorkspaceID, Generation: theSuspension, Phase: suspendCaptured}
			},
			calls: []string{
				"unsnapshot " + theInstance + " " + theSuspension, "unsnapshot-volume " + volume + " " + theSuspension,
			},
			discarded: true,
		},
		"a resume never woken": {
			mark: func(res *resources) {
				res.ResumedFrom = &resumedRecord{Workspace: theWorkspaceID, Generation: theSuspension}
			},
			calls: []string{"return " + theInstance + " " + theSuspension}, kept: true,
		},
		"a resume woken": {
			mark: func(res *resources) {
				res.ResumedFrom = &resumedRecord{Workspace: theWorkspaceID, Generation: theSuspension, Woken: true}
			},
			calls: []string{
				"unresume " + theInstance + " " + theSuspension, "unsnapshot-volume " + volume + " " + theSuspension,
			},
			discarded: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := suspendedHarness(t, tc.mark)

			if tc.complete {
				if _, err := h.p.prepareGenerationDir(theWorkspaceID, theSuspension); err != nil {
					t.Fatal(err)
				}

				if _, err := h.p.writeGenerationRecord(aGenerationRecord(t, h)); err != nil {
					t.Fatal(err)
				}
			}

			if teardown, err := h.p.Destroy(t.Context(), theInstance); err != nil || teardown != provider.TeardownStopped {
				t.Fatalf("Destroy = %v, %v", teardown, err)
			}

			if got := h.disk.calledSuspensions(); !slices.Equal(got, tc.calls) {
				t.Errorf("the store was asked %q, want %q", got, tc.calls)
			}

			if discarded := slices.Contains(h.disk.discards(), theInstance); discarded != tc.discarded {
				t.Errorf("the root's name was discarded: %t, want %t", discarded, tc.discarded)
			}

			if kept := h.disk.stampOf(suspendedPrefix+theSuspension) == theSuspension; kept != tc.kept {
				t.Errorf("the suspended disk holds the generation: %t, want %t", kept, tc.kept)
			}

			if h.disk.stampOf(theInstance) != "" {
				t.Error("the root still carries the suspension after its teardown")
			}
		})
	}
}

// A ROOT WHOSE SUSPENSION CANNOT BE JUDGED IS KEPT, ITS JAIL WITH IT: a record that cannot be
// read says nothing of whether the suspension is complete, and a store that refuses a step is
// asked again by a later Destroy.
func TestARootWhoseSuspensionCannotBeJudgedIsKept(t *testing.T) {
	t.Parallel()

	suspend := func(res *resources) {
		res.Suspend = &suspendRecord{Workspace: theWorkspaceID, Generation: theSuspension, Phase: suspendCaptured}
	}

	h := suspendedHarness(t, suspend)
	h.p.generationsDir = ""

	if teardown, err := h.p.Destroy(t.Context(), theInstance); err == nil || teardown != provider.TeardownRequested {
		t.Errorf("Destroy with no generations to read = %v, %v, want the root kept", teardown, err)
	}

	if _, err := os.Stat(h.p.jailFor(theInstance).dir()); err != nil {
		t.Errorf("the jail that names the suspension was removed: %v", err)
	}

	if slices.Contains(h.disk.discards(), theInstance) {
		t.Error("a root whose suspension could not be judged was discarded")
	}

	refused := suspendedHarness(t, func(res *resources) {
		res.ResumedFrom = &resumedRecord{Workspace: theWorkspaceID, Generation: theSuspension}
	})

	refused.disk.mu.Lock()
	refused.disk.suspensionErr = errors.New("ceph: rename refused")
	refused.disk.mu.Unlock()

	if _, err := refused.p.Destroy(t.Context(), theInstance); err == nil {
		t.Error("a resume's root the store would not give back was answered let go of")
	}

	if _, err := os.Stat(refused.p.jailFor(theInstance).dir()); err != nil {
		t.Errorf("the jail of a root not given back was removed: %v", err)
	}

	refused.disk.mu.Lock()
	refused.disk.suspensionErr = nil
	refused.disk.mu.Unlock()

	if teardown, err := refused.p.Destroy(t.Context(), theInstance); err != nil || teardown != provider.TeardownStopped {
		t.Errorf("Destroy asked again = %v, %v", teardown, err)
	}

	if refused.disk.stampOf(suspendedPrefix+theSuspension) != theSuspension {
		t.Error("the root asked again was not given back to its suspension")
	}

	other := suspendedHarness(t, func(res *resources) {
		res.Suspend = &suspendRecord{Workspace: "ffffffffffffffffffffffffffffffff", Generation: theSuspension,
			Phase: suspendBegun}
	})

	if _, err := other.p.Destroy(t.Context(), theInstance); err == nil || len(other.disk.calledSuspensions()) != 0 {
		t.Errorf("a record of another workspace's suspension = %v, asked %q", err, other.disk.calledSuspensions())
	}
}

// A SCRATCH IS REMOVED BY ITS OWN NAMES ONCE ITS VMM IS GONE, AND A RECORD NAMING ANOTHER'S IS
// REFUSED: the file under the node's scratch directory goes, and a record whose names are not
// this compute's keeps the jail.
func TestAScratchIsRemovedByItsOwnNames(t *testing.T) {
	t.Parallel()

	h := suspendedHarness(t, func(res *resources) {})

	scratch, err := h.p.scratchFor(theInstance)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(scratch.File, []byte("ciphertext"), 0o600); err != nil {
		t.Fatal(err)
	}

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.Scratch = &scratch
	h.disk.stamp(theInstance, "")

	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if _, err := os.Stat(scratch.File); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the scratch file is still there after its VMM's teardown: %v", err)
	}

	other := suspendedHarness(t, func(res *resources) {
		res.Scratch = &scratchRecord{File: filepath.Join(os.TempDir(), "not-this-one.img"),
			Mapper: scratchMapperPrefix + theLease}
	})
	other.disk.stamp(theInstance, "")

	if _, err := other.p.Destroy(t.Context(), theInstance); err == nil ||
		!strings.Contains(err.Error(), "not its own") {
		t.Errorf("a record naming another scratch = %v, want it refused", err)
	}
}
