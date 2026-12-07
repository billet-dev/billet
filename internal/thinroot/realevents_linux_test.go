//go:build linux

package thinroot

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/thinpool"
)

// AN EPISODE ON A REAL POOL THAT ITS STATUS NO LONGER SHOWS MARKS ITS GUESTS (#1493), on a
// real kernel: two root disks on a loop-backed pool, one filled and the other written
// past the pool's room, so the pool switches to out-of-data-space and the write fails;
// then room given back by a discard, as a guest's own discard gives it, and a committing
// status that switches the pool back to write mode. The status then reads write mode,
// and LostWrites, reading the pool's real event count and the kernel's real log, marks
// both guests.
//
// OPT IN, AS ROOT: BILLET_REAL_THINPOOL=1, as thinpool's real test. It makes loop devices
// and device-mapper devices named for the test and removes them; the origin is a loop
// device the fake store maps, so no Ceph is needed.
func TestARealEpisodeTheStatusNoLongerShowsMarksItsGuests(t *testing.T) {
	if os.Getenv("BILLET_REAL_THINPOOL") != "1" {
		t.Skip("BILLET_REAL_THINPOOL=1 runs this against the host's device mapper")
	}

	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}

	ctx := t.Context()
	tag := strings.ToLower(rand.Text()[:8])
	dir := t.TempDir()

	remove := func(name string, args ...string) {
		if out, err := exec.CommandContext(context.WithoutCancel(ctx), name, args...).CombinedOutput(); err != nil {
			t.Logf("cleanup: %s %v: %v: %s", name, args, err, out)
		}
	}

	loop := func(name string, size int64) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.Truncate(path, size); err != nil {
			t.Fatal(err)
		}

		out, err := realRun(ctx, "losetup", "--find", "--show", "--direct-io=on", path)
		if err != nil {
			t.Fatal(err)
		}

		dev := strings.TrimSpace(string(out))
		t.Cleanup(func() { remove("losetup", "-d", dev) })

		return dev
	}

	// 96 MiB of data, two 64 MiB volumes: both fit when made, and not when written.
	meta, data, origin := loop("meta", 64<<20), loop("data", 96<<20), loop("origin", 64<<20)

	poolName := "billet-test-events-" + tag
	pool, err := thinpool.New(poolName, meta, data, realRun)
	if err != nil {
		t.Fatal(err)
	}

	if err := pool.Format(ctx); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { remove("dmsetup", "remove", "--retry", poolName) })

	store := newFakeStore()
	store.originPath, store.size = origin, 64<<20

	disk, err := New(slog.New(slog.DiscardHandler), store, pool, t.TempDir(), testPrefix, 99)
	if err != nil {
		t.Fatal(err)
	}

	disk.autoPurge = false

	names := []string{"billet-test-events-a-" + tag, "billet-test-events-b-" + tag}
	for _, name := range names {
		if _, err := disk.CloneRoot(ctx, generation, name, 0); err != nil {
			t.Fatalf("CloneRoot %s: %v", name, err)
		}

		t.Cleanup(func() { remove("dmsetup", "remove", "--retry", name) })
	}

	// THE RECORD BEGINS before the episode.
	if lost, err := disk.LostWrites(ctx); err != nil || len(lost) != 0 {
		t.Fatalf("a pool with room marked %v, %v", lost, err)
	}

	write := func(name string, mib int) error {
		_, err := realRun(ctx, "dd", "if=/dev/urandom", "of=/dev/mapper/"+name, "bs=1M",
			fmt.Sprintf("count=%d", mib), "oflag=direct", "status=none")

		return err
	}

	if err := write(names[0], 64); err != nil {
		t.Fatalf("writing the first volume whole: %v", err)
	}

	if err := write(names[1], 64); err == nil {
		t.Fatal("a write past the pool's room did not fail")
	}

	// ROOM BACK, as a guest's own discard gives it, and the commit that ends the mode.
	if _, err := realRun(ctx, "blkdiscard", "--offset", "0", "--length", fmt.Sprint(48<<20),
		"/dev/mapper/"+names[0]); err != nil {
		t.Fatal(err)
	}

	if _, err := pool.Status(ctx); err != nil {
		t.Fatal(err)
	}

	status, err := pool.Observe(ctx)
	if err != nil || status.OutOfSpace || status.ReadOnly || status.Failed {
		t.Fatalf("after the room came back the pool reads %+v, %v; want write mode", status, err)
	}

	lost, err := disk.LostWrites(ctx)
	if err != nil || strings.Join(lost, ",") != strings.Join(names, ",") {
		t.Fatalf("after an episode the status no longer shows the marks are %v, %v; want %v", lost, err, names)
	}

	e, ok, err := ReadEvents(disk.dir)
	if err != nil || !ok || e.Unclassified != 0 {
		t.Errorf("the record after a real episode = %+v, %v, %v; want every event accounted for", e, ok, err)
	}
}

// realRun runs a host command, its standard error in the error.
func realRun(ctx context.Context, bin string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", bin, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}

	return out, nil
}
