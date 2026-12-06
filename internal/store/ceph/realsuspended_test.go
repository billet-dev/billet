//go:build linux

package ceph

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// A SUSPENSION ON A REAL CLUSTER (#514): a root disk cloned from a golden, mapped and written
// through the kernel client, snapshotted and stamped while mapped, its diff judged after kernel
// writes with and without a flush, renamed while mapped and let go of by its old name with nothing
// removed, its generation kept through a golden moved to the trash, resumed under another name with
// the bytes it held, mapped once when asked again, renamed back, resumed again and made an ordinary
// root, a second suspension discarded and purged, and a checkout volume's snapshot judged the same
// way. Opt-in, as root, because it writes to two pools and maps devices: BILLET_REAL_CEPH_SUSPEND=1,
// with BILLET_CEPH_RBD and BILLET_CEPH_CLI naming the rbd and ceph commands, BILLET_CEPH_IMAGE_POOL
// and BILLET_CEPH_CACHE_POOL the pools and BILLET_CEPH_USER the client, which may create and remove
// images in both.
func TestARealSuspension(t *testing.T) {
	if os.Getenv("BILLET_REAL_CEPH_SUSPEND") != "1" {
		t.Skip("BILLET_REAL_CEPH_SUSPEND is unset; this test writes to real Ceph pools and maps devices")
	}

	bin := os.Getenv("BILLET_CEPH_RBD")
	cfg := config.CephConfig{
		User:      os.Getenv("BILLET_CEPH_USER"),
		ImagePool: os.Getenv("BILLET_CEPH_IMAGE_POOL"),
		CachePool: os.Getenv("BILLET_CEPH_CACHE_POOL"),
	}

	rbdOut := func(args ...string) (string, error) {
		out, err := exec.CommandContext(context.WithoutCancel(t.Context()), bin,
			append([]string{"--id", cfg.User}, args...)...).CombinedOutput()

		return strings.TrimSpace(string(out)), err
	}

	rbd := func(args ...string) string {
		t.Helper()

		out, err := rbdOut(args...)
		if err != nil {
			t.Fatalf("rbd %v: %v: %s", args, err, out)
		}

		return out
	}

	c, err := New(cfg, WithBinary(bin), WithCephBinary(os.Getenv("BILLET_CEPH_CLI")))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	id := func() string {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			t.Fatal(err)
		}

		return hex.EncodeToString(b[:])
	}

	const (
		deployment = "billet-test-suspend"
		size       = 64 << 20
		imageGen   = "g20261101000000"
		goldenGen  = "g20261201000000"
	)

	image := "billet-test-suspend-" + id()[:8]
	golden := GoldenPrefix + id()
	root, resumedRoot, otherRoot := "billet-"+id(), "billet-"+id(), "billet-"+id()
	workspace, generation, second := id(), id(), id()
	volume := WorkspaceVolumePrefix + id()

	// EVERYTHING BY ITS EXACT NAME, in whatever state a failure left it.
	t.Cleanup(func() {
		devices, err := rbdOut("device", "list", "--format", "json")
		if err != nil {
			t.Logf("cleanup: list the mapped devices: %v: %s", err, devices)
		}

		for _, name := range []string{root, resumedRoot, otherRoot, SuspendedPrefix + generation, SuspendedPrefix + second,
			volume, golden} {
			for strings.Contains(devices, `"`+name+`"`) {
				if out, err := rbdOut("device", "unmap", cfg.CachePool+"/"+name); err != nil {
					t.Logf("cleanup: unmap %s: %v: %s", name, err, out)

					break
				}

				if devices, err = rbdOut("device", "list", "--format", "json"); err != nil {
					t.Logf("cleanup: list the mapped devices: %v: %s", err, devices)

					break
				}
			}

			if out, err := rbdOut("snap", "purge", cfg.CachePool+"/"+name); err != nil && !strings.Contains(out, "No such") {
				t.Logf("cleanup: snap purge %s: %v: %s", name, err, out)
			}

			if out, err := rbdOut("rm", "--no-progress", cfg.CachePool+"/"+name); err != nil &&
				!strings.Contains(out, "No such") {
				t.Logf("cleanup: rm %s: %v: %s", name, err, out)
			}
		}

		if _, err := c.PurgeTrash(context.WithoutCancel(t.Context())); err != nil {
			t.Logf("cleanup: purge: %v", err)
		}

		// THE GOLDEN THE PURGE HELD WHILE A CLONE READ IT, by its trash id, now that none does.
		if out, err := rbdOut("trash", "ls", cfg.CachePool); err == nil {
			for line := range strings.Lines(out) {
				if fields := strings.Fields(line); len(fields) == 2 && fields[1] == golden {
					if out, err := rbdOut("trash", "rm", "--no-progress", "-p", cfg.CachePool, fields[0]); err != nil {
						t.Logf("cleanup: trash rm %s: %v: %s", golden, err, out)
					}
				}
			}
		}

		for _, args := range [][]string{{"snap", "purge", cfg.ImagePool + "/" + image}, {"rm", "--no-progress", cfg.ImagePool + "/" + image}} {
			if out, err := rbdOut(args...); err != nil {
				t.Logf("cleanup: rbd %v: %v: %s", args, err, out)
			}
		}

		if out, err := rbdOut("trash", "ls", cfg.CachePool); err != nil {
			t.Errorf("cleanup: list the trash: %v: %s", err, out)
		} else if strings.Contains(out, "billet-test") ||
			strings.Contains(out, golden) || strings.Contains(out, SuspendedPrefix+generation) {
			t.Errorf("the trash still holds this test's images: %s", out)
		}
	})

	// AN IMAGE GENERATION, A GOLDEN CLONED FROM IT, AND A ROOT DISK CLONED FROM THE GOLDEN, AS A
	// WORKSPACE'S IS.
	rbd("create", cfg.ImagePool+"/"+image, "--size", "64M")
	rbd("snap", "create", cfg.ImagePool+"/"+image+"@"+imageGen)
	rbd("clone", cfg.ImagePool+"/"+image+"@"+imageGen, cfg.CachePool+"/"+golden)
	rbd("snap", "create", cfg.CachePool+"/"+golden+"@"+goldenGen)

	device, err := c.CloneGolden(t.Context(), golden+"@"+goldenGen, root)
	if err != nil {
		t.Fatalf("CloneGolden: %v", err)
	}

	write := func(path string, at int64, data []byte, flush bool) {
		t.Helper()

		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := f.WriteAt(data, at); err != nil {
			t.Fatal(err)
		}

		if flush {
			if err := f.Sync(); err != nil {
				t.Fatal(err)
			}
		}

		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}

	read := func(path string, at, n int64) []byte {
		t.Helper()

		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()

		buf := make([]byte, n)
		if _, err := f.ReadAt(buf, at); err != nil {
			t.Fatal(err)
		}

		return buf
	}

	held := make([]byte, 1<<20)
	if _, err := rand.Read(held); err != nil {
		t.Fatal(err)
	}

	write(device, 4<<20, held, true)

	// THE SUSPENSION WHILE THE ROOT IS MAPPED: its diff clean with nothing written since; dirty after
	// a flushed kernel write.
	if err := c.SnapshotSuspension(t.Context(), root, deployment, workspace, generation); err != nil {
		t.Fatalf("SnapshotSuspension: %v", err)
	}

	handle := cfg.CachePool + "/" + root

	if clean, err := c.diffClean(t.Context(), handle, generation); err != nil || !clean {
		t.Fatalf("the diff of a mapped root with nothing written since = %t, %v; want clean", clean, err)
	}

	// AN UNFLUSHED WRITE IS WHAT THE CALLER'S FLUSH IS FOR: recorded, not judged, with the device
	// held open as a VMM holds it, since the last close of a block device syncs it.
	holder, err := os.OpenFile(device, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := holder.WriteAt([]byte("unflushed"), 20<<20); err != nil {
		t.Fatal(err)
	}

	unflushed, err := c.diffClean(t.Context(), handle, generation)
	t.Logf("measured: the diff after an unflushed kernel write, the device held open, answers clean=%t, %v",
		unflushed, err)

	if err := holder.Close(); err != nil {
		t.Fatal(err)
	}

	write(device, 24<<20, []byte("flushed"), true)

	if clean, err := c.diffClean(t.Context(), handle, generation); err != nil || clean {
		t.Fatalf("the diff after a flushed kernel write = %t, %v; want written", clean, err)
	}

	// A DIRTY SUSPENSION IS REFUSED ON ADOPTION, and taken again it is clean.
	if err := c.SnapshotSuspension(t.Context(), root, deployment, workspace, generation); err == nil ||
		!strings.Contains(err.Error(), "with writes since it") {
		t.Fatalf("a suspension written to since was adopted, or refused for another reason: %v", err)
	}

	if err := c.SnapshotSuspension(t.Context(), root, deployment, workspace, generation); err != nil {
		t.Fatalf("SnapshotSuspension taken again: %v", err)
	}

	if err := c.SnapshotSuspension(t.Context(), root, deployment, workspace, generation); err != nil {
		t.Fatalf("SnapshotSuspension asked again: %v", err)
	}

	// RENAMED WHILE MAPPED, AND LET GO OF BY ITS OLD NAME WITH NOTHING REMOVED.
	if err := c.RenameSuspension(t.Context(), root, deployment, generation); err != nil {
		t.Fatalf("RenameSuspension: %v", err)
	}

	if err := c.RenameSuspension(t.Context(), root, deployment, generation); err != nil {
		t.Fatalf("RenameSuspension asked again: %v", err)
	}

	if err := c.DiscardRoot(t.Context(), root); err != nil {
		t.Fatalf("the teardown's DiscardRoot: %v", err)
	}

	if devices := rbd("device", "list", "--format", "json"); strings.Contains(devices, `"`+root+`"`) {
		t.Fatalf("the renamed root is still mapped: %s", devices)
	}

	if trash := rbd("trash", "ls", cfg.CachePool); strings.Contains(trash, root) ||
		strings.Contains(trash, SuspendedPrefix+generation) {
		t.Fatalf("the teardown moved something to the trash: %s", trash)
	}

	// THE GENERATION KEPT THROUGH A GOLDEN IN THE TRASH, as a reclaim leaves it.
	if got, err := c.SuspendedGenerations(t.Context(), image); err != nil || !slices.Contains(got, imageGen) {
		t.Fatalf("SuspendedGenerations = %v, %v; want %s", got, err, imageGen)
	}

	rbd("snap", "rm", cfg.CachePool+"/"+golden+"@"+goldenGen)
	rbd("trash", "mv", cfg.CachePool+"/"+golden)

	if got, err := c.SuspendedGenerations(t.Context(), image); err != nil || !slices.Contains(got, imageGen) {
		t.Fatalf("SuspendedGenerations through a trashed golden = %v, %v; want %s", got, err, imageGen)
	}

	// RESUMED UNDER ANOTHER NAME WITH WHAT IT HELD, MAPPED ONCE WHEN ASKED AGAIN.
	resumed, err := c.ResumeRoot(t.Context(), generation, deployment, workspace, resumedRoot)
	if err != nil {
		t.Fatalf("ResumeRoot: %v", err)
	}

	if !bytes.Equal(read(resumed, 4<<20, int64(len(held))), held) {
		t.Fatal("the resumed root does not hold what the suspended one did")
	}

	again, err := c.ResumeRoot(t.Context(), generation, deployment, workspace, resumedRoot)
	if err != nil || again != resumed {
		t.Fatalf("ResumeRoot asked again = %q, %v; want %q", again, err, resumed)
	}

	if n := strings.Count(rbd("device", "list", "--format", "json"), `"`+resumedRoot+`"`); n != 1 {
		t.Fatalf("the resumed root is mapped %d times", n)
	}

	// THE UNWIND RENAMES IT BACK, AND A RESUME TAKES IT AGAIN.
	if err := c.ReturnSuspendedRoot(t.Context(), resumedRoot, deployment, generation); err != nil {
		t.Fatalf("ReturnSuspendedRoot: %v", err)
	}

	if images := rbd("ls", cfg.CachePool); !strings.Contains(images, SuspendedPrefix+generation) ||
		strings.Contains(images, resumedRoot) {
		t.Fatalf("after the unwind the pool lists %s", images)
	}

	resumed, err = c.ResumeRoot(t.Context(), generation, deployment, workspace, resumedRoot)
	if err != nil {
		t.Fatalf("ResumeRoot after the unwind: %v", err)
	}

	// A DISCARD WHILE A RESUMED ROOT CARRIES IT IS REFUSED.
	if err := c.DiscardSuspended(t.Context(), generation, deployment, workspace); err == nil ||
		!strings.Contains(err.Error(), "is carried by") {
		t.Fatalf("a suspension a resumed root carries was discarded, or refused for another reason: %v", err)
	}

	write(resumed, 30<<20, []byte("the resumed guest runs"), true)

	if err := c.RemoveResumedSnapshot(t.Context(), resumedRoot, deployment, generation); err != nil {
		t.Fatalf("RemoveResumedSnapshot: %v", err)
	}

	if snaps := rbd("snap", "ls", "--all", cfg.CachePool+"/"+resumedRoot); strings.Contains(snaps, generation) {
		t.Fatalf("the resumed root still lists its suspension: %s", snaps)
	}

	if err := c.DiscardSuspended(t.Context(), generation, deployment, workspace); err != nil {
		t.Fatalf("a suspension no disk carries: DiscardSuspended = %v", err)
	}

	// A SECOND SUSPENSION, DISCARDED AND PURGED.
	if err := c.SnapshotSuspension(t.Context(), resumedRoot, deployment, workspace, second); err != nil {
		t.Fatalf("the second SnapshotSuspension: %v", err)
	}

	if err := c.RenameSuspension(t.Context(), resumedRoot, deployment, second); err != nil {
		t.Fatalf("the second RenameSuspension: %v", err)
	}

	if err := c.DiscardRoot(t.Context(), resumedRoot); err != nil {
		t.Fatalf("the second teardown: %v", err)
	}

	if err := c.DiscardSuspended(t.Context(), second, deployment, workspace); err != nil {
		t.Fatalf("DiscardSuspended: %v", err)
	}

	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Logf("the first purge: %v", err)
	}

	if trash := rbd("trash", "ls", cfg.CachePool); strings.Contains(trash, SuspendedPrefix+second) {
		t.Fatalf("the purge left the discarded suspension: %s", trash)
	}

	// A CHECKOUT VOLUME'S SUSPENSION, JUDGED BY THE SAME DIFF.
	if err := c.ClaimWorkspaceVolume(t.Context(), volume, deployment, size); err != nil {
		t.Fatalf("ClaimWorkspaceVolume: %v", err)
	}

	vdev, err := c.MapWorkspaceVolume(t.Context(), volume, deployment)
	if err != nil {
		t.Fatalf("MapWorkspaceVolume: %v", err)
	}

	write(vdev, 0, held, true)

	if err := c.SnapshotVolumeGeneration(t.Context(), volume, deployment, generation); err != nil {
		t.Fatalf("SnapshotVolumeGeneration: %v", err)
	}

	if clean, err := c.VolumeGenerationClean(t.Context(), volume, deployment, generation); err != nil || !clean {
		t.Fatalf("a mapped volume with nothing written since = %t, %v", clean, err)
	}

	write(vdev, 8<<20, []byte("written"), true)

	if clean, err := c.VolumeGenerationClean(t.Context(), volume, deployment, generation); err != nil || clean {
		t.Fatalf("a volume written through the kernel = %t, %v; want written", clean, err)
	}

	if err := c.UnmapWorkspaceVolume(t.Context(), volume, deployment); err != nil {
		t.Fatalf("UnmapWorkspaceVolume: %v", err)
	}

	if err := c.DiscardWorkspaceVolume(t.Context(), volume, deployment); err != nil {
		t.Fatalf("DiscardWorkspaceVolume with its suspension: %v", err)
	}
}
