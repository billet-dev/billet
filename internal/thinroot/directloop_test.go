package thinroot

import (
	"slices"
	"strings"
	"testing"
)

// A LAUNCH ON THE POOL IS HANDED A DIRECT-I/O LOOP, AND NOTHING OF ITS VOLUME GOES WHILE THE LOOP
// IS HELD (#1498): its discard marks the volume; a purge while the loop is held open leaves
// the volume whole, its blocks and its record, since the loop holds the volume open; and once
// it is let go, a purge by another process (a node restarted after a crash, which asks for no
// loops) detaches it before it trims a block or removes the volume.
func TestALaunchsLoopIsLetGoBeforeAnythingOfItsVolume(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.sys = t.TempDir()
	h.disk = h.newDisk().WithDirectLoops()

	device, err := h.disk.CloneRootRecording(t.Context(), generation, nameA, 0, h.recorder(nameA))
	if err != nil || device != "/dev/loop0" {
		t.Fatalf("the launch was handed %q, %v; want the loop over its volume", device, err)
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	h.host.mu.Lock()
	h.host.loopHeld["loop0"] = true
	h.host.mu.Unlock()

	if _, err := h.disk.PurgeTrash(t.Context()); err != nil {
		t.Logf("the purge with the loop held: %v", err)
	}

	if v, ok := h.registry().Lookup(nameA); !ok || !v.Discarded {
		t.Fatalf("a purge with the volume's loop held open forgot it: %+v (%t)", v, ok)
	}

	h.host.mu.Lock()
	_, present := h.host.devices[nameA]
	trimmed := slices.ContainsFunc(h.host.trims, func(s string) bool { return strings.Contains(s, nameA) })
	h.host.loopHeld["loop0"] = false
	h.host.mu.Unlock()

	if !present || trimmed {
		t.Fatalf("a purge with the volume's loop held open removed it (%t) or trimmed it (%t)", !present, trimmed)
	}

	// A RESTARTED NODE'S DISK, which asks for no loops, still lets this one go first.
	h.disk = h.newDisk()

	calls := len(h.host.calls)
	if _, err := h.disk.PurgeTrash(t.Context()); err != nil {
		t.Fatal(err)
	}

	if _, ok := h.registry().Lookup(nameA); ok {
		t.Fatal("the purge kept the volume once its loop was let go")
	}

	h.host.mu.Lock()
	ran := slices.Clone(h.host.calls[calls:])
	_, present = h.host.devices[nameA]
	h.host.mu.Unlock()

	detach := slices.Index(ran, "losetup -d /dev/loop0")
	first := slices.IndexFunc(ran, func(c string) bool {
		return strings.Contains(c, nameA) && (strings.HasPrefix(c, "blkdiscard") || strings.HasPrefix(c, "dmsetup remove"))
	})

	if present || detach < 0 || first < 0 || detach > first {
		t.Fatalf("the purge ran %v (the device still there: %t); want the loop detached before a block of the "+
			"volume or the volume went", ran, present)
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
