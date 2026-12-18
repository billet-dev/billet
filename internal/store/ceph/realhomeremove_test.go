package ceph

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/realsandbox"
)

// A REAL HOME IS REMOVED ONLY ON PROOF IT IS GONE, AND ONLY BY AN IDENTITY WITH THE CAP
// (#1465), against a real CephFS volume through Homes as the control plane runs it.
//
// BILLET_TEST_CEPHFS_REMOVAL says which identity the cluster holds: `absent` is one with the
// caps from before removal (ProvisioningCapsBeforeRemoval), whose probe and removal must be
// ErrRemovalUnavailable and leave the home there; `present` is one with ProvisioningCaps,
// whose Check must pass with the new probe, whose removal of a home whose key was revoked
// must prove it gone, and whose second removal finds it gone. With BILLET_TEST_CEPHFS_MEASURE_KEY=1
// it also removes a home whose key is still authorized and logs what is left of the key, an
// entity the provisioning identity cannot remove, named for the cluster's owner to remove with
// an administrator's key (on 20.2.3, 2026-12-13, the entity survived). Opt-in beside the other
// real homes test's variables; every subvolume it makes is this run's own deployment's.
func TestARealHomeIsRemovedOnlyOnProofItIsGone(t *testing.T) {
	conf := realsandbox.Homes(t)
	if conf == "" {
		t.Skip("BILLET_TEST_CEPHFS_CONF is unset; this test removes homes on a real CephFS volume and is opt-in")
	}

	expect := os.Getenv("BILLET_TEST_CEPHFS_REMOVAL")
	if expect != "absent" && expect != "present" {
		t.Fatalf("BILLET_TEST_CEPHFS_REMOVAL is %q; say absent or present for the identity the cluster holds", expect)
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

	h, err := NewHomes(cfg, deployment)
	if err != nil {
		t.Fatalf("NewHomes: %v", err)
	}

	ctx := t.Context()
	revoked, kept := agentauth.Owner{Org: 1465, User: 1}, agentauth.Owner{Org: 1465, User: 2}
	measureKey := expect == "present" && os.Getenv("BILLET_TEST_CEPHFS_MEASURE_KEY") == "1"

	// measured is set once the deliberate measurement below removed the kept home beside its key, after which that
	// key's revocation is expected to fail.
	measured := false

	// CLEANUP FIRST, before anything is made, so a home or key an Ensure that failed partway left is seen to too.
	t.Cleanup(func() {
		for _, o := range []agentauth.Owner{revoked, kept} {
			err := h.Revoke(context.WithoutCancel(ctx), o, realComputeA)

			switch {
			case err != nil && o == kept && measured:
				t.Logf("LEFT for the cluster's owner: client.%s, a key its removed home kept (%v)",
					h.Entity(h.Name(o), realComputeA), err)

				continue
			case err != nil:
				// A HOME WHOSE KEY IS STILL AUTHORIZED IS LEFT, never removed from under it.
				t.Errorf("Revoke %s: %v; its home is left for the cluster's owner: subvolume %s, client.%s", o, err,
					h.Name(o), h.Entity(h.Name(o), realComputeA))

				continue
			}

			// REMOVED WHERE IT CAN BE, so runs do not pile up on the shared cluster: whichever incarnation is there,
			// which under this run's own deployment is this run's. Where removal is expected, a probe that fails is
			// a failure of the test, never a home left quietly.
			available := h.RemovalAvailable(context.WithoutCancel(ctx))
			if available != nil && expect == "present" {
				t.Errorf("cleanup could not probe removal for %s: %v; its home is left: subvolume %s", o, available,
					h.Name(o))
			}

			if available == nil {
				incarnation, err := h.Incarnation(context.WithoutCancel(ctx), o)
				if err == nil {
					err = h.Remove(context.WithoutCancel(ctx), o, incarnation, readyNow)
				}

				if err != nil {
					t.Errorf("remove %s's home: %v", o, err)
				}
			}

			if err := h.subvolumeAbsent(context.WithoutCancel(ctx), h.Name(o)); err != nil {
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

	for _, o := range []agentauth.Owner{revoked, kept} {
		if _, err := h.Ensure(ctx, o, realComputeA); err != nil {
			t.Fatalf("Ensure %s: %v", o, err)
		}
	}

	if err := h.Revoke(ctx, revoked, realComputeA); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	// THE INCARNATION A REMOVAL IS BOUND TO (#2278), which a start's create on the home that is there keeps.
	incarnation, err := h.Incarnation(ctx, revoked)
	if err != nil || incarnation == "" {
		t.Fatalf("Incarnation of a home made: %q, %v", incarnation, err)
	}

	if _, err := h.Ensure(ctx, revoked, realComputeA); err != nil {
		t.Fatalf("Ensure again: %v", err)
	}

	if err := h.Revoke(ctx, revoked, realComputeA); err != nil {
		t.Fatalf("Revoke again: %v", err)
	}

	if again, err := h.Incarnation(ctx, revoked); err != nil || again != incarnation {
		t.Fatalf("MEASURED: the home's incarnation after Ensure again is %q, %v; it was %s", again, err, incarnation)
	}

	t.Logf("MEASURED: a home's incarnation %s kept across Ensure, authorize and deauthorize", incarnation)

	start := time.Now()
	available := h.RemovalAvailable(ctx)
	t.Logf("MEASURED: RemovalAvailable answered %v in %s", available, time.Since(start).Round(time.Millisecond))

	if expect == "absent" {
		if !errors.Is(available, ErrRemovalUnavailable) {
			t.Fatalf("an identity without the cap: RemovalAvailable = %v, want ErrRemovalUnavailable", available)
		}

		if err := h.Remove(ctx, revoked, incarnation, readyNow); !errors.Is(err, ErrRemovalUnavailable) {
			t.Fatalf("an identity without the cap: Remove = %v, want ErrRemovalUnavailable", err)
		}

		if got, err := h.Incarnation(ctx, revoked); err != nil || got != incarnation {
			t.Fatalf("a refused removal left the home as %q, %v; want it there as %s", got, err, incarnation)
		}

		return
	}

	if available != nil {
		t.Fatalf("an identity with the cap: RemovalAvailable = %v", available)
	}

	if report, err := h.Check(ctx); err != nil || report.Removal != nil {
		t.Fatalf("Check with the cap: %v, removal %v", err, report.Removal)
	}

	start = time.Now()
	if err := h.Remove(ctx, revoked, incarnation, readyNow); err != nil {
		t.Fatalf("Remove of a home whose key was revoked: %v", err)
	}

	t.Logf("MEASURED: a home removed and proved gone in %s", time.Since(start).Round(time.Millisecond))

	if err := h.Remove(ctx, revoked, incarnation, readyNow); err != nil {
		t.Fatalf("a second Remove of a home already gone: %v", err)
	}

	// A HOME MADE AGAIN UNDER THE NAME AT ONCE IS ANOTHER INCARNATION (#2278), which the removal of the one gone
	// refuses, removing nothing.
	if _, err := h.Ensure(ctx, revoked, realComputeA); err != nil {
		t.Fatalf("Ensure after the removal: %v", err)
	}

	if err := h.Revoke(ctx, revoked, realComputeA); err != nil {
		t.Fatalf("Revoke after the removal: %v", err)
	}

	since, err := h.Incarnation(ctx, revoked)
	if err != nil || since == "" || since == incarnation {
		t.Fatalf("MEASURED: the home made again is incarnation %q, %v; the one removed was %s", since, err,
			incarnation)
	}

	t.Logf("MEASURED: a home made again at once under its name is incarnation %s, after %s", since, incarnation)

	if err := h.Remove(ctx, revoked, incarnation, readyNow); !errors.Is(err, ErrHomeGivenSince) {
		t.Fatalf("the removal of the home gone, against the home made since: %v; want ErrHomeGivenSince", err)
	}

	if got, err := h.Incarnation(ctx, revoked); err != nil || got != since {
		t.Fatalf("the home made since after a refused removal: %q, %v; want it there as %s", got, err, since)
	}

	if !measureKey {
		return
	}

	// WHAT A REMOVAL LEAVES OF A KEY STILL AUTHORIZED: billet never removes such a home (the
	// ledger refuses while a key is owed), so this is measured and said, not relied on.
	entity := h.Entity(h.Name(kept), realComputeA)

	// A HOME THERE AND ITS KEY THERE, before anything is measured of the two: a home absent removes nothing, and a
	// key absent proves nothing of what a removal leaves.
	keptIncarnation, err := h.Incarnation(ctx, kept)
	if err != nil || keptIncarnation == "" {
		t.Fatalf("Incarnation of the kept home: %q, %v; want it there", keptIncarnation, err)
	}

	if _, err := h.cmd(ctx, "auth", "get", "client."+entity); err != nil {
		t.Fatalf("the kept home's key could not be read before the measurement: %v", err)
	}

	removeErr := h.Remove(ctx, kept, keptIncarnation, readyNow)
	measured = removeErr == nil
	_, authErr := h.cmd(ctx, "auth", "get", "client."+entity)
	t.Logf("MEASURED: a removal with a key still authorized answered %v; its entity afterwards: %v "+
		"(nil is still there)", removeErr, authErr)
}
