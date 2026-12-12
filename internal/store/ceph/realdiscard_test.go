//go:build linux

package ceph

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/realsandbox"
)

// TWO DEPLOYMENTS ON ONE REAL POOL EACH PURGE ONLY THEIR OWN DISCARDS (#1518), through the client
// billet runs: each discards a root disk of its own by removeClone, which records its deployment
// by the image's id before the move; the first's purge deletes its own entry and leaves the
// other's, saying it; the second's then deletes its own; and once both images are gone a pass
// removes their records. A third discard is made before any record exists for it (a disk moved by
// hand, as an older node would), and either purge deletes it as nobody's.
//
// Opt-in, as root: BILLET_REAL_CEPH_DISCARDS=1, with BILLET_CEPH_RBD, BILLET_CEPH_CONF,
// BILLET_CEPH_IMAGE_POOL, BILLET_CEPH_CACHE_POOL and BILLET_CEPH_USER naming a throwaway cluster's
// (realsandbox refuses production's).
func TestARealPoolsTwoDeploymentsEachPurgeOnlyTheirOwnDiscards(t *testing.T) {
	if os.Getenv("BILLET_REAL_CEPH_DISCARDS") != "1" {
		t.Skip("BILLET_REAL_CEPH_DISCARDS is unset; this test writes to a real Ceph pool")
	}

	bin := os.Getenv("BILLET_CEPH_RBD")
	// NEVER PRODUCTION'S CLUSTER OR POOLS (#1701), refused before anything is made.
	cfg := realsandbox.Ceph(t, realsandbox.StoreCeph)

	must := func(args ...string) string {
		t.Helper()

		out, err := realRBD(t.Context(), bin, cfg, args...)
		if err != nil {
			t.Fatalf("rbd %v: %v: %s", args, err, out)
		}

		return strings.TrimSpace(string(out))
	}

	registry := cfg.CachePool + "/" + discardsImage
	_, statErr := realRBD(t.Context(), bin, cfg, "info", registry)
	registryBefore := statErr == nil

	suffix := strings.ToLower(rand.Text()[:8])
	depA, depB := "o3-1518-a-"+suffix, "o3-1518-b-"+suffix

	client := func(deployment string) *Client {
		c, err := New(cfg, WithBinary(bin), WithDeployment(deployment))
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		return c
	}

	a, b := client(depA), client(depB)

	// made creates a root disk of this test's own and answers its name and id, its removal
	// registered by that id.
	made := func() (string, string) {
		t.Helper()

		name, image := realBuilderClone(t, cfg.CachePool)
		must("create", image, "--size", "16M", "--image-feature", "layering,exclusive-lock,object-map,fast-diff")

		var info struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(must("--format", "json", "info", image)), &info); err != nil || info.ID == "" {
			t.Fatalf("read %s's id: %v", image, err)
		}

		t.Cleanup(func() { realRemoveByID(t, bin, cfg, info.ID, name) })

		return name, info.ID
	}

	nameA, idA := made()
	nameB, idB := made()
	nameNone, idNone := made()

	// THE REGISTRY'S KEYS OF THIS TEST'S DEPLOYMENTS GO, and the registry with them if this test
	// made it and it is empty.
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())

		for _, key := range []string{discardKey(depA, idA), discardKey(depB, idB)} {
			// GONE ALREADY IS FINE: the sweep may have taken it. Anything else is said.
			if out, err := realRBD(ctx, bin, cfg, "image-meta", "remove", registry, key); err != nil {
				t.Logf("cleanup: remove %s from %s: %v: %s", key, registry, err, out)
			}
		}

		if registryBefore {
			return
		}

		out, err := realRBD(ctx, bin, cfg, "--format", "json", "image-meta", "list", registry)
		if err != nil {
			return
		}

		if meta := strings.TrimSpace(string(out)); meta != "" && meta != "{}" {
			t.Errorf("cleanup: %s still holds %s", registry, meta)

			return
		}

		if out, err := realRBD(ctx, bin, cfg, "rm", registry); err != nil {
			t.Errorf("cleanup: remove %s: %v: %s", registry, err, out)
		}
	})

	if err := a.removeClone(t.Context(), nameA); err != nil {
		t.Fatalf("dep-a's removeClone = %v", err)
	}

	if err := b.removeClone(t.Context(), nameB); err != nil {
		t.Fatalf("dep-b's removeClone = %v", err)
	}

	// NOBODY'S: moved by hand, recording nothing, as a node of an older billet does.
	must("--rbd_blocklist_on_break_lock", "false", "trash", "mv", cfg.CachePool+"/"+nameNone)

	inTrash := func(id string) bool {
		return slices.ContainsFunc(realTrashEntries(t.Context(), t, bin, cfg), func(e cacheTrashImage) bool {
			return e.ID == id
		})
	}

	records := func() map[string]discardRecord {
		records, _, err := a.readDiscards(t.Context())
		if err != nil {
			t.Fatalf("read the registry: %v", err)
		}

		return records
	}

	if got := records(); got[idA].Deployment != depA || got[idB].Deployment != depB {
		t.Fatalf("the registry records %v, want %s for %s and %s for %s", got, depA, idA, depB, idB)
	}

	if _, ok := records()[idNone]; ok {
		t.Fatalf("the disk moved by hand is recorded")
	}

	_, err := a.PurgeTrash(t.Context())
	t.Logf("dep-a's purge: %v", err)

	if inTrash(idA) || !inTrash(idB) || inTrash(idNone) {
		t.Fatalf("after dep-a's purge the trash holds its own %t, dep-b's %t, nobody's %t; want only dep-b's",
			inTrash(idA), inTrash(idB), inTrash(idNone))
	}

	if err == nil || !strings.Contains(err.Error(), depB) {
		t.Errorf("dep-a's purge = %v, want dep-b's discard said", err)
	}

	if _, err := b.PurgeTrash(t.Context()); err != nil {
		t.Logf("dep-b's purge: %v", err)
	}

	if inTrash(idB) {
		t.Fatal("dep-b's purge left its own discard")
	}

	// THE RECORDS GO ON A LATER PASS, once the sweep's age has passed: the client's clock moved on
	// past it, the entries the last pass deleted no longer listed.
	a.clock = func() time.Time { return time.Now().Add(discardSweepAge + time.Minute) }
	deadline := time.Now().Add(2 * time.Minute)

	for {
		got := records()
		_, leftA := got[idA]
		_, leftB := got[idB]

		if !leftA && !leftB {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("the records of gone images stayed: %v", got)
		}

		if _, err := a.PurgeTrash(t.Context()); err != nil {
			t.Logf("a sweeping pass: %v", err)
		}
	}
}
