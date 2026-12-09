package thinroot

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A LAUNCH ON THE POOL IS HANDED A DIRECT-I/O LOOP, AND NOTHING OF ITS VOLUME GOES WHILE THE LOOP
// IS HELD (#1498): its discard marks the volume; a purge while the loop is held open (its VMM
// still running) asks the loop to go, which the kernel defers to its last close, and leaves
// the volume whole, its blocks and its record, since the loop holds the volume open; and once
// the VMM's exit lets the loop go, a purge by another process (a node restarted after a crash,
// which asks for no loops) trims the volume's blocks and removes it.
func TestALaunchsLoopIsLetGoBeforeAnythingOfItsVolume(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.sys = t.TempDir()
	h.disk = h.newDisk().WithDirectLoops(func() bool { return true })

	device, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA))
	if err != nil || device != "/dev/loop0" {
		t.Fatalf("the launch was handed %q, %v; want the loop over its volume", device, err)
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	h.host.holdLoop("loop0")

	calls := len(h.host.calls)
	if _, err := h.disk.PurgeTrash(t.Context()); err != nil {
		t.Logf("the purge with the loop held: %v", err)
	}

	if v, ok := h.registry().Lookup(nameA); !ok || !v.Discarded {
		t.Fatalf("a purge with the volume's loop held open forgot it: %+v (%t)", v, ok)
	}

	h.host.mu.Lock()
	ran := slices.Clone(h.host.calls[calls:])
	_, present := h.host.devices[nameA]
	trimmed := slices.ContainsFunc(h.host.trims, func(s string) bool { return strings.Contains(s, nameA) })
	h.host.mu.Unlock()

	if !present || trimmed || !slices.Contains(ran, "losetup -d /dev/loop0") {
		t.Fatalf("a purge with the volume's loop held open removed it (%t), trimmed it (%t) or did not ask the "+
			"loop to go: %v", !present, trimmed, ran)
	}

	// THE VMM'S EXIT IS THE LOOP'S LAST CLOSE; a restarted node's disk, which asks for no loops,
	// then trims the volume's blocks and removes it.
	h.host.closeLoop(t, "loop0")
	h.disk = h.newDisk()

	if _, err := h.disk.PurgeTrash(t.Context()); err != nil {
		t.Fatal(err)
	}

	if _, ok := h.registry().Lookup(nameA); ok {
		t.Fatal("the purge kept the volume once its loop was let go")
	}

	h.host.mu.Lock()
	_, present = h.host.devices[nameA]
	trimmed = slices.ContainsFunc(h.host.trims, func(s string) bool { return strings.Contains(s, nameA) })
	h.host.mu.Unlock()

	if present || !trimmed {
		t.Fatalf("once its loop was let go the volume stayed (%t) or none of its blocks was trimmed (%t)", present,
			!trimmed)
	}
}

// A LOOP A CRASH LEFT OVER A DISCARDED VOLUME IS LET GO BY ITS TRIM (#1498): a node that died
// with a launch's loop attached, its VMM since gone, leaves a loop nothing holds and nobody
// asked to go; the purge lets it go before it trims, so the volume's blocks are discarded to
// the drive rather than the volume removed untrimmed.
func TestALoopACrashLeftIsLetGoByItsVolumesTrim(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.sys = t.TempDir()
	h.disk = h.newDisk().WithDirectLoops(func() bool { return true })

	if device, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil ||
		device != "/dev/loop0" {
		t.Fatalf("the launch was handed %q, %v", device, err)
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	h.disk = h.newDisk()

	if _, err := h.disk.PurgeTrash(t.Context()); err != nil {
		t.Fatal(err)
	}

	h.host.mu.Lock()
	_, present := h.host.devices[nameA]
	trimmed := slices.ContainsFunc(h.host.trims, func(s string) bool { return strings.Contains(s, nameA) })
	h.host.mu.Unlock()

	if present || !trimmed {
		t.Fatalf("a discarded volume a crash left a loop over stayed (%t) or was removed untrimmed (%t)", present,
			!trimmed)
	}
}

// A LOOP A CRASH LEFT OVER A LAUNCH'S VOLUME IS LET GO BEFORE THE NAME IS LAUNCHED AGAIN (#1498):
// the record of a launch a crash cut short, with no VMM holding its loop, is removed as ever,
// its loop detached first, which the kernel's refusal to remove a device held open would
// otherwise turn into a launch that fails.
func TestALoopACrashLeftIsLetGoBeforeItsNameIsLaunchedAgain(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.sys = t.TempDir()
	h.disk = h.newDisk().WithDirectLoops(func() bool { return true })

	if device, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil ||
		device != "/dev/loop0" {
		t.Fatalf("the first launch was handed %q, %v", device, err)
	}

	h.disk = h.newDisk().WithDirectLoops(func() bool { return true })

	calls := len(h.host.calls)

	device, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA))
	if err != nil || device != "/dev/loop1" {
		t.Fatalf("the launch again was handed %q, %v; want a new loop over a new volume", device, err)
	}

	h.host.mu.Lock()
	ran := slices.Clone(h.host.calls[calls:])
	h.host.mu.Unlock()

	detach := slices.Index(ran, "losetup -d /dev/loop0")
	remove := slices.IndexFunc(ran, func(c string) bool {
		return strings.HasPrefix(c, "dmsetup remove") &&
			strings.HasSuffix(c, nameA)
	})

	if detach < 0 || remove < 0 || detach > remove {
		t.Fatalf("the launch again ran %v; want the old loop detached before the old volume was removed", ran)
	}
}

// A LOOP THAT CANNOT BE MADE COSTS ONLY THE MERGE (#1498): the launch is handed its volume.
func TestALaunchWhoseLoopCannotBeMadeIsHandedItsVolume(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.sys = t.TempDir()
	h.host.loopAttachErr = errors.New("losetup: cannot find an unused loop device")
	h.disk = h.newDisk().WithDirectLoops(func() bool { return true })

	device, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA))
	if err != nil || device != "/dev/mapper/"+nameA {
		t.Fatalf("a launch whose loop could not be made was handed %q, %v; want its volume", device, err)
	}
}

// A DISK THAT MAKES NO LOOPS HANDS A LAUNCH ITS VOLUME, AND ATTACHES NOTHING (#1498).
func TestADiskThatMakesNoLoopsHandsALaunchItsVolume(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.sys = t.TempDir()
	h.disk = h.newDisk()

	device, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA))
	if err != nil || device != "/dev/mapper/"+nameA {
		t.Fatalf("the launch was handed %q, %v; want its volume", device, err)
	}

	h.host.mu.Lock()
	defer h.host.mu.Unlock()

	if slices.ContainsFunc(h.host.calls, func(c string) bool { return strings.HasPrefix(c, "losetup --find") }) {
		t.Fatalf("a disk that makes no loops attached one: %v", h.host.calls)
	}
}

// A LAUNCH THE PROOF ANSWERS FALSE FOR IS HANDED ITS VOLUME, and the proof is asked again at
// the next launch (#1719): a host whose guest-disks rules went after the node started makes
// no loop for its next guest, and makes them again once the rules are back.
func TestALaunchTheProofRefusesIsHandedItsVolume(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.sys = t.TempDir()
	proved := false
	asked := 0
	h.disk = h.newDisk().WithDirectLoops(func() bool { asked++; return proved })

	device, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA))
	if err != nil || device != "/dev/mapper/"+nameA || asked != 1 {
		t.Fatalf("an unproved launch was handed %q, %v after %d asks; want its volume after one", device, err, asked)
	}

	proved = true
	device, err = h.disk.CloneRootRecording(t.Context(), generation, nameB, 0, h.recorder(nameB))
	if err != nil || !strings.HasPrefix(device, "/dev/loop") || asked != 2 {
		t.Fatalf("a proved launch was handed %q, %v after %d asks; want a loop after two", device, err, asked)
	}
}

// A LOOP WHOSE PATH READS /dm-<n> IS STILL ITS VOLUME'S (#1719): a node process attaches a loop
// in its own mount namespace, and once that process ended at a restart the kernel prints its
// backing as `/dm-<n>`, not `/dev/dm-<n>`. On ubuntu-01 on 2026-12-09 such a loop outlived its
// VMM, its purge matching the path left it attached and its volume held, and udev named the
// guest's filesystem; the purge finds it by its backing device, lets it go, and trims.
func TestALoopWhosePathReadsTheEndedNamespacesFormIsLetGoByItsVolumesTrim(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.sys = t.TempDir()
	h.disk = h.newDisk().WithDirectLoops(func() bool { return true })

	if device, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA)); err != nil ||
		device != "/dev/loop0" {
		t.Fatalf("the launch was handed %q, %v", device, err)
	}

	// THE ATTACHING PROCESS'S NAMESPACE ENDED: the kernel prints the same backing without /dev.
	backingFile := filepath.Join(h.host.sys, "loop0", "loop", "backing_file")

	before, err := os.ReadFile(backingFile)
	if err != nil {
		t.Fatal(err)
	}

	ended := strings.TrimPrefix(strings.TrimSpace(string(before)), "/dev")
	if !strings.HasPrefix(ended, "/dm-") {
		t.Fatalf("the loop's backing read %q before, so this proves nothing", before)
	}

	if err := os.WriteFile(backingFile, []byte(ended+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	h.disk = h.newDisk()

	if _, err := h.disk.PurgeTrash(t.Context()); err != nil {
		t.Fatal(err)
	}

	h.host.mu.Lock()
	_, present := h.host.devices[nameA]
	trimmed := slices.ContainsFunc(h.host.trims, func(s string) bool { return strings.Contains(s, nameA) })
	h.host.mu.Unlock()

	if present || !trimmed {
		t.Fatalf("a discarded volume a loop reading %s was left over stayed (%t) or was removed untrimmed (%t)",
			ended, present, !trimmed)
	}
}
