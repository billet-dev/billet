//go:build linux

package ceph

import (
	"context"
	"crypto/sha256"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/realsandbox"
)

// WHAT KEEPS A GENERATION'S DATA ONCE IT IS IN THE TRASH IS rbd (#2583), through the client
// billet runs. One a clone reads and one a client holds open are refused by removeCacheImage;
// moved there by hand, as a clone or an open racing the move would leave them, the purge
// deletes neither and the clone reads what it read; and once each is free the purge deletes it,
// the writer its snapshot was cloned from with it.
//
// Opt-in, as root: BILLET_REAL_CEPH_GENERATION_TRASH=1, with BILLET_CEPH_RBD, BILLET_CEPH_CONF,
// BILLET_CEPH_IMAGE_POOL, BILLET_CEPH_CACHE_POOL and BILLET_CEPH_USER naming a throwaway cluster's
// (realsandbox refuses production's).
func TestARealGenerationInTheTrashIsKeptWhileAnythingReadsIt(t *testing.T) {
	if os.Getenv("BILLET_REAL_CEPH_GENERATION_TRASH") != "1" {
		t.Skip("BILLET_REAL_CEPH_GENERATION_TRASH is unset; this test writes to a real Ceph pool")
	}

	bin := os.Getenv("BILLET_CEPH_RBD")
	// NEVER PRODUCTION'S CLUSTER OR POOLS (#1701), refused before anything is made.
	cfg := realsandbox.Ceph(t, realsandbox.StoreCeph)

	must := func(args ...string) []byte {
		t.Helper()

		out, err := realRBD(t.Context(), bin, cfg, args...)
		if err != nil {
			t.Fatalf("rbd %v: %v: %s", args, err, out)
		}

		return out
	}

	c, err := New(cfg, WithBinary(bin))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	name := func(kind string) string {
		n, err := cacheName(kind, time.Now())
		if err != nil {
			t.Fatalf("cacheName: %v", err)
		}

		return cfg.CachePool + "/" + n
	}
	content := func(image string) [32]byte {
		return sha256.Sum256(must("export", "--no-progress", image, "-"))
	}
	inTrash := func(image string) bool {
		t.Helper()

		entries, err := c.trashEntries(t.Context())
		if err != nil {
			t.Fatalf("list the trash: %v", err)
		}

		return slices.ContainsFunc(entries, func(e cacheTrashImage) bool { return cfg.CachePool+"/"+e.Name == image })
	}
	trashID := func(image string) string {
		t.Helper()

		entries, err := c.trashEntries(t.Context())
		if err != nil {
			t.Fatalf("list the trash: %v", err)
		}
		for _, e := range entries {
			if cfg.CachePool+"/"+e.Name == image {
				return e.ID
			}
		}
		t.Fatalf("%s is not in the trash", image)

		return ""
	}
	filled := func(kind string) string {
		image := name(kind)
		must("create", image, "--size", "64M", "--image-feature", cacheImageFeatures)
		must("bench", "--io-type", "write", "--io-size", "4M", "--io-total", "64M", image)
		must("snap", "create", "--no-progress", image+"@g")

		return image
	}
	purge := func() error {
		_, err := c.PurgeTrash(t.Context())

		return err
	}

	// A LINEAGE AS A PUBLICATION LEAVES IT: a retired writer, its generation, and a clone of that.
	writer := filled("v")
	generation, child := name("g"), name("v")
	must("clone", writer+"@g", generation, "--image-feature", cacheImageFeatures)
	must("snap", "create", "--no-progress", generation+"@g")
	must("clone", generation+"@g", child, "--image-feature", cacheImageFeatures)
	must("snap", "purge", "--no-progress", writer)
	must("trash", "mv", writer)
	before := content(child)

	if gone, err := c.evictGeneration(t.Context(), strings.TrimPrefix(generation, cfg.CachePool+"/"), generation,
		0, time.Now(), nil); gone || err != nil {
		t.Fatalf("evictGeneration of one a clone reads = %v, %v; want it kept and nothing said", gone, err)
	}
	must("info", generation)

	// A CLONE IN THE TRASH READS IT STILL.
	must("trash", "mv", child)
	if err := c.removeCacheImage(t.Context(), generation); !isImageNotEmpty(err) {
		t.Fatalf("removeCacheImage with its clone in the trash = %v, want it said still cloned", err)
	}
	must("trash", "restore", "--pool", cfg.CachePool, "--image-id", trashID(child))

	must("trash", "mv", generation)
	if err := purge(); err != nil {
		t.Fatalf("PurgeTrash with a clone reading its generation: %v", err)
	}
	if !inTrash(generation) || !inTrash(writer) || content(child) != before {
		t.Fatal("the purge deleted a generation a clone reads, or changed what the clone holds")
	}

	must("rm", "--no-progress", child)
	if err := purge(); err != nil {
		t.Fatalf("PurgeTrash once the clone is gone: %v", err)
	}
	// ASKED AGAIN BY THE HOUR where another client removed the clone, so a new client asks now.
	if c, err = New(cfg, WithBinary(bin)); err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := purge(); err != nil || inTrash(generation) || inTrash(writer) {
		t.Fatalf("PurgeTrash = %v, want the generation and its writer deleted in one pass", err)
	}

	// ONE HELD OPEN, as a mapping on another node holds it.
	open := filled("g")
	want := content(open)
	must("snap", "purge", "--no-progress", open)

	ctx, stop := context.WithCancel(t.Context())
	defer stop()

	holder := exec.CommandContext(ctx, bin, append(realsandbox.CephArgs(cfg),
		"bench", "--io-type", "read", "--io-size", "4K", "--io-threads", "1", "--io-total", "1T", open)...)
	if err := holder.Start(); err != nil {
		t.Fatalf("hold %s open: %v", open, err)
	}

	held := false
	for range 50 {
		if held = strings.Contains(string(must("status", open)), "watcher="); held {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !held {
		t.Fatal("rbd never said a client holds the image open, so nothing below would prove anything")
	}

	if err := c.removeCacheImage(t.Context(), open); err == nil || isImageNotEmpty(err) {
		t.Fatalf("removeCacheImage of one held open = %v, want it refused", err)
	}

	if content(open) != want {
		t.Fatal("the generation held open changed")
	}

	must("trash", "mv", open)
	// ANOTHER CLIENT DELETING IT IS REFUSED THE SAME WAY, so it is said only once it has lasted.
	if err := purge(); err != nil || !inTrash(open) {
		t.Fatalf("PurgeTrash = %v, want the generation held open kept and nothing said yet", err)
	}
	c.clock = func() time.Time { return time.Now().Add(refusedLimit) }
	if err := purge(); err == nil || !inTrash(open) {
		t.Fatalf("PurgeTrash an hour on = %v, want the generation held open kept and said", err)
	}
	c.clock = time.Now

	stop()
	if err := holder.Wait(); err == nil {
		t.Fatal("the client holding the image open ended by itself, not by the kill")
	}

	// A KILLED CLIENT'S WATCH OUTLIVES IT FOR ABOUT HALF A MINUTE.
	for range 12 {
		if err = purge(); err == nil && !inTrash(open) {
			break
		}
		time.Sleep(5 * time.Second)
	}
	if err != nil || inTrash(open) {
		t.Fatalf("PurgeTrash = %v, want the generation deleted once nothing holds it", err)
	}
}
