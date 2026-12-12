//go:build linux

package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/realsandbox"
)

// A CLAIM KILLED PARTWAY, ON A REAL CLUSTER, IS FINISHED BY ITS INTENT (#1443): the claim's restore,
// its unmark and its move back to the trash are each killed at a range of delays after their rbd
// starts, from before its request can have left to while it is in flight, as a pass's bound kills
// one; the next passes' recovery, through the client billet runs, finishes the claim by its
// recorded intent, so the entry ends in the trash under its claim's name carrying nothing, and its
// intent is forgotten. What the trash listed after each kill is logged, so a state Ceph leaves (an
// entry RESTORING) is recorded with the run.
//
// Opt-in, as root: BILLET_REAL_CEPH_CLAIM_KILL=1, with BILLET_CEPH_RBD, BILLET_CEPH_CONF,
// BILLET_CEPH_IMAGE_POOL, BILLET_CEPH_CACHE_POOL and BILLET_CEPH_USER naming a throwaway cluster's
// (realsandbox refuses production's).
func TestARealClaimKilledPartwayIsFinishedByItsIntent(t *testing.T) {
	if os.Getenv("BILLET_REAL_CEPH_CLAIM_KILL") != "1" {
		t.Skip("BILLET_REAL_CEPH_CLAIM_KILL is unset; this test writes to a real Ceph pool")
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

	intents := cfg.CachePool + "/" + claimIntentsImage
	_, statErr := realRBD(t.Context(), bin, cfg, "info", intents)
	intentsBefore := statErr == nil

	// THE INTENTS IMAGE GOES ONLY IF THIS TEST MADE IT AND IT HOLDS NOTHING.
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())

		if intentsBefore {
			return
		}

		out, err := realRBD(ctx, bin, cfg, "--format", "json", "image-meta", "list", intents)
		if err != nil {
			return
		}

		if meta := strings.TrimSpace(string(out)); meta != "" && meta != "{}" {
			t.Errorf("cleanup: %s still holds %s", intents, meta)

			return
		}

		if out, err := realRBD(ctx, bin, cfg, "rm", intents); err != nil {
			t.Errorf("cleanup: remove %s: %v: %s", intents, err, out)
		}
	})

	for _, step := range []struct {
		name  string
		match func(args []string) bool
	}{
		{"its restore", func(args []string) bool { return slices.Contains(args, "restore") }},
		{"its unmark", func(args []string) bool {
			return slices.Contains(args, "remove") && slices.Contains(args, claimActiveKey)
		}},
		{"its return", func(args []string) bool { return slices.Contains(args, "mv") }},
	} {
		// AT LEAST ONE DELAY OF EACH STEP KILLS ITS RBD, or the run proves nothing of a kill.
		killedOnce := false

		t.Cleanup(func() {
			if !killedOnce {
				t.Errorf("no delay killed %s before it answered; lengthen the delays", step.name)
			}
		})

		for _, delay := range []time.Duration{
			time.Millisecond, 20 * time.Millisecond, 60 * time.Millisecond, 120 * time.Millisecond,
			300 * time.Millisecond,
		} {
			t.Run(fmt.Sprintf("%s killed at %s", step.name, delay), func(t *testing.T) {
				var killed atomic.Bool

				run := func(ctx context.Context, bin string, args []string) ([]byte, error) {
					if !step.match(args) || killed.Swap(true) {
						return execRunner(ctx, bin, args)
					}

					kctx, cancel := context.WithTimeout(ctx, delay)
					defer cancel()

					out, err := execRunner(kctx, bin, args)
					t.Logf("rbd %v under %s: %v", args[len(args)-3:], delay, err)

					if err != nil && errors.Is(kctx.Err(), context.DeadlineExceeded) {
						killedOnce = true
					}

					return out, err
				}

				c, err := New(cfg, WithBinary(bin), WithClaimOwner("billet-real-test/"+t.Name()), withRunner(run))
				if err != nil {
					t.Fatalf("New: %v", err)
				}

				name, image := realBuilderClone(t, cfg.CachePool)
				must("create", image, "--size", "64M", "--image-feature", "layering,exclusive-lock,object-map,fast-diff")

				var info struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal([]byte(must("--format", "json", "info", image)), &info); err != nil ||
					info.ID == "" {
					t.Fatalf("read %s's id: %v", image, err)
				}

				id, claim := info.ID, c.trashClaimName(info.ID, name)

				t.Cleanup(func() {
					realRemoveByID(t, bin, cfg, id, name, claim)

					if err := c.forgetClaimIntent(context.WithoutCancel(t.Context()), id); err != nil {
						t.Errorf("cleanup: %v", err)
					}
				})

				must("--rbd_blocklist_on_break_lock", "false", "snap", "create", image+"@"+c.NameGeneration(time.Now()))
				must("--rbd_blocklist_on_break_lock", "false", "trash", "mv", image)

				settled, err := c.settleCarriedGenerations(t.Context(), name, id)
				t.Logf("the claim = %t, %v", settled, err)
				t.Logf("the trash after the kill: %s", must("--format", "json", "trash", "ls", "--all", cfg.CachePool))

				// WHETHER THE KILLED STEP LANDED, for the run's record: the claim in the pool (a
				// restore), its mark gone (an unmark), or the claim gone from the pool (a return).
				pool := must("--format", "json", "ls", cfg.CachePool)
				inPool := strings.Contains(pool, `"`+claim+`"`)
				meta := ""

				if inPool {
					meta = must("--format", "json", "image-meta", "list", cfg.CachePool+"/"+claim)
				}

				t.Logf("after the kill: the claim in the pool %t, its metadata %q", inPool, meta)

				// FINISHED BY THE PASSES AFTER IT: at most three, as a node's purge would ask.
				for pass := range 3 {
					if done(t, bin, c, id, claim) {
						break
					}

					errs := c.finishOwnTrashClaims(t.Context())
					t.Logf("recovery pass %d: %v", pass+1, errs)
				}

				if !done(t, bin, c, id, claim) {
					t.Fatalf("the claim of %s was not finished by its intent: trash %s, pool %s", id,
						must("--format", "json", "trash", "ls", "--all", cfg.CachePool),
						must("--format", "json", "ls", cfg.CachePool))
				}
			})
		}
	}
}

// done says whether the claim of the trash entry id is finished: the trash lists id under claim,
// carrying no snapshot, the pool holds no claim, and its intent is forgotten.
func done(t *testing.T, bin string, c *Client, id, claim string) bool {
	t.Helper()

	cfg := c.cfg

	if !slices.Contains(realTrashEntries(t.Context(), t, bin, cfg), cacheTrashImage{ID: id, Name: claim}) {
		return false
	}

	out, err := realRBD(t.Context(), bin, cfg, "--format", "json", "snap", "ls", "--all", "-p", cfg.CachePool,
		"--image-id", id)

	var left []claimSnapshot
	if err != nil || json.Unmarshal(out, &left) != nil || len(left) != 0 {
		return false
	}

	pool, err := realRBD(t.Context(), bin, cfg, "--format", "json", "ls", cfg.CachePool)
	if err != nil || strings.Contains(string(pool), `"`+claim+`"`) {
		return false
	}

	// NO KEY OF THE ID AT ALL, by the image's own listing: a key that does not parse is not one read
	// leaves out.
	listing, err := realRBD(t.Context(), bin, cfg, "--format", "json", "image-meta", "list", c.claimIntentsHandle())
	if err != nil {
		return false
	}

	var meta map[string]string
	if strings.TrimSpace(string(listing)) != "" && json.Unmarshal(listing, &meta) != nil {
		return false
	}

	for key := range meta {
		if strings.HasPrefix(key, c.claimIntentsOwn()+id+".") {
			return false
		}
	}

	return true
}
