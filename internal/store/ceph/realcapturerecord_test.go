//go:build linux

package ceph

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/realsandbox"
)

// A RECORDED CAPTURE IS PROVED GONE BY ITS IMAGE'S ID ON A REAL POOL (#1914), through the client billet
// runs: a builder's clone's capture is recorded and its generation created; the clone is renamed away,
// and the teardown holds while the image carries the generation under another name, then in the
// trash; once the generation is removed it proves it gone by the image's snapshot listing by id, and
// once the image is deleted by `rbd info --image-id` exiting 2. It also measures that a snapshot
// listing by id answers for an image in the pool, as it does for one in the trash.
//
// Opt-in, as root: BILLET_REAL_CEPH_CAPTURES=1, with BILLET_CEPH_RBD, BILLET_CEPH_CONF,
// BILLET_CEPH_IMAGE_POOL, BILLET_CEPH_CACHE_POOL and BILLET_CEPH_USER naming a throwaway cluster's
// (realsandbox refuses production's).
func TestARealCaptureIsProvedGoneByItsImagesID(t *testing.T) {
	if os.Getenv("BILLET_REAL_CEPH_CAPTURES") != "1" {
		t.Skip("BILLET_REAL_CEPH_CAPTURES is unset; this test writes to a real Ceph pool")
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

	registry := cfg.CachePool + "/" + capturesImage
	_, statErr := realRBD(t.Context(), bin, cfg, "info", registry)
	registryBefore := statErr == nil

	c, err := New(cfg, WithBinary(bin))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	suffix := strings.ToLower(rand.Text()[:8])
	deployment := "o3-1914-" + suffix
	renamed := "o3-1914-renamed-" + suffix

	name, image := realBuilderClone(t, cfg.CachePool)
	must("create", image, "--size", "16M", "--image-feature", "layering,exclusive-lock,object-map,fast-diff")

	var info struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(must("--format", "json", "info", image)), &info); err != nil || info.ID == "" {
		t.Fatalf("read %s's id: %v", image, err)
	}

	id := info.ID
	generation := c.NameGeneration(time.Now())

	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())

		realRemoveByID(t, bin, cfg, id, name, renamed)

		if out, err := realRBD(ctx, bin, cfg, "image-meta", "remove", registry, captureKey(name, generation)); err != nil {
			t.Logf("cleanup: remove the record: %v: %s", err, out)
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

	if err := c.recordCapture(t.Context(), name, generation, deployment); err != nil {
		t.Fatalf("recordCapture = %v", err)
	}

	must("--rbd_blocklist_on_break_lock", "false", "snap", "create", image+"@"+generation)

	// MEASURED: a snapshot listing by id answers for an image in the pool.
	listed := must("--format", "json", "snap", "ls", "--all", "-p", cfg.CachePool, "--image-id", id)
	t.Logf("snap ls --all --image-id of the clone in the pool: %s", listed)

	if !strings.Contains(listed, generation) {
		t.Fatalf("a snapshot listing by id of an image in the pool does not list %s: %s", generation, listed)
	}

	// RENAMED AWAY, STILL CARRYING IT: no name holds it, and the teardown holds.
	must("rename", image, cfg.CachePool+"/"+renamed)

	if err := c.RemoveRootGeneration(t.Context(), name, generation); err == nil {
		t.Fatal("the teardown proved a generation gone that its image, renamed away, still carries")
	} else {
		t.Logf("renamed: %v", err)
	}

	// IN THE TRASH UNDER THAT NAME, STILL CARRYING IT: still held.
	must("--rbd_blocklist_on_break_lock", "false", "trash", "mv", cfg.CachePool+"/"+renamed)

	if err := c.RemoveRootGeneration(t.Context(), name, generation); err == nil {
		t.Fatal("the teardown proved a generation gone that its image, in the trash, still carries")
	} else {
		t.Logf("in the trash: %v", err)
	}

	// THE GENERATION REMOVED, the image back in the trash: proved by its listing by id.
	must("trash", "restore", "-p", cfg.CachePool, "--image-id", id)
	must("--rbd_blocklist_on_break_lock", "false", "snap", "rm", cfg.CachePool+"/"+renamed+"@"+generation)
	must("--rbd_blocklist_on_break_lock", "false", "trash", "mv", cfg.CachePool+"/"+renamed)

	if err := c.RemoveRootGeneration(t.Context(), name, generation); err != nil {
		t.Fatalf("the teardown did not prove a removed generation gone by its image's id: %v", err)
	}

	// THE IMAGE DELETED: proved by `rbd info --image-id` exiting 2.
	must("--rbd_blocklist_on_break_lock", "false", "trash", "rm", cfg.CachePool+"/"+id)

	out, infoErr := realRBD(t.Context(), bin, cfg, "info", "-p", cfg.CachePool, "--image-id", id)
	t.Logf("info --image-id of the deleted image: %v: %s", infoErr, strings.TrimSpace(string(out)))

	if err := c.RemoveRootGeneration(t.Context(), name, generation); err != nil {
		t.Fatalf("the teardown did not prove a deleted image's generation gone: %v", err)
	}
}

// A PUBLISHED CAPTURE'S TEARDOWN LETS GO, ON A REAL POOL (#1914): once the clone is renamed to its
// golden's name and labelled with its builder, as PublishRoot does, the generation is the golden's
// own, and the builder's teardown proves nothing of the clone's is left, rather than hold for as
// long as the golden lives.
//
// Opt-in as TestARealCaptureIsProvedGoneByItsImagesID.
func TestARealPublishedCapturesTeardownLetsGo(t *testing.T) {
	if os.Getenv("BILLET_REAL_CEPH_CAPTURES") != "1" {
		t.Skip("BILLET_REAL_CEPH_CAPTURES is unset; this test writes to a real Ceph pool")
	}

	bin := os.Getenv("BILLET_CEPH_RBD")
	cfg := realsandbox.Ceph(t, realsandbox.StoreCeph)

	must := func(args ...string) string {
		t.Helper()

		out, err := realRBD(t.Context(), bin, cfg, args...)
		if err != nil {
			t.Fatalf("rbd %v: %v: %s", args, err, out)
		}

		return strings.TrimSpace(string(out))
	}

	registry := cfg.CachePool + "/" + capturesImage
	_, statErr := realRBD(t.Context(), bin, cfg, "info", registry)
	registryBefore := statErr == nil

	c, err := New(cfg, WithBinary(bin))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	name, image := realBuilderClone(t, cfg.CachePool)
	lease := strings.TrimPrefix(name, "billet-")
	golden := GoldenPrefix + lease

	must("create", image, "--size", "16M", "--image-feature", "layering,exclusive-lock,object-map,fast-diff")

	var info struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(must("--format", "json", "info", image)), &info); err != nil || info.ID == "" {
		t.Fatalf("read %s's id: %v", image, err)
	}

	generation := c.NameGeneration(time.Now())

	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())

		realRemoveByID(t, bin, cfg, info.ID, name, golden)

		if out, err := realRBD(ctx, bin, cfg, "image-meta", "remove", registry, captureKey(name, generation)); err != nil {
			t.Logf("cleanup: remove the record: %v: %s", err, out)
		}

		if registryBefore {
			return
		}

		if out, err := realRBD(ctx, bin, cfg, "--format", "json", "image-meta", "list", registry); err == nil {
			if meta := strings.TrimSpace(string(out)); meta == "" || meta == "{}" {
				if out, err := realRBD(ctx, bin, cfg, "rm", registry); err != nil {
					t.Errorf("cleanup: remove %s: %v: %s", registry, err, out)
				}
			}
		}
	})

	if err := c.recordCapture(t.Context(), name, generation, "o3-1914-published"); err != nil {
		t.Fatalf("recordCapture = %v", err)
	}

	must("--rbd_blocklist_on_break_lock", "false", "snap", "create", image+"@"+generation)
	must("rename", image, cfg.CachePool+"/"+golden)
	must("image-meta", "set", cfg.CachePool+"/"+golden, goldenMetaPrefix+"builder", lease)

	if err := c.RemoveRootGeneration(t.Context(), name, generation); err != nil {
		t.Fatalf("a published capture's teardown held: %v", err)
	}
}
