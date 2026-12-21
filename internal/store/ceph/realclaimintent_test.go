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

	// THE FSID THE SANDBOX PROVED ITS CONFIGURATION REACHES, read as it admitted it, which every operation of the
	// test is pinned to (#2369).
	sandboxFSID, err := realsandbox.ConfFSID(cfg.ConfPath)
	if err != nil {
		t.Fatalf("read the sandbox cluster's fsid: %v", err)
	}

	// EVERY RAW COMMAND OF THE TEST TOO, its setup, its reads and its cleanup's removal among them.
	bindSandbox(t, bin, cfg, sandboxFSID)

	must := func(args ...string) string {
		t.Helper()

		out, err := realRBD(t.Context(), bin, cfg, args...)
		if err != nil {
			t.Fatalf("rbd %v: %v: %s", args, err, out)
		}

		return strings.TrimSpace(string(out))
	}

	intents := cfg.CachePool + "/" + claimIntentsImage

	// THE INTENTS IMAGE IS THIS TEST'S ONLY ON THE CLUSTER'S WORD THAT IT WAS ABSENT, never on a read that failed.
	statOut, statErr := realRBD(t.Context(), bin, cfg, "info", intents)
	if statErr != nil && (!isNoSuchFile(statErr) || !strings.Contains(statErr.Error(), "error opening image")) {
		t.Fatalf("could not tell whether %s exists: %v: %s", intents, statErr, statOut)
	}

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
		name string
		// env names the step's own delays, comma-separated durations, for a cluster whose timing
		// the defaults miss.
		env   string
		match func(args []string) bool
		// landed says, from the pool after the kill, whether the killed step was applied anyway.
		landed func(inPool bool, meta string) bool
	}{
		{"its restore", "BILLET_REAL_CEPH_KILL_RESTORE", func(args []string) bool { return slices.Contains(args, "restore") },
			func(inPool bool, _ string) bool { return inPool }},
		{"its unmark", "BILLET_REAL_CEPH_KILL_UNMARK", func(args []string) bool {
			return slices.Contains(args, "remove") && slices.Contains(args, claimActiveKey)
		}, func(inPool bool, meta string) bool { return inPool && !strings.Contains(meta, claimActiveKey) }},
		{"its return", "BILLET_REAL_CEPH_KILL_RETURN", func(args []string) bool { return slices.Contains(args, "mv") },
			func(inPool bool, _ string) bool { return !inPool }},
	} {
		// EACH STEP KILLED BOTH BEFORE IT LANDED AND AFTER, by a signal, or the run proves nothing of
		// recovery from one of them.
		var killedLanded, killedUnlanded int

		t.Cleanup(func() {
			t.Logf("%s: killed after it landed %d times, before %d", step.name, killedLanded, killedUnlanded)

			if killedLanded == 0 || killedUnlanded == 0 {
				t.Errorf("%s was killed after it landed %d times and before %d; retune the delays to its timing",
					step.name, killedLanded, killedUnlanded)
			}
		})

		for _, delay := range killDelays(t, step.env) {
			t.Run(fmt.Sprintf("%s killed at %s", step.name, delay), func(t *testing.T) {
				var killed, bySignal atomic.Bool

				run := func(ctx context.Context, bin string, args []string) ([]byte, error) {
					if !step.match(args) || killed.Swap(true) {
						return execRunner(ctx, bin, args)
					}

					kctx, cancel := context.WithTimeout(ctx, delay)
					defer cancel()

					out, err := execRunner(kctx, bin, args)
					t.Logf("rbd %v under %s: %v", args[len(args)-3:], delay, err)

					// KILLED AT ITS DEADLINE, by the error itself: runRBD answers an rbd that exited on its
					// own with its exit status whatever the clock says, and one that never started reached
					// nothing.
					if errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrNotStarted) {
						bySignal.Store(true)
					}

					return out, err
				}

				// ITS PINS READ FROM ITS OWN CLUSTER, NEVER A TEST'S STAND-IN (#2369): withRunner gives a runner the
				// loopback map a fake answers, and this runner is real.
				c, err := New(cfg, WithBinary(bin), WithClaimOwner("billet-real-test/"+t.Name()), withRunner(run),
					withMonMap(nil))
				if err != nil {
					t.Fatalf("New: %v", err)
				}

				// AND HELD TO THE CLUSTER THE SANDBOX PROVED, before anything is made or purged, every operation
				// of the test run under that one binding.
				pinned, _, err := c.PinStore(t.Context(), c.storeIDOf(sandboxFSID))
				if err != nil {
					t.Fatalf("the operations would be pinned to a cluster that is not the sandbox's: %v", err)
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

					if err := c.forgetClaimIntent(context.WithoutCancel(pinned), id); err != nil {
						t.Errorf("cleanup: %v", err)
					}
				})

				must("--rbd_blocklist_on_break_lock", "false", "snap", "create", image+"@"+c.NameGeneration(time.Now()))
				must("--rbd_blocklist_on_break_lock", "false", "trash", "mv", image)

				settled, err := c.settleCarriedGenerations(pinned, name, id)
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

				switch landed := step.landed(inPool, meta); {
				case bySignal.Load() && landed:
					killedLanded++
				case bySignal.Load():
					killedUnlanded++
				}

				// FINISHED BY THE PURGE PASSES AFTER IT, as a node runs them, 15 s apart, at most eight: a
				// killed rbd leaves its exclusive lock and its watch to its dead client until the OSDs time
				// the watch out (about 30 s, measured 2026-12-12), and billet breaks no lock by
				// blocklisting, so a pass until then answers its bound. The pool is a throwaway cluster's,
				// whose trash holds nothing of anyone else's while the lock is held.
				started := time.Now()

				for pass := range 8 {
					if done(t, bin, c, id, claim) {
						break
					}

					if pass > 0 {
						time.Sleep(15 * time.Second)
					}

					n, err := c.PurgeTrash(pinned)
					t.Logf("purge pass %d at %s: %d purged, %v", pass+1, time.Since(started).Round(time.Second), n,
						err)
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

// done says whether the claim of the trash entry id is finished: the purge deleted the entry by its
// id, the pool holds no claim, and its intent is forgotten.
func done(t *testing.T, bin string, c *Client, id, claim string) bool {
	t.Helper()

	cfg := c.cfg

	if slices.ContainsFunc(realTrashEntries(t.Context(), t, bin, cfg), func(e cacheTrashImage) bool {
		return e.ID == id
	}) {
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

// killDelays are the delays a step is killed at: the comma-separated durations env names, else a
// range from before an rbd can have sent anything to past its usual answer.
func killDelays(t *testing.T, env string) []time.Duration {
	t.Helper()

	named := os.Getenv(env)
	if named == "" {
		return []time.Duration{
			time.Millisecond, 20 * time.Millisecond, 30 * time.Millisecond, 40 * time.Millisecond,
			50 * time.Millisecond, 60 * time.Millisecond, 100 * time.Millisecond, 180 * time.Millisecond,
			320 * time.Millisecond,
		}
	}

	var delays []time.Duration

	for _, field := range strings.Split(named, ",") {
		d, err := time.ParseDuration(strings.TrimSpace(field))
		if err != nil || d <= 0 {
			t.Fatalf("%s names %q, not a positive duration", env, field)
		}

		delays = append(delays, d)
	}

	return delays
}
