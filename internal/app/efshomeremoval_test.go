package app

import (
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/efshome"
	"github.com/billet-dev/billet/internal/workspace"
)

// A REMOVAL IS BOUND TO THE OWNER'S OWN ACCESS POINT, FOUND AND NEVER MADE (#1465): none for an
// owner the file system holds none for, nothing made; the one the ledger records; and one a ledger
// restored from before it was made does not record, found by listing for the owner's token.
func TestARemovalsTargetIsTheOwnersOwnAccessPoint(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)
	ctx := t.Context()

	if target, err := h.RemovalTarget(ctx, agentauth.Owner{Org: 9, User: 10}); err != nil || target != "" {
		t.Fatalf("an owner never given a home: RemovalTarget = %q, %v; want none", target, err)
	}

	if efs.created != 0 {
		t.Fatalf("finding a removal's target made %d access points", efs.created)
	}

	given, err := h.Home(ctx, ownedWorkspace(7, 8), workspace.Compute{})
	if err != nil {
		t.Fatal(err)
	}

	if target, err := h.RemovalTarget(ctx, agentauth.Owner{Org: 7, User: 8}); err != nil ||
		target != given.EFS.AccessPoint {
		t.Fatalf("RemovalTarget = %q, %v; want the owner's %s", target, err, given.EFS.AccessPoint)
	}

	// A LEDGER THAT DOES NOT RECORD IT, over the same file system.
	restored, _, _, _ := testEFSHomes(t)
	restored.efs = efs

	if target, err := restored.RemovalTarget(ctx, agentauth.Owner{Org: 7, User: 8}); err != nil ||
		target != given.EFS.AccessPoint {
		t.Fatalf("a ledger that does not record it: RemovalTarget = %q, %v; want the listed %s", target, err,
			given.EFS.AccessPoint)
	}

	// A LISTING EFS CUT SHORT tells nothing, and nothing is bound.
	efs.mu.Lock()
	efs.listFails = true
	efs.mu.Unlock()

	if target, err := restored.RemovalTarget(ctx, agentauth.Owner{Org: 7, User: 8}); err == nil {
		t.Errorf("a listing that failed: RemovalTarget = %q, want could-not-tell", target)
	}

	// A HOME GIVEN, ITS ACCESS POINT GONE OUTSIDE BILLET: its files may remain, and the removal is
	// refused rather than said done with nothing removed.
	efs.mu.Lock()
	efs.listFails = false
	delete(efs.points, given.EFS.AccessPoint)
	efs.mu.Unlock()

	if target, err := h.RemovalTarget(ctx, agentauth.Owner{Org: 7, User: 8}); err == nil ||
		!strings.Contains(err.Error(), "remove it by hand") {
		t.Errorf("a home whose access point is gone: RemovalTarget = %q, %v; want it refused", target, err)
	}
}

// A REMOVAL'S HOME IS ITS TARGET, PROVED THE OWNER'S AND MINTED FOR THE REMOVAL (#1465): a target
// gone is said gone, never made again; another owner's access point is refused.
func TestARemovalsHomeIsItsTargetAlone(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)
	ctx := t.Context()
	removal := strings.Repeat("c", 32)

	given, err := h.Home(ctx, ownedWorkspace(7, 8), workspace.Compute{})
	if err != nil {
		t.Fatal(err)
	}

	other, err := h.Home(ctx, ownedWorkspace(7, 9), workspace.Compute{})
	if err != nil {
		t.Fatal(err)
	}

	home, gone, err := h.RemovalHome(ctx, agentauth.Owner{Org: 7, User: 8}, removal, given.EFS.AccessPoint)
	if err != nil || gone || home.EFS == nil || home.EFS.AccessPoint != given.EFS.AccessPoint ||
		home.EFS.UID != given.EFS.UID || home.Owner.Org != 7 || home.Owner.User != 8 {
		t.Fatalf("RemovalHome = %+v, %t, %v; want the owner's own %s", home, gone, err, given.EFS.AccessPoint)
	}

	if err := home.Check(); err != nil {
		t.Errorf("a removal's home is not one a node takes: %v", err)
	}

	if _, _, err := h.RemovalHome(ctx, agentauth.Owner{Org: 7, User: 8}, removal, other.EFS.AccessPoint); err == nil {
		t.Error("another owner's access point was taken for this owner's removal")
	}

	created := efs.created

	if _, gone, err := h.RemovalHome(ctx, agentauth.Owner{Org: 7, User: 8}, removal,
		"fsap-00000000000000000"); err != nil || !gone {
		t.Errorf("a target EFS does not hold: gone %t, %v; want it said gone", gone, err)
	}

	if efs.created != created {
		t.Errorf("a removal made %d access points", efs.created-created)
	}
}

// A REMOVAL NEVER GIVES A FRESH UID (#1465): over a ledger restored from before the owner was given
// one, it adopts exactly the uid its target forces, once the listing shows the target as the owner's
// one home; a listing that does not show it is refused, and no uid is given.
func TestARemovalAdoptsItsTargetsUIDExactlyOrNone(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)
	ctx := t.Context()
	owner := agentauth.Owner{Org: 7, User: 8}
	removal := strings.Repeat("d", 32)

	given, err := h.Home(ctx, ownedWorkspace(7, 8), workspace.Compute{})
	if err != nil {
		t.Fatal(err)
	}

	restored, _, _, _ := testEFSHomes(t)
	restored.efs = efs

	efs.mu.Lock()
	efs.unlisted = func(ap efshome.AccessPoint) bool { return ap.ID == given.EFS.AccessPoint }
	efs.mu.Unlock()

	if _, _, err := restored.RemovalHome(ctx, owner, removal, given.EFS.AccessPoint); err == nil {
		t.Fatal("a removal whose target the listing does not show was given a home")
	}

	if uid, known, err := restored.ledger.ReadEFSHomeUID(ctx, 7, 8); err != nil || known {
		t.Fatalf("a refused removal gave the owner uid %d (%t, %v)", uid, known, err)
	}

	efs.mu.Lock()
	efs.unlisted = nil
	efs.mu.Unlock()

	home, gone, err := restored.RemovalHome(ctx, owner, removal, given.EFS.AccessPoint)
	if err != nil || gone || home.EFS == nil || home.EFS.UID != given.EFS.UID {
		t.Fatalf("RemovalHome = %+v, %t, %v; want the target at uid %d", home, gone, err, given.EFS.UID)
	}

	if uid, known, err := restored.ledger.ReadEFSHomeUID(ctx, 7, 8); err != nil || !known || uid != given.EFS.UID {
		t.Fatalf("the restored ledger gives the owner uid %d (%t, %v), want the target's %d adopted", uid, known,
			err, given.EFS.UID)
	}
}

// A TARGET IS DELETED AND PROVED GONE BY ID, ONE DELETE AND ONE DESCRIBE A CALL (#1465): a delete EFS
// took and still describes is not gone, a refused delete says so, and one already gone is gone.
func TestATargetIsProvedGoneByID(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)
	ctx := t.Context()

	given, err := h.Home(ctx, ownedWorkspace(7, 8), workspace.Compute{})
	if err != nil {
		t.Fatal(err)
	}

	target := given.EFS.AccessPoint
	authority := strings.Repeat("a", 32) + "." + strings.Repeat("1", 32)

	// NOT CARRYING THE RUN'S AUTHORITY, NOTHING IS SENT.
	if gone, err := h.DeleteHome(ctx, target, authority); !errors.Is(err, errRemovalNotHeld) || gone ||
		efs.deletes != 0 {
		t.Fatalf("an untagged access point: DeleteHome = %t, %v after %d deletes; want it refused, none sent", gone,
			err, efs.deletes)
	}

	if err := h.AuthorizeRemoval(ctx, target, strings.Repeat("b", 32)+".2"); err != nil {
		t.Fatal(err)
	}

	if gone, err := h.DeleteHome(ctx, target, authority); !errors.Is(err, errRemovalNotHeld) || gone ||
		efs.deletes != 0 {
		t.Fatalf("an access point carrying another authority: DeleteHome = %t, %v after %d deletes; want it "+
			"refused, none sent", gone, err, efs.deletes)
	}

	if err := h.AuthorizeRemoval(ctx, target, authority); err != nil {
		t.Fatal(err)
	}

	efs.mu.Lock()
	efs.deleteFails = true
	efs.mu.Unlock()

	if gone, err := h.DeleteHome(ctx, target, authority); err == nil || gone {
		t.Fatalf("a refused delete: DeleteHome = %t, %v; want it said", gone, err)
	}

	efs.mu.Lock()
	efs.deleteFails, efs.lag = false, 2
	efs.mu.Unlock()

	if gone, err := h.DeleteHome(ctx, target, authority); err != nil || gone {
		t.Fatalf("a delete EFS still describes: DeleteHome = %t, %v; want not gone yet", gone, err)
	}

	if gone, err := h.DeleteHome(ctx, target, authority); err != nil || !gone {
		t.Fatalf("a delete EFS no longer describes: DeleteHome = %t, %v; want gone", gone, err)
	}

	if _, err := h.efs.DescribeAccessPoint(ctx, target); !notFound(err) {
		t.Errorf("the access point is described after DeleteHome answered it gone: %v", err)
	}

	deletes := efs.deletes

	if gone, err := h.DeleteHome(ctx, target, authority); err != nil || !gone || efs.deletes != deletes {
		t.Errorf("a target already gone: DeleteHome = %t, %v after %d more deletes; want gone, none asked", gone,
			err, efs.deletes-deletes)
	}
}

// AN ACCESS POINT OF THE OWNER'S BEING DELETED IS NEVER NOTHING TO REMOVE (#1465): over a ledger restored
// from before the owner was given a home, an access point made under their token that EFS lists as
// deleting, or deleted, says a home was given and may still hold files no access point reaches, so the
// owner's target is refused rather than answered none.
func TestAnAccessPointBeingDeletedIsNeverNothingToRemove(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)
	ctx := t.Context()

	given, err := h.Home(ctx, ownedWorkspace(7, 8), workspace.Compute{})
	if err != nil {
		t.Fatal(err)
	}

	restored, _, _, _ := testEFSHomes(t)
	restored.efs = efs

	for _, state := range []string{"deleting", "deleted"} {
		efs.mu.Lock()
		ap := efs.points[given.EFS.AccessPoint]
		ap.LifeCycleState = state
		efs.points[given.EFS.AccessPoint] = ap
		efs.mu.Unlock()

		if target, err := restored.RemovalTarget(ctx, agentauth.Owner{Org: 7, User: 8}); err == nil || target != "" {
			t.Errorf("an access point of theirs %s: target %q, %v; want it refused, never nothing", state, target,
				err)
		}

		// THE LEDGER'S OWN RECORD OF IT, judged as the listing is.
		if target, err := h.RemovalTarget(ctx, agentauth.Owner{Org: 7, User: 8}); err == nil || target != "" {
			t.Errorf("an access point of theirs %s the ledger records: target %q, %v; want it refused", state,
				target, err)
		}
	}
}
