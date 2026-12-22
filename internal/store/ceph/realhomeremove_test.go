package ceph

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/realsandbox"
)

// A REAL HOME IS REMOVED ONLY ON PROOF IT IS GONE, ONLY BY AN IDENTITY WITH THE CAPS, AND NEVER ONE GIVEN SINCE
// (#1465, #2278, #2244), against a real CephFS volume through Homes as the control plane runs it.
//
// BILLET_TEST_CEPHFS_REMOVAL says which identity the cluster holds:
//
//   - `absent`, one with the caps from before removal (ProvisioningCapsBeforeRemoval), and `unguarded`, one with the
//     caps from before guards (ProvisioningCapsBeforeGuard): its homes are still made and revoked, unguarded, its probe,
//     its state's read and its removal are ErrRemovalUnavailable, and the home is left there;
//   - `present`, one with ProvisioningCaps: its Check passes with the new probes; a home it makes holds its guard and a
//     generation every Ensure moves; a removal admitted at an earlier generation (a restored ledger's) is refused; a
//     removal held after its last read while the home is removed and made again is refused by the cluster, for a
//     guarded home and for one made before guards (a legacy home); a guard gone that no run deleted refuses the
//     removal unless the run is one that took it over; and a home removed is proved gone.
//
// With the caps, a removal of a home whose key is still authorized is refused, the home and the key left as they
// were, and carried out once the key is revoked. Opt-in beside the other real homes test's variables; every
// subvolume it makes is this run's own deployment's.
func TestARealHomeIsRemovedOnlyOnProofItIsGone(t *testing.T) {
	conf := realsandbox.Homes(t)
	if conf == "" {
		t.Skip("BILLET_TEST_CEPHFS_CONF is unset; this test removes homes on a real CephFS volume and is opt-in")
	}

	expect := os.Getenv("BILLET_TEST_CEPHFS_REMOVAL")
	if expect != "absent" && expect != "unguarded" && expect != "present" {
		t.Fatalf("BILLET_TEST_CEPHFS_REMOVAL is %q; say absent, unguarded or present for the identity the cluster "+
			"holds", expect)
	}

	user := os.Getenv("BILLET_TEST_CEPHFS_USER")
	if user == "" {
		user = config.DefaultHomesUser(os.Getenv("BILLET_TEST_CEPHFS_FS"), os.Getenv("BILLET_TEST_CEPHFS_GROUP"))
	}

	cfg := config.CephFSHomesConfig{ConfPath: conf,
		FS: os.Getenv("BILLET_TEST_CEPHFS_FS"), Group: os.Getenv("BILLET_TEST_CEPHFS_GROUP"), User: user,
		KeyringPath: os.Getenv("BILLET_TEST_CEPHFS_KEYRING"), Size: 100 * config.MiB,
	}

	// A DEPLOYMENT OF THIS RUN'S OWN, so no other run's homes share a name with this one's, and what cleanup finds
	// under its names is this run's.
	var unique [8]byte
	if _, err := rand.Read(unique[:]); err != nil {
		t.Fatal(err)
	}

	deployment := strings.Repeat("0", 16) + hex.EncodeToString(unique[:])

	// SAID AND NOT FAILED: a run may be of an identity that may remove nothing.
	t.Cleanup(func() {
		if err := realsandbox.DropHomesMarkers(t, deployment); err != nil {
			t.Logf("%v", err)
		}
	})

	h, err := NewHomes(cfg, deployment)
	if err != nil {
		t.Fatalf("NewHomes: %v", err)
	}

	ctx := t.Context()
	revoked, kept := agentauth.Owner{Org: 1465, User: 1}, agentauth.Owner{Org: 1465, User: 2}
	legacy := agentauth.Owner{Org: 1465, User: 3}

	// CLEANUP FIRST, before anything is made, so a home or key an Ensure that failed partway left is seen to too.
	t.Cleanup(func() {
		ctx := context.WithoutCancel(ctx)

		for _, o := range []agentauth.Owner{revoked, kept, legacy} {
			if err := h.Revoke(ctx, o, realComputeA); err != nil {
				// A HOME WHOSE KEY IS STILL AUTHORIZED IS LEFT, never removed from under it.
				t.Errorf("Revoke %s: %v; its home is left for the cluster's owner: subvolume %s, client.%s", o, err,
					h.Name(o), h.Entity(h.Name(o), realComputeA))

				continue
			}

			// REMOVED WHERE IT CAN BE, so runs do not pile up on the shared cluster: whichever incarnation is there,
			// which under this run's own deployment is this run's, its guard with it. Where removal is expected, a
			// probe that fails is a failure of the test, never a home left quietly.
			available := h.RemovalAvailable(ctx)
			if available != nil && expect == "present" {
				t.Errorf("cleanup could not probe removal for %s: %v; its home is left: subvolume %s", o, available,
					h.Name(o))
			}

			if available == nil {
				state, err := h.State(ctx, o)
				if err == nil {
					err = h.Remove(ctx, o, state, realRemoval, readyNow)
				}

				if err != nil {
					t.Errorf("remove %s's home: %v", o, err)
				}
			}

			if err := h.subvolumeAbsent(ctx, h.Name(o)); err != nil {
				if expect == "present" {
					t.Errorf("LEFT for the cluster's owner: subvolume %s in %s/%s (%v)", h.Name(o), cfg.FS, cfg.Group,
						err)
				} else {
					t.Logf("LEFT for the cluster's owner: subvolume %s in %s/%s (%v)", h.Name(o), cfg.FS, cfg.Group,
						err)
				}
			}
		}
	})

	// given is the owner's home made or given again, its key revoked at once: what a start and its end leave.
	given := func(o agentauth.Owner) {
		t.Helper()

		if _, err := h.Ensure(ctx, o, realComputeA); err != nil {
			t.Fatalf("Ensure %s: %v", o, err)
		}

		if err := h.Revoke(ctx, o, realComputeA); err != nil {
			t.Fatalf("Revoke %s: %v", o, err)
		}
	}

	incarnationOf := func(o agentauth.Owner) string {
		t.Helper()

		incarnation, err := h.Incarnation(ctx, o)
		if err != nil {
			t.Fatalf("Incarnation of %s: %v", o, err)
		}

		return incarnation
	}

	given(revoked)

	if _, err := h.Ensure(ctx, kept, realComputeA); err != nil {
		t.Fatalf("Ensure %s: %v", kept, err)
	}

	incarnation := incarnationOf(revoked)
	if incarnation == "" {
		t.Fatal("the home made reads absent")
	}

	start := time.Now()
	available := h.RemovalAvailable(ctx)
	t.Logf("MEASURED: RemovalAvailable answered %v in %s", available, time.Since(start).Round(time.Millisecond))

	if expect != "present" {
		// THE CAPS FROM BEFORE: homes made and given again as before, none removed, and nothing changed of them.
		given(revoked)

		if !errors.Is(available, ErrRemovalUnavailable) {
			t.Fatalf("an identity without the caps: RemovalAvailable = %v, want ErrRemovalUnavailable", available)
		}

		if _, err := h.State(ctx, revoked); !errors.Is(err, ErrRemovalUnavailable) {
			t.Fatalf("an identity without the caps: State = %v, want ErrRemovalUnavailable", err)
		}

		err := h.Remove(ctx, revoked, HomeState{Incarnation: incarnation}, realRemoval, readyNow)
		if !errors.Is(err, ErrRemovalUnavailable) {
			t.Fatalf("an identity without the caps: Remove = %v, want ErrRemovalUnavailable", err)
		}

		if got := incarnationOf(revoked); got != incarnation {
			t.Fatalf("a refused removal left the home as %q; want it there as %s", got, incarnation)
		}

		return
	}

	if available != nil {
		t.Fatalf("an identity with the caps: RemovalAvailable = %v", available)
	}

	if report, err := h.Check(ctx); err != nil || report.Removal != nil {
		t.Fatalf("Check with the caps: %v, removal %v", err, report.Removal)
	}

	// A HOME MADE HOLDS ITS GUARD AND A GENERATION, and the guard is the only snapshot.
	first, err := h.State(ctx, revoked)
	if err != nil || first.Incarnation != incarnation || !first.Guarded || !GenerationValid(first.Generation) {
		t.Fatalf("the state of a home made: %+v, %v; want incarnation %s, guarded, with a generation", first, err,
			incarnation)
	}

	t.Logf("MEASURED: a home made holds its guard %s and generation %s", guardName(incarnation), first.Generation)

	// EVERY GIVING MOVES THE GENERATION, AND KEEPS THE INCARNATION AND THE GUARD.
	given(revoked)

	second, err := h.State(ctx, revoked)
	if err != nil || second.Incarnation != incarnation || !second.Guarded || second.Generation == first.Generation ||
		!GenerationValid(second.Generation) {
		t.Fatalf("the state after a second giving: %+v, %v; want incarnation %s, guarded, a generation moved from %s",
			second, err, incarnation, first.Generation)
	}

	// A REMOVAL ADMITTED AT AN EARLIER GENERATION (a ledger restored from before the second giving) is refused, and
	// the home is left whole.
	if err := h.Remove(ctx, revoked, first, realRemoval, readyNow); !errors.Is(err, ErrHomeGivenSince) {
		t.Fatalf("a removal admitted at an earlier generation: %v; want ErrHomeGivenSince", err)
	}

	if now, err := h.State(ctx, revoked); err != nil || now != second {
		t.Fatalf("a home whose stale removal was refused: %+v, %v; want %+v", now, err, second)
	}

	// A GUARD GONE THAT NO RUN DELETED refuses every run; one gone under a removal's mark for the home (a run of a
	// removal abandoned since, which marked the home before deleting it) is carried out.
	if _, err := h.cmd(ctx, "fs", "subvolume", "snapshot", "rm", cfg.FS, h.Name(revoked), guardName(incarnation),
		"--group_name", cfg.Group); err != nil {
		t.Fatalf("delete the guard as something else would: %v", err)
	}

	for range 2 {
		if err := h.Remove(ctx, revoked, second, realRemoval, readyNow); !errors.Is(err, ErrGuardGone) {
			t.Fatalf("a run of a removal whose guard is gone, no mark there: %v; want ErrGuardGone", err)
		}
	}

	if got := incarnationOf(revoked); got != incarnation {
		t.Fatalf("a removal refused for its guard left the home as %q; want %s", got, incarnation)
	}

	if err := h.markRemoving(ctx, h.Name(revoked), incarnation, second.Generation, abandonedRemoval); err != nil {
		t.Fatalf("mark the home as an abandoned removal's run would: %v", err)
	}

	if _, err := h.Ensure(ctx, revoked, realComputeA); !errors.Is(err, ErrHomeBeingRemoved) {
		t.Fatalf("a start of a home marked as being removed: %v; want ErrHomeBeingRemoved", err)
	}

	start = time.Now()
	if err := h.Remove(ctx, revoked, second, realRemoval, readyNow); err != nil {
		t.Fatalf("a run of a removal whose guard is gone under a removal's mark: %v", err)
	}

	t.Logf("MEASURED: a home removed and proved gone in %s", time.Since(start).Round(time.Millisecond))

	if err := h.Remove(ctx, revoked, second, realRemoval, readyNow); err != nil {
		t.Fatalf("a second Remove of a home already gone: %v", err)
	}

	// A HOME MADE AGAIN IS ANOTHER INCARNATION, GUARDED, which a removal of the one gone refuses, removing nothing.
	given(revoked)

	since, err := h.State(ctx, revoked)
	if err != nil || since.Incarnation == "" || since.Incarnation == incarnation || !since.Guarded {
		t.Fatalf("the home made again: %+v, %v; want another incarnation than %s, guarded", since, err, incarnation)
	}

	if err := h.Remove(ctx, revoked, second, realRemoval, readyNow); !errors.Is(err, ErrHomeGivenSince) {
		t.Fatalf("the removal of the home gone, against the home made since: %v; want ErrHomeGivenSince", err)
	}

	// A RUN HELD AFTER ITS LAST READ, while its home is removed and made again, is refused by the cluster: for a
	// guarded home its guard is not the new home's, and the new home's own refuses its `rm`.
	staleRunRefused(ctx, t, h, revoked, since)

	// A LEGACY HOME, made before guards (its subvolume made as an older billet made it) and given since, so it holds a
	// generation and no guard: a run held the same way is refused by the cluster too, for the home made again after
	// its removal is guarded.
	if _, err := h.cmd(ctx, "fs", "subvolume", "create", cfg.FS, h.Name(legacy), "--group_name", cfg.Group, "--size",
		"104857600", "--namespace-isolated", "--mode", "0700"); err != nil {
		t.Fatalf("make a home as an older billet did: %v", err)
	}

	given(legacy)

	old, err := h.State(ctx, legacy)
	if err != nil || old.Incarnation == "" || old.Guarded || !GenerationValid(old.Generation) {
		t.Fatalf("a legacy home given: %+v, %v; want unguarded, with a generation", old, err)
	}

	staleRunRefused(ctx, t, h, legacy, old)

	// A HOME THE CLUSTER LISTS A KEY OF IS NEVER REMOVED: `rm` would leave the key's entity, which keeps the
	// namespace every incarnation of the home shares. The run marks the home and refuses before its guard goes, and
	// once the key is revoked the same removal is carried out.
	entity := h.Entity(h.Name(kept), realComputeA)

	keptState, err := h.State(ctx, kept)
	if err != nil || keptState.Incarnation == "" || !keptState.Guarded {
		t.Fatalf("the kept home's state: %+v, %v; want it there, guarded", keptState, err)
	}

	removeErr := h.Remove(ctx, kept, keptState, realRemoval, readyNow)
	if !errors.Is(removeErr, ErrHomeHoldsKeys) || !strings.Contains(removeErr.Error(), "client."+entity) {
		t.Fatalf("a removal of a home with a key authorized: %v; want ErrHomeHoldsKeys naming client.%s", removeErr,
			entity)
	}

	t.Logf("MEASURED: a removal of a home with a key authorized answered: %v", removeErr)

	if now, err := h.State(ctx, kept); err != nil || now.Incarnation != keptState.Incarnation || !now.Guarded {
		t.Fatalf("a home whose removal was refused for its key: %+v, %v; want it there, guarded", now, err)
	}

	if _, err := h.cmd(ctx, "auth", "get", "client."+entity); err != nil {
		t.Fatalf("the kept home's key after the refusal: %v; want it there", err)
	}

	if err := h.Revoke(ctx, kept, realComputeA); err != nil {
		t.Fatalf("Revoke %s: %v", kept, err)
	}

	if err := h.Remove(ctx, kept, keptState, realRemoval, readyNow); err != nil {
		t.Fatalf("the same removal once its key was revoked: %v", err)
	}

	if got := incarnationOf(kept); got != "" {
		t.Fatalf("the kept home after its removal: %q; want it gone", got)
	}
}

const (
	// realRemoval and abandonedRemoval are the removals a real test's runs are of.
	realRemoval      = "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	abandonedRemoval = "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"
)

// staleRunRefused holds a removal of o's home as admitted at its second ready, after it marked the home and deleted its
// guard, removes the home through another removal (which finds the guard gone under that mark, a run's doing) and
// gives it again, then lets the held removal ask `rm`: the cluster must refuse it for the new home's guard, and the
// home made since must be there, guarded, as it was made, and still given.
func staleRunRefused(ctx context.Context, t *testing.T, h *Homes, o agentauth.Owner, admitted HomeState) {
	t.Helper()

	reached, release := make(chan struct{}), make(chan struct{})
	stale := make(chan error, 1)

	// ONLY THE SECOND READY IS HELD, just before `rm`, the home marked and its guard deleted: the first answers at
	// once, since a home made again before the run read it again (R6) is refused there, nothing deleted.
	var readies atomic.Int32

	go func() {
		stale <- h.Remove(ctx, o, admitted, abandonedRemoval, func(ctx context.Context) (context.Context, context.CancelFunc,
			error,
		) {
			if readies.Add(1) != 2 {
				return readyNow(ctx)
			}

			close(reached)

			select {
			case <-release:
				return readyNow(ctx)
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		})
	}()

	select {
	case <-reached:
	case err := <-stale:
		t.Fatalf("the held run ended before its ready: %v", err)
	case <-time.After(2 * time.Minute):
		t.Fatal("the held run did not reach its ready within two minutes")
	}

	if err := h.Remove(ctx, o, admitted, realRemoval, readyNow); err != nil {
		close(release)
		t.Fatalf("the removal carried out while the other is held: %v", err)
	}

	if _, err := h.Ensure(ctx, o, realComputeA); err != nil {
		close(release)
		t.Fatalf("Ensure after the removal: %v", err)
	}

	if err := h.Revoke(ctx, o, realComputeA); err != nil {
		close(release)
		t.Fatalf("Revoke after the removal: %v", err)
	}

	again, err := h.State(ctx, o)
	if err != nil || again.Incarnation == admitted.Incarnation || !again.Guarded {
		close(release)
		t.Fatalf("the home made again: %+v, %v; want another incarnation than %s, guarded", again, err,
			admitted.Incarnation)
	}

	close(release)

	var held error

	select {
	case held = <-stale:
	case <-time.After(2 * time.Minute):
		t.Fatal("the held run did not answer within two minutes of its release")
	}

	if !errors.Is(held, ErrHomeHoldsSnapshot) {
		t.Fatalf("a run held while its home was removed and made again answered %v; want the cluster's refusal for "+
			"the home made since, %+v", held, again)
	}

	t.Logf("MEASURED: a run held while %s's home was removed and made again answered: %v", o, held)

	snapshots, err := h.snapshots(ctx, h.Name(o))
	if now, stateErr := h.State(ctx, o); stateErr != nil || now != again || err != nil ||
		!slices.Equal(snapshots, []string{guardName(again.Incarnation)}) {
		t.Fatalf("the home made since, after the held run asked: %+v, %v, snapshots %v, %v; want %+v holding its "+
			"guard alone", now, stateErr, snapshots, err, again)
	}

	// THE HELD RUN'S MARK names the incarnation it was admitted for, so the home made since is still given.
	if _, err := h.Ensure(ctx, o, realComputeA); err != nil {
		t.Fatalf("a start of the home made since, after the held run marked it: %v; want it given", err)
	}

	if err := h.Revoke(ctx, o, realComputeA); err != nil {
		t.Fatalf("Revoke after the held run: %v", err)
	}
}
