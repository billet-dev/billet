package thinroot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/thinpool"
)

// A REAL POOL WHOSE DRIVE GOES IS ABANDONED ONLY ONCE THE KERNEL SAYS IT IS GONE (#1579):
// a pool named as a node names its own, over the two partitions of a loop-backed drive
// labelled as `thin-pool init` labels them and named, as a node's configuration names
// them, by their by-partlabel links. While the pool is loaded, and while its partitions
// are still listed once it is not, the abandon is refused and forgets nothing; once the
// drive is detached its partitions and their links go, and the abandon releases the
// origins and forgets the registry. Opt-in, as root, on a host with no pool of that name: BILLET_REAL_ABANDON=1.
// The store is the fake one: ReleaseOrigin and Origins are what Reclaim already asks of
// a real store.
func TestARealAbandonOfAPoolWhoseDriveIsGone(t *testing.T) {
	if os.Getenv("BILLET_REAL_ABANDON") != "1" {
		t.Skip("BILLET_REAL_ABANDON is unset; this test makes a device-mapper pool named billet-roots")
	}

	ctx := t.Context()

	execRun := func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		var stderr bytes.Buffer

		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Stderr = &stderr

		out, err := cmd.Output()
		if err != nil {
			return out, fmt.Errorf("%s %s: %w: %s", bin, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}

		return out, nil
	}
	run := func(stdin string, bin string, args ...string) string {
		t.Helper()

		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Stdin = strings.NewReader(stdin)

		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v: %s", bin, args, err, out)
		}

		return strings.TrimSpace(string(out))
	}

	if _, err := execRun(ctx, "dmsetup", "table", thinpool.PoolName); err == nil {
		t.Fatalf("this host already has %s loaded; the test makes one of that name", thinpool.PoolName)
	}

	// THE DRIVE: a loop device with two GPT partitions, the pool's metadata and data.
	image := filepath.Join(t.TempDir(), "drive")
	if err := os.WriteFile(image, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Truncate(image, 1100<<20); err != nil {
		t.Fatal(err)
	}

	drive := run("", "losetup", "--find", "--show", "--partscan", image)
	detached := false

	t.Cleanup(func() {
		// THE POOL MAY ALREADY BE GONE, which the test removed itself.
		if _, err := execRun(context.WithoutCancel(ctx), "dmsetup", "remove", "--retry", thinpool.PoolName); err != nil {
			t.Logf("cleanup: %v", err)
		}

		if !detached {
			if _, err := execRun(context.WithoutCancel(ctx), "losetup", "-d", drive); err != nil {
				t.Logf("cleanup: %v", err)
			}
		}
	})

	for _, label := range []string{thinpool.MetadataLabel, thinpool.DataLabel} {
		if _, err := os.Lstat("/dev/disk/by-partlabel/" + label); err == nil {
			t.Fatalf("this host already has a partition labelled %s", label)
		}
	}

	run("label: gpt\nsize=64MiB, name="+thinpool.MetadataLabel+"\nname="+thinpool.DataLabel+"\n", "sfdisk", "--quiet",
		drive)
	// THE KERNEL READS THE TABLE ITSELF, as at a drive's attach: partx adds partitions
	// through BLKPG, which carries no GPT name, so their uevents would name none (measured
	// 2026-12-06, kernel 7.0).
	// UDEV PROBES THE DRIVE ONCE ITS TABLE IS WRITTEN, and a re-read while it holds the
	// drive open answers busy: settled first, and asked again for a few seconds.
	run("", "udevadm", "settle")

	var reread error

	for range 25 {
		if _, reread = execRun(ctx, "blockdev", "--rereadpt", drive); reread == nil {
			break
		}

		time.Sleep(200 * time.Millisecond)
	}

	if reread != nil {
		t.Fatal(reread)
	}
	run("", "udevadm", "settle")

	metadata := "/dev/disk/by-partlabel/" + thinpool.MetadataLabel
	data := "/dev/disk/by-partlabel/" + thinpool.DataLabel

	for _, p := range []string{metadata, data} {
		waitFor(t, func() bool { _, err := os.Stat(p); return err == nil }, p+" to appear")
	}

	uevent, err := os.ReadFile("/sys/class/block/" + filepath.Base(drive) + "p1/uevent")
	t.Logf("the metadata partition's uevent (%v): %q", err, uevent)

	pool, err := thinpool.New(thinpool.PoolName, metadata, data, execRun)
	if err != nil {
		t.Fatal(err)
	}

	if err := pool.Format(ctx); err != nil {
		t.Fatal(err)
	}

	// THE NODE'S RECORDS: two origins in the store, a root disk reading one, and a third
	// origin under its prefix the registry never recorded.
	dir := t.TempDir()
	store := newFakeStore()

	reg, err := thinpool.OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	origins := []string{testPrefix + "000000000000000000000001", testPrefix + "000000000000000000000002"}
	for i, o := range origins {
		store.origins[o] = generation
		if err := reg.RecordOrigin(o, generation+string(rune('a'+i))); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := reg.Reserve(nameA, origins[0]); err != nil {
		t.Fatal(err)
	}

	if err := reg.MarkDiscarded(nameA); err != nil {
		t.Fatal(err)
	}

	store.origins[testPrefix+"000000000000000000000009"] = generation

	gone := func(ctx context.Context) error { return thinpool.ProveGone(ctx, execRun, metadata, data) }
	refused := func(when string) {
		t.Helper()

		_, err := Abandon(ctx, quietLog(), store, dir, testPrefix, gone)
		if !errors.Is(err, thinpool.ErrNotGone) {
			t.Fatalf("%s: the abandon answered %v, want ErrNotGone", when, err)
		}

		if len(store.released) != 0 {
			t.Fatalf("%s: released %v", when, store.released)
		}

		if reg, err := thinpool.OpenRegistry(dir); err != nil || len(reg.Volumes()) != 1 || len(reg.Origins()) != 2 {
			t.Fatalf("%s: the registry is %v, %v", when, reg, err)
		}

		t.Logf("%s: refused: %v", when, err)
	}

	refused("the pool loaded on its drive")

	run("", "dmsetup", "remove", "--retry", thinpool.PoolName)
	refused("the pool removed, its drive still attached")

	// A CONFIGURATION THAT NAMES OTHER PATHS STILL FINDS THE DRIVE, BY ITS LABELS.
	elsewhere := filepath.Join(t.TempDir(), "absent")
	if err := thinpool.ProveGone(ctx, execRun, elsewhere, elsewhere); !errors.Is(err, thinpool.ErrNotGone) ||
		!strings.Contains(err.Error(), "is a partition named") {
		t.Fatalf("the drive attached, a configuration naming other paths answered %v, want its labels found", err)
	}

	// THE DRIVE GOES: what the kernel's class lists of it, before and after, measured.
	base := filepath.Base(drive)
	listed := func(name string) bool {
		_, err := os.Stat("/sys/class/block/" + name + "/dev")
		return err == nil
	}

	t.Logf("attached: %s listed %v, %sp1 listed %v", base, listed(base), base, listed(base+"p1"))

	run("", "losetup", "-d", drive)
	detached = true

	waitFor(t, func() bool { return !listed(base+"p1") && !listed(base+"p2") }, "the partitions to leave the kernel's class")
	run("", "udevadm", "settle")
	_, nodeErr := os.Stat(drive + "p1")
	_, linkErr := os.Lstat(metadata)
	t.Logf("detached: %s listed %v, %sp1 listed %v, its /dev node: %v, its by-partlabel link: %v", base, listed(base),
		base, listed(base+"p1"), nodeErr, linkErr)

	done, err := Abandon(ctx, quietLog(), store, dir, testPrefix, gone)
	if err != nil {
		t.Fatalf("the drive gone, the abandon answered %v", err)
	}

	if len(done.Origins) != 2 || len(done.Unrecorded) != 1 || len(done.Volumes) != 1 || len(store.origins) != 0 {
		t.Fatalf("abandoned %+v, the store still holds %v", done, store.origins)
	}

	if reg, err := thinpool.OpenRegistry(dir); err != nil || len(reg.Volumes()) != 0 || len(reg.Origins()) != 0 {
		t.Fatalf("the registry is %v, %v after the abandon", reg, err)
	}
}

// waitFor waits up to ten seconds for ok, or fails the test naming what it waited for.
func waitFor(t *testing.T, ok func() bool, what string) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("waited ten seconds for %s", what)
		}

		time.Sleep(50 * time.Millisecond)
	}
}
