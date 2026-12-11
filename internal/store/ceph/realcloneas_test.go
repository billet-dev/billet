//go:build linux

package ceph

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/realsandbox"
	storecontract "github.com/billet-dev/billet/internal/store"
)

// A CROSS-KEY CLONE ON A REAL CLUSTER (#1720), through the client billet runs: a base key
// published with a filesystem of its own, cloned into a target key by CloneAs, the clone's
// filesystem the base's, the clone snapshotted and published under the target expecting
// nothing, and the base's generation left as it was. Everything it made is removed by the
// digests of its own two keys: their index records, and every image whose metadata names
// one, read back absent.
//
// Opt-in, as root, because it writes to a pool and maps devices: BILLET_REAL_CEPH_CLONEAS=1,
// with BILLET_CEPH_RBD naming the rbd command and the cluster and pools realsandbox.StoreCeph
// reads, never production's.
func TestARealCrossKeyClonePublishesUnderItsTarget(t *testing.T) {
	if os.Getenv("BILLET_REAL_CEPH_CLONEAS") != "1" {
		t.Skip("BILLET_REAL_CEPH_CLONEAS is unset; this test writes to a real Ceph pool and maps devices")
	}

	bin := os.Getenv("BILLET_CEPH_RBD")
	// NEVER PRODUCTION'S CLUSTER OR POOLS (#1701), refused before anything is made.
	cfg := realsandbox.Ceph(t, realsandbox.StoreCeph)

	c, err := New(cfg, WithBinary(bin))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}

	tag := hex.EncodeToString(nonce)
	base := "billet-test-cloneas/" + tag + "/sticky/deps"
	target := "billet-test-cloneas/" + tag + "/sticky-ref/" + tag + "/deps"

	// THE VOLUMES IT WAS GIVEN, by their exact handles, beside every image naming its keys.
	var handles []string

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		realRemoveKeys(ctx, t, bin, cfg.CachePool, c, handles, target, base)
	})

	volume, err := c.Create(t.Context(), base, 64<<20)
	if err != nil {
		t.Fatalf("Create %s: %v", base, err)
	}

	handles = append(handles, volume.Handle)

	if out, err := exec.CommandContext(t.Context(), "mkfs.ext4", "-q", "-F", volume.Device).CombinedOutput(); err != nil {
		t.Fatalf("mkfs.ext4 %s: %v: %s", volume.Device, err, out)
	}

	baseFS := realFilesystemUUID(t, volume.Device)
	baseGeneration := realPublish(t, c, volume, "")

	clone, err := c.CloneAs(t.Context(), base, "", target)
	if err != nil {
		t.Fatalf("CloneAs: %v", err)
	}

	handles = append(handles, clone.Handle)

	if clone.Key != target || clone.Source != base || clone.Generation != baseGeneration {
		t.Fatalf("CloneAs = %+v; want the target's volume of %s's %s", clone, base, baseGeneration)
	}

	if got := realFilesystemUUID(t, clone.Device); got != baseFS {
		t.Fatalf("the clone's filesystem is %s; want the base's %s", got, baseFS)
	}

	if err := c.RenewActive(t.Context(), clone, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("RenewActive of the clone: %v", err)
	}

	// THE JOB'S WRITES, through its filesystem, so the publication's check still holds.
	const written = 16 << 20
	realWriteInto(t, clone.Device, written)

	targetGeneration := realPublish(t, c, clone, "")

	if current, err := c.Current(t.Context(), target); err != nil || current != targetGeneration {
		t.Fatalf("target's Current = %q, %v; want %s", current, err, targetGeneration)
	}

	if current, err := c.Current(t.Context(), base); err != nil || current != baseGeneration {
		t.Fatalf("base's Current = %q, %v; want it untouched, %s", current, err, baseGeneration)
	}

	// WHAT THE POOL HOLDS FOR EACH, by a real `rbd du`: the base's whole filesystem, and the
	// target's own writes over it, held by the writer its generation keeps in the trash.
	count, err := c.KeyBytes(t.Context(), []string{base, target})
	if err != nil || count.Unreadable != 0 || len(count.Short) != 0 || count.Bytes[base] <= 0 ||
		count.Bytes[target] < written {
		t.Fatalf("KeyBytes = %+v, %v; want both counted whole, the base's above nothing and the target's at "+
			"least the %d bytes written into it", count, err, written)
	}

	t.Logf("MEASURED: the pool holds %d bytes for the base and %d for the target's clone of it, %d written",
		count.Bytes[base], count.Bytes[target], written)
}

// realWriteInto writes size random bytes into a file on device's filesystem, synced, and
// unmounts it.
func realWriteInto(t *testing.T, device string, size int) {
	t.Helper()

	mount := t.TempDir()
	if out, err := exec.CommandContext(t.Context(), "mount", device, mount).CombinedOutput(); err != nil {
		t.Fatalf("mount %s: %v: %s", device, err, out)
	}

	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}

	err := os.WriteFile(filepath.Join(mount, "written"), data, 0o600)
	if out, uerr := exec.CommandContext(context.WithoutCancel(t.Context()), "umount", mount).CombinedOutput(); uerr != nil {
		t.Fatalf("umount %s: %v: %s", mount, uerr, out)
	}

	if err != nil {
		t.Fatalf("write into %s: %v", device, err)
	}
}

// realPublish snapshots volume and publishes it under its key, expecting expected, and
// answers the generation.
func realPublish(t *testing.T, c *Client, volume storecontract.Volume, expected string) string {
	t.Helper()

	lease, fence, err := c.AcquireWriter(t.Context(), volume.Key, "real-test", time.Hour)
	if err != nil {
		t.Fatalf("AcquireWriter %s: %v", volume.Key, err)
	}

	candidate, err := c.Snapshot(t.Context(), volume)
	if err != nil {
		t.Fatalf("Snapshot %s: %v", volume.Key, err)
	}

	if candidate.Key != volume.Key {
		t.Fatalf("the candidate is %q's; want %q's", candidate.Key, volume.Key)
	}

	if err := c.PublishCAS(t.Context(), volume.Key, expected, candidate, lease, fence); err != nil {
		t.Fatalf("PublishCAS %s: %v", volume.Key, err)
	}

	return candidate.Generation
}

// realFilesystemUUID is the UUID blkid reads on device.
func realFilesystemUUID(t *testing.T, device string) string {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "blkid", "-o", "value", "-s", "UUID", device).Output()
	if err != nil || strings.TrimSpace(string(out)) == "" {
		t.Fatalf("blkid %s: %v: %q", device, err, out)
	}

	return strings.TrimSpace(string(out))
}

// realRemoveKeys removes what keys left in pool: the volumes handles names, in the pool or
// in its trash, where the store moves a writable volume once it is snapshotted (measured on
// the shared test cluster, 2026-12-08: a trashed clone kept its generation from removal),
// and every image whose metadata names one of keys' digests (each unmapped, its snapshots
// purged, children before parents over a few passes), then each key's index records; and
// reads the pool and its trash back, failing by name on what is still there.
func realRemoveKeys(ctx context.Context, t *testing.T, bin, pool string, c *Client, handles []string,
	keys ...string,
) {
	t.Helper()

	digests := map[string]bool{}
	for _, k := range keys {
		digests[cacheDigest(k)] = true
	}

	rbd := func(args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, bin, append(realsandbox.CephArgs(c.cfg), args...)...).CombinedOutput()
	}

	// try is one removal of many, each tried again on the next pass; what is left is
	// failed by name below.
	try := func(args ...string) {
		if out, err := rbd(args...); err != nil {
			t.Logf("cleanup: rbd %s: %v: %s", strings.Join(args, " "), err, bytes.TrimSpace(out))
		}
	}

	theirs := func() ([]string, error) {
		out, err := rbd("--format", "json", "ls", pool)
		if err != nil {
			return nil, err
		}

		var names []string
		if err := json.Unmarshal(out, &names); err != nil {
			return nil, err
		}

		var mine []string
		for _, name := range names {
			if slices.Contains(handles, pool+"/"+name) {
				mine = append(mine, name)

				continue
			}

			value, err := rbd("image-meta", "get", pool+"/"+name, cacheMetaPrefix+"key")
			if err == nil && digests[strings.TrimSpace(string(value))] {
				mine = append(mine, name)
			}
		}

		return mine, nil
	}

	// trashed is the trash's entries for the volumes handles names, by id.
	trashed := func() (map[string]string, error) {
		out, err := rbd("--format", "json", "trash", "ls", "--all", pool)
		if err != nil {
			return nil, err
		}

		var entries []struct{ ID, Name string }
		if err := json.Unmarshal(out, &entries); err != nil {
			return nil, err
		}

		mine := map[string]string{}
		for _, e := range entries {
			if slices.Contains(handles, pool+"/"+e.Name) {
				mine[e.ID] = e.Name
			}
		}

		return mine, nil
	}

	for range 5 {
		// THE TRASHED CHILDREN FIRST, which keep their parents from removal.
		if gone, err := trashed(); err == nil {
			for id := range gone {
				try("trash", "rm", pool+"/"+id)
			}
		}

		mine, err := theirs()
		if err != nil || len(mine) == 0 {
			continue
		}

		for _, name := range mine {
			image := pool + "/" + name
			try("device", "unmap", image)
			try("--rbd_blocklist_on_break_lock", "false", "snap", "purge", image)
			try("--rbd_blocklist_on_break_lock", "false", "rm", image)
		}
	}

	if out, err := rbd("--format", "json", "image-meta", "list", c.cacheIndex()); err == nil {
		var records map[string]string
		if json.Unmarshal(out, &records) == nil {
			for name := range records {
				for d := range digests {
					if strings.Contains(name, d) {
						if out, err := rbd("image-meta", "remove", c.cacheIndex(), name); err != nil {
							t.Errorf("cleanup: remove the index record %s: %v: %s", name, err, out)
						}
					}
				}
			}
		}
	} else {
		t.Errorf("cleanup: list the cache index: %v: %s", err, out)
	}

	left, err := theirs()
	if err != nil || len(left) > 0 {
		t.Errorf("cleanup: images of %v are left in %s, or could not be told: %v (%v)", keys, pool,
			slices.Sorted(slices.Values(left)), err)
	}

	if inTrash, err := trashed(); err != nil || len(inTrash) > 0 {
		t.Errorf("cleanup: volumes of %v are left in %s's trash, or could not be told: %v (%v)", keys, pool,
			inTrash, err)
	}
}
