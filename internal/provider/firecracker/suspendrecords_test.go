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

	for prefix, err := range d.suspensionFails {
		if strings.HasPrefix(call, prefix) {
			return err
		}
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

	if err := d.suspensionCall("snapshot " + root + " " + deployment + " " + generation); err != nil {
		return err
	}

	d.suspended[root] = generation

	return nil
}

func (d *fakeDisk) UnsnapshotSuspension(_ context.Context, root, deployment, generation string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.suspensionCall("unsnapshot " + root + " " + deployment + " " + generation); err != nil {
		return err
	}

	// ANOTHER GENERATION'S STAMP IS REFUSED, as the store refuses it (ceph's noSuspensionBut).
	switch held, ok := d.suspended[root]; {
	case ok && held != generation:
		return fmt.Errorf("the fake store's %s is stamped with suspension %s, not %s", root, held, generation)
	case ok:
		delete(d.suspended, root)
	}

	return nil
}

func (d *fakeDisk) RenameSuspension(_ context.Context, root, deployment, generation string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.suspensionCall("rename " + root + " " + deployment + " " + generation); err != nil {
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

	if err := d.suspensionCall("resume " + generation + " " + deployment + " " + workspace + " " + root); err != nil {
		return "", err
	}

	// ONLY A SUSPENSION IT HOLDS, as the store proves its stamp first.
	if d.suspended[suspendedPrefix+generation] != generation {
		return "", fmt.Errorf("the fake store holds no suspension %s", generation)
	}

	delete(d.suspended, suspendedPrefix+generation)
	d.suspended[root] = generation

	if d.resumeLost {
		d.resumeLost = false

		return "", errors.New("ceph: the rename's answer was lost")
	}

	return d.device, nil
}

func (d *fakeDisk) ReturnSuspendedRoot(_ context.Context, root, deployment, generation string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.suspensionCall("return " + root + " " + deployment + " " + generation); err != nil {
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

	if err := d.suspensionCall("unresume " + root + " " + deployment + " " + generation); err != nil {
		return err
	}

	// ANOTHER GENERATION'S STAMP IS REFUSED, as the store refuses it (ceph's noSuspensionBut).
	switch held, ok := d.suspended[root]; {
	case ok && held != generation:
		return fmt.Errorf("the fake store's %s is stamped with suspension %s, not %s", root, held, generation)
	case ok:
		delete(d.suspended, root)
	}

	return nil
}

func (d *fakeDisk) DiscardSuspended(_ context.Context, generation, deployment, workspace string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.suspensionCall("discard " + generation + " " + deployment + " " + workspace); err != nil {
		return err
	}

	delete(d.suspended, suspendedPrefix+generation)

	return nil
}

func (d *fakeDisk) SnapshotVolumeGeneration(_ context.Context, volume, deployment, generation string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.suspensionCall("snapshot-volume " + volume + " " + deployment + " " + generation)
}

func (d *fakeDisk) VolumeGenerationClean(_ context.Context, volume, deployment, generation string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return !d.dirtyVolume, d.suspensionCall("clean " + volume + " " + deployment + " " + generation)
}

func (d *fakeDisk) RemoveVolumeGeneration(_ context.Context, volume, deployment, generation string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.suspensionCall("unsnapshot-volume " + volume + " " + deployment + " " + generation)
}

var _ WorkspaceSuspensions = (*fakeDisk)(nil)

// suspendedHarness is a workspace launched on a node that keeps generations and makes
// scratch, its root stamped with theSuspension as a suspension's snapshot would leave it,
// and its jail's record changed by mark.
func suspendedHarness(t *testing.T, mark func(res *resources)) *harness {
	t.Helper()

	h, _ := checkoutHarness(t)
	h.p.generationsDir, h.p.scratchDir, h.p.sysBlock = t.TempDir(), t.TempDir(), t.TempDir()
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

	// UNDER THE NODE'S GENERATIONS, as a suspension records them, unless a case says otherwise,
	// in the directory a suspension makes before it begins.
	if res.Suspend != nil && res.Suspend.Generations == "" {
		res.Suspend.Generations = h.p.generationsDir

		if _, err := h.p.prepareGenerationDir(res.Suspend.Workspace, res.Suspend.Generation); err != nil {
			t.Fatal(err)
		}
	}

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

	if res.Workspace == nil {
		t.Fatal("the jail records no workspace network")
	}

	names := generationNames(theLease, theWorkspaceID, theSuspension)
	host := compatibility{
		Format: compatibilityFormat, CPU: "GenuineIntel 6/143/8 0x2b000603", CPUFeatures: "sha256:features",
		HostKernel: "6.8.0-90-generic #91", VMM: "sha256:vmm", GuestKernel: "sha256:guest",
		StateDigest: "sha256:state", MemoryDigest: "sha256:memory", Image: "ubuntu@g20261101000000", VCPUs: 2,
		Memory: 1 << 30,
	}
	host.Fingerprint = host.fingerprint()

	return generationRecord{
		Format: generationRecordFormat, Deployment: h.p.owner, Workspace: theWorkspaceID, Generation: theSuspension,
		Source: theLease, Host: host,
		RootSnap: names.rootSnap, Suspended: names.suspended, Volume: names.volume, VolumeSnap: names.volumeSnap,
		Network: *res.Workspace, Unique: res.Unique,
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
	owner := newHarness(t).p.owner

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
			complete: true, calls: []string{"rename " + theInstance + " " + owner + " " + theSuspension}, discarded: true, kept: true,
		},
		"a suspension recorded complete": {
			mark: func(res *resources) {
				res.Suspend = &suspendRecord{Workspace: theWorkspaceID, Generation: theSuspension, Phase: suspendComplete}
			},
			complete: true, calls: []string{"rename " + theInstance + " " + owner + " " + theSuspension}, discarded: true, kept: true,
		},
		"a suspension never complete": {
			mark: func(res *resources) {
				res.Suspend = &suspendRecord{Workspace: theWorkspaceID, Generation: theSuspension, Phase: suspendCaptured}
			},
			calls: []string{
				"unsnapshot " + theInstance + " " + owner + " " + theSuspension, "unsnapshot-volume " + volume + " " + owner + " " + theSuspension,
			},
			discarded: true,
		},
		"a resume never woken": {
			mark: func(res *resources) {
				res.ResumedFrom = &resumedRecord{Workspace: theWorkspaceID, Generation: theSuspension}
			},
			calls: []string{"return " + theInstance + " " + owner + " " + theSuspension}, kept: true,
		},
		"a resume woken": {
			mark: func(res *resources) {
				res.ResumedFrom = &resumedRecord{Workspace: theWorkspaceID, Generation: theSuspension, Woken: true}
			},
			calls: []string{
				"unresume " + theInstance + " " + owner + " " + theSuspension, "unsnapshot-volume " + volume + " " + owner + " " + theSuspension,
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

	if calls := h.disk.calledSuspensions(); len(calls) != 0 {
		t.Errorf("the store was asked %q for a suspension that could not be judged", calls)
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

	if slices.Contains(refused.disk.discards(), theInstance) {
		t.Error("a resume's root the store would not give back was discarded")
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

	// AND A RESUME'S, beside it: a resumed VMM suspended again holds both.
	resumed, err := h.p.resumeScratchFor(theInstance, j)
	if err != nil {
		t.Fatal(err)
	}

	if resumed.File == scratch.File || resumed.Mapper == scratch.Mapper || resumed.Mount == "" {
		t.Fatalf("a resume's scratch %+v is not apart from a suspension's %+v", resumed, scratch)
	}

	if err := os.WriteFile(resumed.File, []byte("ciphertext"), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.Scratch, res.ResumeScratch = &scratch, &resumed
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

	if _, err := os.Stat(resumed.File); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the resume's scratch file is still there after its VMM's teardown: %v", err)
	}

	// ONE MADE UNDER A STATE DIRECTORY THE NODE HAS SINCE LEFT IS ITS OWN ALL THE SAME, by its name.
	moved := suspendedHarness(t, func(res *resources) {})
	moved.disk.stamp(theInstance, "")

	before := filepath.Join(t.TempDir(), "scratch", theLease+".img")
	if err := os.MkdirAll(filepath.Dir(before), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(before, []byte("ciphertext"), 0o600); err != nil {
		t.Fatal(err)
	}

	mj := moved.p.jailFor(theInstance)

	mres, err := resourcesOf(mj)
	if err != nil {
		t.Fatal(err)
	}

	mres.Scratch = &scratchRecord{File: before, Mapper: scratchMapperPrefix + theLease}

	if err := moved.p.writeResources(mj, mres); err != nil {
		t.Fatal(err)
	}

	if _, err := moved.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy of a jail whose scratch was made under another state directory: %v", err)
	}

	if _, err := os.Stat(before); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the scratch made under another state directory is still there: %v", err)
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

// A STEP THE STORE REFUSES KEEPS THE ROOT AND ITS JAIL, WHICHEVER STEP IT IS: a complete
// suspension whose rename failed is never discarded under its old name, and a resume or an
// unfinished suspension whose checkout snapshot would not go is never discarded either.
func TestEveryRefusedStepKeepsTheRoot(t *testing.T) {
	t.Parallel()

	volume := workspaceVolumePrefix + theWorkspaceID

	for name, tc := range map[string]struct {
		mark     func(res *resources)
		complete bool
		fail     string
	}{
		"a complete suspension's rename": {
			mark: func(res *resources) {
				res.Suspend = &suspendRecord{Workspace: theWorkspaceID, Generation: theSuspension, Phase: suspendCaptured}
			},
			complete: true, fail: "rename ",
		},
		"an unfinished suspension's root snapshot": {
			mark: func(res *resources) {
				res.Suspend = &suspendRecord{Workspace: theWorkspaceID, Generation: theSuspension, Phase: suspendBegun}
			},
			fail: "unsnapshot ",
		},
		"an unfinished suspension's checkout snapshot": {
			mark: func(res *resources) {
				res.Suspend = &suspendRecord{Workspace: theWorkspaceID, Generation: theSuspension, Phase: suspendBegun}
			},
			fail: "unsnapshot-volume " + volume,
		},
		"a woken resume's snapshot": {
			mark: func(res *resources) {
				res.ResumedFrom = &resumedRecord{Workspace: theWorkspaceID, Generation: theSuspension, Woken: true}
			},
			fail: "unresume ",
		},
		"a woken resume's checkout snapshot": {
			mark: func(res *resources) {
				res.ResumedFrom = &resumedRecord{Workspace: theWorkspaceID, Generation: theSuspension, Woken: true}
			},
			fail: "unsnapshot-volume " + volume,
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

			h.disk.mu.Lock()
			h.disk.suspensionFails = map[string]error{tc.fail: errors.New("ceph: timed out")}
			h.disk.mu.Unlock()

			if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
				t.Fatal("a teardown whose store refused a step was answered stopped")
			}

			if slices.Contains(h.disk.discards(), theInstance) {
				t.Error("the root was discarded past a step the store refused")
			}

			if _, err := os.Stat(h.p.jailFor(theInstance).dir()); err != nil {
				t.Errorf("the jail of a root kept was removed: %v", err)
			}
		})
	}
}

// A RECORD THAT IS NOT THIS JAIL'S OWN IS NEVER ACTED ON: a resume of another workspace, a
// suspension in a phase billet never writes, and a scratch named for another mapping each keep
// the jail, and nothing is asked of the store for them.
func TestARecordNotTheJailsOwnIsNeverActedOn(t *testing.T) {
	t.Parallel()

	const other = "ffffffffffffffffffffffffffffffff"

	for name, mark := range map[string]func(res *resources){
		"a resume of another workspace": func(res *resources) {
			res.ResumedFrom = &resumedRecord{Workspace: other, Generation: theSuspension}
		},
		"a resume of no generation": func(res *resources) {
			res.ResumedFrom = &resumedRecord{Workspace: theWorkspaceID, Generation: "g1"}
		},
		"a suspension in no phase": func(res *resources) {
			res.Suspend = &suspendRecord{Workspace: theWorkspaceID, Generation: theSuspension, Phase: "paused"}
		},
		"a scratch of another mapping": func(res *resources) {
			res.Scratch = &scratchRecord{File: "", Mapper: scratchMapperPrefix + other}
		},
		"a scratch mounted where billet mounts none": func(res *resources) {
			res.Scratch = &scratchRecord{File: "", Mapper: scratchMapperPrefix + theLease, Mount: "/srv/elsewhere"}
		},
		"a resume's scratch mounted outside its jail": func(res *resources) {
			res.ResumeScratch = &scratchRecord{File: "/var/lib/billet/scratch/" + theLease + resumeScratchSuffix + ".img",
				Mapper: scratchMapperPrefix + theLease + resumeScratchSuffix, Mount: "/srv/elsewhere"}
		},
		"a resume's scratch of a suspension's names": func(res *resources) {
			// ITS MOUNT ITS JAIL'S OWN, filled in below, so only its names are not a resume's.
			res.ResumeScratch = &scratchRecord{File: "/var/lib/billet/scratch/" + theLease + ".img",
				Mapper: scratchMapperPrefix + theLease}
		},
		"both a resume and a suspension": func(res *resources) {
			res.ResumedFrom = &resumedRecord{Workspace: theWorkspaceID, Generation: theSuspension, Woken: true}
			res.Suspend = &suspendRecord{Workspace: theWorkspaceID, Generation: other, Phase: suspendBegun}
		},
		"a suspension under another generations directory": func(res *resources) {
			res.Suspend = &suspendRecord{Workspace: theWorkspaceID, Generation: theSuspension, Phase: suspendBegun,
				Generations: "/var/lib/billet/node-before/generations"}
		},
		"a suspension complete whose record is gone": func(res *resources) {
			res.Suspend = &suspendRecord{Workspace: theWorkspaceID, Generation: theSuspension, Phase: suspendComplete}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := suspendedHarness(t, func(res *resources) {})
			h.disk.stamp(theInstance, "")

			scratch, err := h.p.scratchFor(theInstance)
			if err != nil {
				t.Fatal(err)
			}

			j := h.p.jailFor(theInstance)

			res, err := resourcesOf(j)
			if err != nil {
				t.Fatal(err)
			}

			mark(&res)

			if res.Scratch != nil && res.Scratch.File == "" {
				res.Scratch.File = scratch.File
			}

			if res.ResumeScratch != nil && res.ResumeScratch.Mount == "" {
				res.ResumeScratch.Mount = filepath.Join(j.root(), resumeMount)
			}

			if res.Suspend != nil && res.Suspend.Generations == "" {
				res.Suspend.Generations = h.p.generationsDir

				if _, err := h.p.prepareGenerationDir(res.Suspend.Workspace, res.Suspend.Generation); err != nil {
					t.Fatal(err)
				}
			}

			if err := h.p.writeResources(j, res); err != nil {
				t.Fatal(err)
			}

			_, err = h.p.Destroy(t.Context(), theInstance)
			if err == nil {
				t.Fatal("a teardown of a jail whose record is not its own was answered stopped")
			}

			// REFUSED BY ITS OWN CHECK, never by a step that failed after it.
			if want := notItsOwnClause[name]; !strings.Contains(err.Error(), want) {
				t.Errorf("a teardown of a jail recording %s = %v, want it refused saying %q", name, err, want)
			}

			if calls := h.disk.calledSuspensions(); len(calls) != 0 {
				t.Errorf("the store was asked %q for a record not the jail's own", calls)
			}

			if slices.Contains(h.disk.discards(), theInstance) {
				t.Error("the root of a jail whose record is not its own was discarded")
			}
		})
	}
}

// notItsOwnClause is what TestARecordNotTheJailsOwnIsNeverActedOn's refusal of each record says.
var notItsOwnClause = map[string]string{
	"a resume of another workspace":                    "which is not its own",
	"a resume of no generation":                        "not one billet writes",
	"a suspension in no phase":                         "not one billet writes",
	"a scratch of another mapping":                     "not its own",
	"a scratch mounted where billet mounts none":       "not its own",
	"a resume's scratch mounted outside its jail":      "a resume's scratch that is not its own",
	"a resume's scratch of a suspension's names":       "a resume's scratch that is not its own",
	"both a resume and a suspension":                   "both a resume and a suspension",
	"a suspension under another generations directory": "keeps generations under",
	"a suspension complete whose record is gone":       "its record is not there",
}

// A LAUNCH'S UNWIND READS THE RECORDS A RESTORE WROTE SINCE IT WAS GIVEN ITS COPY, AND GIVES THE
// ROOT WHAT THEY SAY: a resume never woken gives its disk back and discards nothing, and its
// scratch goes by its names.
func TestALaunchsUnwindReadsTheRecordsWrittenSince(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	h.p.generationsDir, h.p.scratchDir, h.p.sysBlock = t.TempDir(), t.TempDir(), t.TempDir()
	want := publishWorkspaceGolden(t, h)

	scratch, err := h.p.scratchFor(theInstance)
	if err != nil {
		t.Fatal(err)
	}

	// AS A RESUME WOULD, AT ITS JAILER: its records written and its root stamped, and then a VMM
	// that is not this jail's answers, which fails the launch at once.
	h.mu.Lock()
	h.onJailer = func(id string) {
		j := h.p.jailFor(id)

		res, err := resourcesOf(j)
		if err != nil {
			t.Error(err)

			return
		}

		res.ResumedFrom = &resumedRecord{Workspace: theWorkspaceID, Generation: theSuspension}
		res.Scratch = &scratch

		if err := h.p.writeResources(j, res); err != nil {
			t.Error(err)
		}

		if err := os.WriteFile(scratch.File, []byte("ciphertext"), 0o600); err != nil {
			t.Error(err)
		}

		h.disk.stamp(id, theSuspension)
		startFakeVMM(t, j.socket(), "billet-ffffffffffffffffffffffffffffffff")
	}
	h.mu.Unlock()

	if _, err := h.p.LaunchWorkspace(t.Context(), aCheckoutSpec(t), "gold-1", want); err == nil {
		t.Fatal("a launch whose VMM was not its own succeeded")
	}

	owner := h.p.owner

	if calls := h.disk.calledSuspensions(); !slices.Equal(calls, []string{"return " + theInstance + " " + owner + " " +
		theSuspension}) {
		t.Errorf("the unwind asked the store %q, want the root given back", calls)
	}

	if slices.Contains(h.disk.discards(), theInstance) {
		t.Error("the unwind discarded a root its resume never woke")
	}

	if h.disk.stampOf(suspendedPrefix+theSuspension) != theSuspension {
		t.Error("the unwind did not give the root back to its suspension")
	}

	if _, err := os.Stat(scratch.File); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the unwind left the resume's scratch: %v", err)
	}
}

// A RECORD OF ANOTHER VMM'S SUSPENSION IS NEVER TAKEN FOR THIS ONE'S COMPLETE: a generation whose
// record names another source keeps the root, its suspension's snapshot with it.
func TestARecordOfAnotherSourceIsNeverThisOnesComplete(t *testing.T) {
	t.Parallel()

	h := suspendedHarness(t, func(res *resources) {
		res.Suspend = &suspendRecord{Workspace: theWorkspaceID, Generation: theSuspension, Phase: suspendCaptured}
	})

	if _, err := h.p.prepareGenerationDir(theWorkspaceID, theSuspension); err != nil {
		t.Fatal(err)
	}

	rec := aGenerationRecord(t, h)
	rec.Source = "ffffffffffffffffffffffffffffffff"
	names := generationNames(rec.Source, rec.Workspace, rec.Generation)
	rec.RootSnap, rec.Suspended, rec.Volume, rec.VolumeSnap = names.rootSnap, names.suspended, names.volume,
		names.volumeSnap

	if _, err := h.p.writeGenerationRecord(rec); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("a teardown whose generation's record is another source's was answered stopped")
	}

	if calls := h.disk.calledSuspensions(); len(calls) != 0 || slices.Contains(h.disk.discards(), theInstance) {
		t.Errorf("a record of another source was acted on: asked %q, discarded %v", calls, h.disk.discards())
	}
}
