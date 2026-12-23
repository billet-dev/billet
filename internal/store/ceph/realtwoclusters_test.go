//go:build linux

package ceph

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/realsandbox"
)

// TWO REAL CLUSTERS' IMAGES OF ONE NAME, MAPPED ON ONE HOST (#2394): a root's discard lets go of its own cluster's alone,
// and a workspace volume's and an origin's unmap, which rbd is asked for by name, are refused while the other cluster's
// is mapped and made once it is not. The other cluster's mapping is read from the kernel after each.
//
// NEVER ON A HOST WHOSE DISKS ARE A PRODUCTION CLUSTER'S: what it proves is that no other cluster's mapping is let go of,
// so it refuses to begin while the kernel holds any mapping. Opt-in, as root: BILLET_REAL_CEPH_TWO=1, with
// BILLET_CEPH_RBD, BILLET_CEPH_CLI and the clusters and pools realsandbox.StoreCeph and OtherStoreCeph read, whose cache
// pools share a name.
func TestARealUnmapLeavesAnotherClustersImageOfTheNameMapped(t *testing.T) {
	if os.Getenv("BILLET_REAL_CEPH_TWO") != "1" {
		t.Skip("BILLET_REAL_CEPH_TWO is unset; this test writes to two real Ceph clusters and maps devices")
	}

	const devices = "/sys/bus/rbd/devices"

	if held, err := filepath.Glob(devices + "/*"); err != nil || len(held) > 0 {
		t.Fatalf("this host already maps %v (%v), and nothing here may risk one", held, err)
	}

	bin := os.Getenv("BILLET_CEPH_RBD")
	own, other := realsandbox.Ceph(t, realsandbox.StoreCeph), realsandbox.Ceph(t, realsandbox.OtherStoreCeph)

	if own.FSID == "" || own.FSID == other.FSID || own.CachePool != other.CachePool {
		t.Fatalf("the clusters are %q and %q and their cache pools %q and %q; want two clusters and one pool name",
			own.FSID, other.FSID, own.CachePool, other.CachePool)
	}

	c, err := New(own, WithBinary(bin), WithCephBinary(os.Getenv("BILLET_CEPH_CLI")))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	onOwn := func(t *testing.T, args ...string) {
		t.Helper()

		out, err := realRBD(t.Context(), bin, own, args...)
		if err != nil {
			t.Fatalf("rbd %v: %v: %s", args, err, out)
		}
	}
	onOther := func(t *testing.T, args ...string) string {
		t.Helper()

		out, err := realRBD(t.Context(), bin, other, args...)
		if err != nil {
			t.Fatalf("the other cluster's rbd %v: %v: %s", args, err, out)
		}

		return strings.TrimSpace(string(out))
	}

	// mappedFrom counts the kernel's mappings of name by their cluster.
	mappedFrom := func(t *testing.T, name string) map[string]int {
		t.Helper()

		from := map[string]int{}

		entries, err := os.ReadDir(devices)
		if err != nil {
			t.Fatal(err)
		}

		for _, e := range entries {
			read := func(attr string) string {
				raw, err := os.ReadFile(filepath.Join(devices, e.Name(), attr))
				if err != nil {
					t.Fatal(err)
				}

				return strings.TrimSpace(string(raw))
			}

			if read("name") == name {
				from[read("cluster_fsid")]++
			}
		}

		return from
	}
	want := func(t *testing.T, what, name string, ours, theirs int) {
		t.Helper()

		if got := mappedFrom(t, name); got[own.FSID] != ours || got[other.FSID] != theirs {
			t.Fatalf("%s, %s is mapped %v, want %d from its own cluster and %d from the other", what, name, got, ours, theirs)
		}
	}
	// alsoElsewhere maps an image of name from the other cluster and answers how to let go of it, by its device.
	alsoElsewhere := func(t *testing.T, name string) func() {
		t.Helper()

		onOther(t, "create", other.CachePool+"/"+name, "--size", "16M")
		device := onOther(t, "device", "map", other.CachePool+"/"+name)

		if !strings.HasPrefix(device, "/dev/rbd") {
			t.Fatalf("the other cluster's map answered %q", device)
		}

		gone := false
		release := func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
			defer cancel()

			if gone {
				return
			}

			gone = true

			// THE DEVICE MAY BE ANOTHER'S BY NOW if the code under test let go of it.
			if mappedFrom(t, name)[other.FSID] == 0 {
				t.Errorf("the other cluster's %s was let go of", name)
			} else if out, err := realRBD(ctx, bin, other, "device", "unmap", device); err != nil {
				t.Errorf("unmap %s: %v: %s", device, err, out)
			}

			if out, err := realRBD(ctx, bin, other, "rm", other.CachePool+"/"+name); err != nil {
				t.Errorf("remove the other cluster's %s: %v: %s", name, err, out)
			}
		}
		t.Cleanup(release)

		return release
	}
	refused := func(t *testing.T, what string, err error) {
		t.Helper()

		if err == nil || !strings.Contains(err.Error(), other.FSID) {
			t.Fatalf("%s answered %v, want a refusal naming the other cluster", what, err)
		}
	}

	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	id := hex.EncodeToString(nonce)

	golden := "billet-test-two-" + id
	generation := golden + "@g1"

	onOwn(t, "create", own.ImagePool+"/"+golden, "--size", "16M")
	onOwn(t, "snap", "create", own.ImagePool+"/"+generation)

	// A ROOT, unmapped by its device.
	t.Run("a root", func(t *testing.T) {
		root := "billet-two-" + id
		if _, err := c.CloneRoot(t.Context(), generation, root, 0); err != nil {
			t.Fatalf("CloneRoot: %v", err)
		}

		release := alsoElsewhere(t, root)
		want(t, "cloned", root, 1, 1)

		if err := c.DiscardRoot(t.Context(), root); err != nil {
			t.Fatalf("DiscardRoot: %v", err)
		}

		want(t, "discarded", root, 0, 1)
		release()
	})

	// A WORKSPACE'S VOLUME, unmapped by its name.
	t.Run("a workspace volume", func(t *testing.T) {
		volume := WorkspaceVolumePrefix + id
		if err := c.ClaimWorkspaceVolume(t.Context(), volume, "two-"+id, 16<<20); err != nil {
			t.Fatalf("ClaimWorkspaceVolume: %v", err)
		}

		if _, err := c.MapWorkspaceVolume(t.Context(), volume, "two-"+id); err != nil {
			t.Fatalf("MapWorkspaceVolume: %v", err)
		}

		release := alsoElsewhere(t, volume)

		refused(t, "the volume's unmap", c.UnmapWorkspaceVolume(t.Context(), volume, "two-"+id))
		want(t, "refused", volume, 1, 1)
		release()

		if err := c.UnmapWorkspaceVolume(t.Context(), volume, "two-"+id); err != nil {
			t.Fatalf("UnmapWorkspaceVolume alone: %v", err)
		}

		if err := c.DiscardWorkspaceVolume(t.Context(), volume, "two-"+id); err != nil {
			t.Fatalf("DiscardWorkspaceVolume alone: %v", err)
		}

		want(t, "discarded", volume, 0, 0)
	})

	// ONE ITS OWN CLUSTER NO LONGER HOLDS, whose image has no id left to tell the other cluster's mapping by.
	t.Run("a removed workspace volume", func(t *testing.T) {
		volume := WorkspaceVolumePrefix + "0" + id[1:]
		if volume == WorkspaceVolumePrefix+id {
			volume = WorkspaceVolumePrefix + "1" + id[1:]
		}

		release := alsoElsewhere(t, volume)

		refused(t, "the removed volume's unmap", c.UnmapWorkspaceVolume(t.Context(), volume, "two-"+id))
		want(t, "refused", volume, 0, 1)
		release()
	})

	// AN ORIGIN, unmapped by its name.
	t.Run("an origin", func(t *testing.T) {
		origin, err := c.CreateOrigin(t.Context(), OriginPrefixFor("billet-test", id), generation)
		if err != nil {
			t.Fatalf("CreateOrigin: %v", err)
		}

		held, err := c.MapOrigin(t.Context(), generation, origin)
		if err != nil {
			t.Fatalf("MapOrigin: %v", err)
		}

		if err := held.Close(); err != nil {
			t.Fatal(err)
		}

		release := alsoElsewhere(t, origin)

		refused(t, "the origin's release", c.ReleaseOrigin(t.Context(), origin))
		want(t, "refused", origin, 1, 1)
		release()

		if err := c.ReleaseOrigin(t.Context(), origin); err != nil {
			t.Fatalf("ReleaseOrigin alone: %v", err)
		}

		want(t, "released", origin, 0, 0)
	})

	if held, err := filepath.Glob(devices + "/*"); err != nil || len(held) > 0 {
		t.Errorf("this host still maps %v (%v)", held, err)
	}
}
