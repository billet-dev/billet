//go:build linux

package thinroot

import (
	"context"
	"crypto/rand"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/realsandbox"
	"github.com/billet-dev/billet/internal/store/ceph"
	"github.com/billet-dev/billet/internal/thinpool"
)

// A NODE WHOSE IMAGE POOL CHANGED BOOTS THE NEW POOL'S GENERATION, on real Ceph and a real pool (#2412): one
// generation's name in two image pools of one cluster, of different contents. While a root disk still reads the old
// pool's origin, a launch is made in the store, from the new pool; once nothing reads it, another origin is made and
// the old one unmapped and released. Opt-in, as root: BILLET_REAL_THINROOT_POOLS=1 with the Ceph variables
// TestARealThinRoot reads, and BILLET_CEPH_NEXT_IMAGE_POOL naming a second image pool of that throwaway cluster.
func TestARealRootDiskIsOfTheConfiguredImagePool(t *testing.T) {
	if os.Getenv("BILLET_REAL_THINROOT_POOLS") != "1" {
		t.Skip("BILLET_REAL_THINROOT_POOLS is unset; this test maps devices and writes to real Ceph pools")
	}

	ctx := t.Context()
	bin := os.Getenv("BILLET_CEPH_RBD")
	// NEVER PRODUCTION'S CLUSTER OR POOLS (#1701), refused before anything is made; the second pool is that cluster's.
	before := realsandbox.Ceph(t, realsandbox.StoreCeph)
	after := before
	after.ImagePool = os.Getenv("BILLET_CEPH_NEXT_IMAGE_POOL")

	if after.ImagePool == "" || after.ImagePool == before.ImagePool || after.ImagePool == before.CachePool {
		t.Fatalf("BILLET_CEPH_NEXT_IMAGE_POOL is %q, want a second image pool", after.ImagePool)
	}

	run := func(name string, args ...string) string {
		t.Helper()

		out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v: %s", name, args, err, out)
		}

		return strings.TrimSpace(string(out))
	}
	rbd := func(args ...string) string { return run(bin, append(realsandbox.CephArgs(before), args...)...) }
	cleanup := func(name string, args ...string) {
		if out, err := exec.CommandContext(context.WithoutCancel(ctx), name, args...).CombinedOutput(); err != nil {
			t.Logf("cleanup: %s %v: %v: %s", name, args, err, out)
		}
	}

	tag := strings.ToLower(rand.Text())
	golden := "billet-test-pools-" + tag
	generation := golden + "@g1"
	mnt := t.TempDir()

	// ONE NAME IN BOTH POOLS, each an ext4 filesystem that says which it is.
	for _, pool := range []string{before.ImagePool, after.ImagePool} {
		image := pool + "/" + golden
		rbd("create", image, "--size", "128M")
		t.Cleanup(func() {
			cleanup(bin, append(realsandbox.CephArgs(before), "snap", "purge", image)...)
			cleanup(bin, append(realsandbox.CephArgs(before), "rm", image)...)
		})

		writer := rbd("device", "map", image)
		run("mkfs.ext4", "-q", writer)
		run("mount", writer, mnt)

		if err := os.WriteFile(filepath.Join(mnt, "pool"), []byte(pool), 0o600); err != nil {
			t.Fatal(err)
		}

		run("umount", mnt)
		rbd("device", "unmap", writer)
		rbd("snap", "create", pool+"/"+generation)
	}

	// THE POOL: loop devices, formatted once.
	loop := func(name string, size int64) string {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.Truncate(path, size); err != nil {
			t.Fatal(err)
		}

		dev := run("losetup", "--find", "--show", path)
		t.Cleanup(func() { cleanup("losetup", "-d", dev) })

		return dev
	}
	poolName := "billet-test-pools-" + tag[:8]

	pool, err := thinpool.New(poolName, loop("meta", 64<<20), loop("data", 512<<20), realRun)
	if err != nil {
		t.Fatal(err)
	}

	if err := pool.Format(ctx); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { cleanup("dmsetup", "remove", "--retry", poolName) })

	dir, prefix := t.TempDir(), ceph.OriginPrefixFor("billet-test", tag)
	configured := func(cfg config.CephConfig) (*ceph.Client, *Disk) {
		store, err := ceph.New(cfg, ceph.WithBinary(bin), ceph.WithCephBinary(os.Getenv("BILLET_CEPH_CLI")))
		if err != nil {
			t.Fatal(err)
		}

		disk, err := New(slog.New(slog.DiscardHandler), store, pool, dir, prefix, 85)
		if err != nil {
			t.Fatal(err)
		}

		disk.autoPurge = false

		return store, disk
	}
	oldStore, oldDisk := configured(before)
	newStore, newDisk := configured(after)

	made := map[string]string{}
	launch := func(disk *Disk, name, want string, thin bool) {
		t.Helper()

		// A VOLUME'S OWN RECORD, unless the launch says it was made in a store.
		made[name] = RootStore

		device, err := disk.CloneRootRecording(ctx, generation, name, 0, func(store string) error {
			made[name] = store

			return nil
		})
		if err != nil {
			t.Fatalf("CloneRootRecording %s: %v", name, err)
		}

		run("mount", "-o", "ro,noload", device, mnt)
		got, err := os.ReadFile(filepath.Join(mnt, "pool"))
		run("umount", mnt)

		if err != nil || string(got) != want {
			t.Fatalf("%s boots the generation of %q (%v), want %s's", name, got, err, want)
		}

		if inPool := strings.HasPrefix(device, "/dev/mapper/"); inPool != thin {
			t.Fatalf("%s was made at %s, on the root pool %t, want %t", name, device, inPool, thin)
		}
	}
	discard := func(ctx context.Context, name string) error {
		store, ok := made[name]
		if !ok {
			return nil
		}

		delete(made, name)

		return newDisk.DiscardRootRecorded(ctx, name, store)
	}
	origins := func() []string {
		t.Helper()

		names, err := newStore.Origins(ctx, prefix)
		if err != nil {
			t.Fatal(err)
		}

		return names
	}

	names := []string{"billet-test-a-" + tag, "billet-test-b-" + tag, "billet-test-c-" + tag}

	t.Cleanup(func() {
		ctx := context.WithoutCancel(ctx)
		for _, name := range names {
			if err := discard(ctx, name); err != nil {
				t.Logf("cleanup: %v", err)
			}
		}

		if _, err := newDisk.PurgeTrash(ctx); err != nil {
			t.Logf("cleanup: %v", err)
		}

		if _, err := newDisk.Reclaim(ctx); err != nil {
			t.Logf("cleanup: %v", err)
		}

		if _, err := newStore.PurgeTrash(ctx); err != nil {
			t.Logf("cleanup: %v", err)
		}
	})

	launch(oldDisk, names[0], before.ImagePool, true)

	old := origins()
	if len(old) != 1 {
		t.Fatalf("a launch made the origins %v, want one", old)
	}

	// READ STILL: the launch after the change is the new pool's, made in the store, and the old origin stays.
	launch(newDisk, names[1], after.ImagePool, false)

	if now := origins(); !slices.Equal(now, old) {
		t.Fatalf("a launch beside a volume of the old pool left the origins %v, want %v", now, old)
	}

	for _, name := range names[:2] {
		if err := discard(ctx, name); err != nil {
			t.Fatalf("discard %s: %v", name, err)
		}
	}

	if _, err := newDisk.PurgeTrash(ctx); err != nil {
		t.Fatal(err)
	}

	if left := origins(); len(left) != 0 {
		t.Fatalf("with nothing reading it the old origin is still there: %v", left)
	}

	// READ BY NOTHING AND STILL RECORDED, as a node that stopped between a last discard and its purge leaves one.
	unread, err := oldStore.CreateOrigin(ctx, prefix, generation)
	if err != nil {
		t.Fatal(err)
	}

	held, err := oldStore.MapOrigin(ctx, generation, unread)
	if err != nil {
		t.Fatal(err)
	}

	if err := held.Close(); err != nil {
		t.Fatal(err)
	}

	reg, err := thinpool.OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := reg.RecordOrigin(unread, generation); err != nil {
		t.Fatal(err)
	}

	launch(newDisk, names[2], after.ImagePool, true)

	if now := origins(); len(now) != 1 || slices.Contains(now, unread) {
		t.Fatalf("the launch left the origins %v, want one that is not %s", now, unread)
	}

	if strings.Contains(rbd("device", "list"), unread) {
		t.Errorf("the old pool's origin %s is still mapped", unread)
	}
}
