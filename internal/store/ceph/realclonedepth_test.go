//go:build linux

package ceph

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/realsandbox"
)

// A KEY'S CHAIN ON A REAL CLUSTER STAYS INSIDE WHAT THE KERNEL CLIENT MAPS (#2592), over its
// first chain and the one after a whole copy, whose depths differ by one. Every ancestor is
// counted by asking rbd for each image's parent, never from what billet recorded, and every
// volume is one the kernel mapped and a job's write went through.
//
// Opt-in, as root: BILLET_REAL_CEPH_CLONE_DEPTH=1, with BILLET_CEPH_RBD naming the rbd command
// and the cluster and pools realsandbox.StoreCeph reads, never production's.
func TestARealKeysChainStaysInsideTheKernels(t *testing.T) {
	if os.Getenv("BILLET_REAL_CEPH_CLONE_DEPTH") != "1" {
		t.Skip("BILLET_REAL_CEPH_CLONE_DEPTH is unset; this test writes to a real Ceph pool and maps devices")
	}

	bin := os.Getenv("BILLET_CEPH_RBD")
	// NEVER PRODUCTION'S CLUSTER OR POOLS (#1701), refused before anything is made.
	cfg := realsandbox.Ceph(t, realsandbox.StoreCeph)

	// NO JOB'S SESSION names a volume here, which eviction asks before it takes one.
	c, err := New(cfg, WithBinary(bin), WithCacheSessions(func() (func(string) bool, error) {
		return func(string) bool { return false }, nil
	}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}

	key := "billet-test-depth/" + hex.EncodeToString(nonce) + "/go"

	var handles []string

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		realRemoveKeys(ctx, t, bin, cfg.CachePool, c, handles, key)
	})

	// ancestors walks an image's parents, by id once one is in the trash.
	ancestors := func(handle string) int {
		t.Helper()

		args := []string{"--format", "json", "info", handle}
		for n := 0; ; n++ {
			out, err := realRBD(t.Context(), bin, cfg, args...)
			if err != nil {
				t.Fatalf("rbd %v: %v: %s", args, err, out)
			}

			var info struct {
				Parent *struct {
					Image string `json:"image"`
					ID    string `json:"id"`
				} `json:"parent"`
			}
			if err := json.Unmarshal(out, &info); err != nil {
				t.Fatalf("rbd %v answered %q: %v", args, out, err)
			}
			if info.Parent == nil {
				return n
			}

			args = []string{"--format", "json", "info", "-p", cfg.CachePool, "--image-id", info.Parent.ID}
		}
	}

	volume, err := c.Create(t.Context(), key, 64<<20)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	handles = append(handles, volume.Handle)
	if out, err := exec.CommandContext(t.Context(), "mkfs.ext4", "-q", "-F", volume.Device).CombinedOutput(); err != nil {
		t.Fatalf("mkfs.ext4 %s: %v: %s", volume.Device, err, out)
	}

	previous, deepest := "", 0

	for i := 1; i <= 2*publicationsToCompact+1; i++ {
		if i > 1 {
			if volume, err = c.Clone(t.Context(), key, ""); err != nil {
				t.Fatalf("publication %d: Clone: %v", i, err)
			}
			handles = append(handles, volume.Handle)
			if err := c.RenewActive(t.Context(), volume, time.Now().Add(time.Hour)); err != nil {
				t.Fatalf("publication %d: RenewActive: %v", i, err)
			}
		}

		mapped := ancestors(volume.Handle)
		realWriteInto(t, volume.Device, 1<<20)
		previous = realPublish(t, c, volume, previous)

		// WHAT CLONES THE GENERATION BESIDE A JOB, a merge among them, does it as a job's does.
		other, err := c.Clone(t.Context(), key, "")
		if err != nil {
			t.Fatalf("publication %d: a second Clone: %v", i, err)
		}
		handles = append(handles, other.Handle)
		beside := ancestors(other.Handle)
		if err := c.Discard(t.Context(), other); err != nil {
			t.Fatalf("publication %d: Discard: %v", i, err)
		}

		t.Logf("MEASURED: publication %2d: the job's volume had %2d ancestors, its generation %2d, "+
			"a merge's clone of that %2d", i, mapped, beside-1, beside)
		deepest = max(deepest, mapped, beside)
	}

	if deepest != maxCacheCloneDepth {
		t.Errorf("the deepest image mapped had %d ancestors, want %d", deepest, maxCacheCloneDepth)
	}

	// ONE PASS UNWINDS BOTH CHAINS, asking after each generation only about the writer it was
	// cloned from, which the parent rbd names in the trash is.
	used := time.Now().Add(-2 * supersededGrace).UTC().Format(time.RFC3339Nano)
	images, err := realRBD(t.Context(), bin, cfg, "ls", cfg.CachePool)
	if err != nil {
		t.Fatalf("list the pool: %v: %s", err, images)
	}
	for _, name := range strings.Fields(string(images)) {
		if !generationTrashName(name) {
			continue
		}
		if out, err := realRBD(t.Context(), bin, cfg, "image-meta", "set", cfg.CachePool+"/"+name,
			cacheMetaPrefix+"used_at", used); err != nil {
			t.Fatalf("backdate %s: %v: %s", name, err, out)
		}
	}
	began := time.Now()
	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Errorf("Evict: %v", err)
	}
	entries, err := c.trashEntries(t.Context())
	if err != nil {
		t.Fatalf("list the trash: %v", err)
	}
	t.Logf("MEASURED: one pass took %s and left %d in the trash", time.Since(began).Round(time.Second), len(entries))
	// THE CURRENT GENERATION'S OWN CHAIN STAYS: a writer and a generation below it, and its writer.
	if len(entries) > 3 {
		t.Errorf("one pass left %d entries in the trash, want the current generation's own chain alone: %+v",
			len(entries), entries)
	}
}
