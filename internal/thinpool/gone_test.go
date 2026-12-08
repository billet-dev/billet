package thinpool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// dmsetupAnswering is a runner whose `dmsetup table` answers err.
func dmsetupAnswering(err error) Runner {
	return func(_ context.Context, bin string, args ...string) ([]byte, error) {
		if bin != "dmsetup" || len(args) != 2 || args[0] != "table" || args[1] != PoolName {
			return nil, errors.New("unexpected command " + bin)
		}

		if err != nil {
			return nil, err
		}

		return []byte("0 100 thin-pool 259:1 259:2 128 32768 1 error_if_no_space\n"), nil
	}
}

// goneHost is a sysfs and a /dev of the test's own: devices by node path and number,
// the numbers the kernel lists, and each listed device's uevent.
type goneHost struct {
	t   *testing.T
	sys string
	dev string
}

func newGoneHost(t *testing.T, numbers map[string]string) *goneHost {
	t.Helper()

	h := &goneHost{t: t, sys: t.TempDir(), dev: t.TempDir()}
	sys, number := sysfsRoot, deviceNumber
	sysfsRoot = h.sys
	deviceNumber = func(path string) (string, error) {
		if n, ok := numbers[filepath.Base(path)]; ok {
			return n, nil
		}

		return "", errors.New(path + " is not a block device")
	}

	t.Cleanup(func() { sysfsRoot, deviceNumber = sys, number })

	for _, d := range []string{filepath.Join(h.sys, "class", "block"), filepath.Join(h.sys, "dev", "block")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	return h
}

// node makes a node in /dev.
func (h *goneHost) node(name string) string {
	h.t.Helper()

	p := filepath.Join(h.dev, name)
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		h.t.Fatal(err)
	}

	return p
}

// lists has the kernel list a device of name and number, its uevent carrying partname.
func (h *goneHost) lists(name, number, partname string) {
	h.t.Helper()

	entry := filepath.Join(h.sys, "class", "block", name)
	if err := os.MkdirAll(entry, 0o700); err != nil {
		h.t.Fatal(err)
	}

	uevent := "MAJOR=259\nDEVNAME=" + name + "\nDEVTYPE=partition\n"
	if partname != "" {
		uevent += "PARTNAME=" + partname + "\n"
	}

	if err := os.WriteFile(filepath.Join(entry, "uevent"), []byte(uevent), 0o600); err != nil {
		h.t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(h.sys, "dev", "block", number), nil, 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// A POOL'S DRIVE IS GONE ONLY ON PROOF (#1579): no listed partition carries the pool's
// labels, each configured device resolves to nothing or to a node whose number the
// kernel lists no device for, and device-mapper holds no pool of the name. A device
// still there, by label, by number or by a loaded pool, is ErrNotGone; anything that
// could not be looked at is could-not-tell, never gone.
func TestADrivesAbsenceIsProved(t *testing.T) {
	h := newGoneHost(t, map[string]string{"nvme1n1p1": "259:1", "nvme1n1p2": "259:2", "renamed": "259:7"})

	stale := h.node("nvme1n1p1")
	dangling := filepath.Join(h.dev, "by-partlabel-dangling")
	absent := filepath.Join(h.dev, "by-partlabel-absent")

	if err := os.Symlink(filepath.Join(h.dev, "nvme9n1p1"), dangling); err != nil {
		t.Fatal(err)
	}

	noPool := errors.New("device-mapper: table ioctl on billet-roots failed: No such device or address")

	if err := ProveGone(t.Context(), dmsetupAnswering(noPool), dangling, absent); err != nil {
		t.Fatalf("a dangling link and an absent path, nothing listed, no pool loaded: %v", err)
	}

	if err := ProveGone(t.Context(), dmsetupAnswering(noPool), stale, absent); err != nil {
		t.Fatalf("a node whose number the kernel lists nothing for: %v", err)
	}

	if err := ProveGone(t.Context(), dmsetupAnswering(nil), dangling, absent); !errors.Is(err, ErrNotGone) {
		t.Fatalf("a pool still loaded answered %v, want ErrNotGone", err)
	}

	err := ProveGone(t.Context(), dmsetupAnswering(errors.New("dmsetup: permission denied")), dangling, absent)
	if err == nil || errors.Is(err, ErrNotGone) {
		t.Fatalf("a device-mapper that could not answer answered %v, want could-not-tell", err)
	}

	// A NODE THAT IS NO BLOCK DEVICE, AND A LINK THAT LOOPS, ARE NOT A DRIVE GONE.
	plain := h.node("plain")
	loop := filepath.Join(h.dev, "loop")

	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{plain, loop} {
		if err := ProveGone(t.Context(), dmsetupAnswering(noPool), p, absent); err == nil || errors.Is(err, ErrNotGone) {
			t.Fatalf("%s answered %v, want could-not-tell", p, err)
		}
	}

	// A NODE WHOSE NAME IS NOT ITS KERNEL NAME IS JUDGED BY ITS NUMBER.
	h.lists("nvme1n1p7", "259:7", "")

	if err := ProveGone(t.Context(), dmsetupAnswering(noPool), h.node("renamed"), absent); !errors.Is(err, ErrNotGone) {
		t.Fatalf("a node of a listed number answered %v, want ErrNotGone", err)
	}

	// A PARTITION STILL NAMED AS THE POOL'S, whatever the configuration names, is the drive.
	for _, label := range []string{MetadataLabel, DataLabel} {
		h := newGoneHost(t, nil)
		h.lists("sdz1", "8:1", label)

		if err := ProveGone(t.Context(), dmsetupAnswering(noPool), dangling, absent); !errors.Is(err, ErrNotGone) {
			t.Fatalf("a listed partition named %s answered %v, want ErrNotGone", label, err)
		}
	}

	if err := os.RemoveAll(filepath.Join(sysfsRoot, "class", "block")); err != nil {
		t.Fatal(err)
	}

	if err := ProveGone(t.Context(), dmsetupAnswering(noPool), dangling, absent); err == nil || errors.Is(err, ErrNotGone) {
		t.Fatalf("a block class that could not be listed answered %v, want could-not-tell", err)
	}
}

// ANOTHER POOL AT THE POOL'S DEVICES IS PROVED ONLY WHOLE (#1496): the metadata there labelled
// the pool's and carrying another UUID, no listed partition carrying the recorded one (the old
// drive still attached), and no pool loaded under the name; the same UUID, the old drive
// listed or a pool loaded is ErrNotGone, and what cannot be read is could-not-tell.
func TestAnotherPoolIsProvedAtThePoolsDevices(t *testing.T) {
	m := dedicatedDrive(t)
	m.install()

	pool := m.pool()

	noPool := errors.New("device-mapper: table ioctl on billet-roots failed: No such device or address")
	loaded := noPool
	run := func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		if bin == "dmsetup" {
			return nil, loaded
		}

		return m.run(ctx, bin, args...)
	}

	// THE KERNEL'S UEVENTS, which name each partition's label.
	uevent := func(part, label string) {
		m.write(filepath.Join(m.sys, "class", "block", part, "uevent"), "DEVTYPE=partition\nPARTNAME="+label)
	}

	uevent("nvme1n1p1", MetadataLabel)
	uevent("nvme1n1p2", DataLabel)

	there := partUUID("nvme1n1p1")

	if err := ProveAnotherPool(t.Context(), run, pool.Metadata, "uuid-old"); err != nil {
		t.Fatalf("another pool at the devices, the old one nowhere and nothing loaded: %v", err)
	}

	if err := ProveAnotherPool(t.Context(), run, pool.Metadata, there); !errors.Is(err, ErrNotGone) {
		t.Fatalf("the recorded pool at its own devices answered %v", err)
	}

	// AND SO IT IS WHEN THE KERNEL'S UEVENT DOES NOT NAME ITS LABEL: the configured partition's
	// own identity refuses, whatever the listing finds.
	uevent("nvme1n1p1", "")

	if err := ProveAnotherPool(t.Context(), run, pool.Metadata, there); !errors.Is(err, ErrNotGone) {
		t.Fatalf("the recorded pool at its own devices, its label unlisted, answered %v", err)
	}

	uevent("nvme1n1p1", MetadataLabel)

	loaded = nil

	if err := ProveAnotherPool(t.Context(), run, pool.Metadata, "uuid-old"); !errors.Is(err, ErrNotGone) {
		t.Fatalf("a pool still loaded answered %v", err)
	}

	loaded = noPool

	// THE OLD DRIVE STILL ATTACHED, its metadata labelled and carrying the recorded UUID.
	m.blkid["nvme0n1p1"] = "PART_ENTRY_NAME=" + MetadataLabel + "\nPART_ENTRY_UUID=uuid-old\n"
	uevent("nvme0n1p1", MetadataLabel)

	if err := ProveAnotherPool(t.Context(), run, pool.Metadata, "uuid-old"); !errors.Is(err, ErrNotGone) {
		t.Fatalf("the old drive still listed answered %v", err)
	}

	delete(m.blkid, "nvme0n1p1")
	uevent("nvme0n1p1", "")

	// A METADATA PARTITION NOT LABELLED THE POOL'S holds no pool's identity: could-not-tell.
	m.blkid["nvme1n1p1"] = "PART_ENTRY_NAME=something-else\nPART_ENTRY_UUID=" + there + "\n"

	if err := ProveAnotherPool(t.Context(), run, pool.Metadata, "uuid-old"); err == nil || errors.Is(err, ErrNotGone) {
		t.Fatalf("a metadata partition not labelled the pool's answered %v, want could-not-tell", err)
	}
}
