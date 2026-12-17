package app

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/workspace"
)

// A REMOVAL'S HOME IS THE OWNER'S OWN ACCESS POINT, MINTED FOR THE REMOVAL (#1465), and an owner
// this deployment never gave a uid has none: nothing is made for them.
func TestARemovalsHomeIsTheOwnersOwnAccessPoint(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)
	ctx := t.Context()
	removal := strings.Repeat("c", 32)

	if home, found, err := h.RemovalHome(ctx, agentauth.Owner{Org: 9, User: 10}, removal); err != nil || found ||
		home.EFS != nil {
		t.Fatalf("an owner never given a home: RemovalHome = %+v, %t, %v; want none", home, found, err)
	}

	if efs.created != 0 {
		t.Fatalf("an owner never given a home had %d access points made", efs.created)
	}

	given, err := h.Home(ctx, ownedWorkspace(7, 8), workspace.Compute{})
	if err != nil {
		t.Fatalf("Home: %v", err)
	}

	home, found, err := h.RemovalHome(ctx, agentauth.Owner{Org: 7, User: 8}, removal)
	if err != nil || !found || home.EFS == nil || home.EFS.AccessPoint != given.EFS.AccessPoint ||
		home.EFS.UID != given.EFS.UID || home.Owner.Org != 7 || home.Owner.User != 8 {
		t.Fatalf("RemovalHome = %+v, %t, %v; want the owner's own access point %s", home, found, err,
			given.EFS.AccessPoint)
	}

	if efs.created != 1 {
		t.Errorf("a removal's home made %d access points, want the one the owner was given", efs.created)
	}

	if err := home.Check(); err != nil {
		t.Errorf("a removal's home is not one a node takes: %v", err)
	}
}

// A HOME'S ACCESS POINT IS DELETED AND PROVED GONE BY ID (#1465): a delete EFS took is not proof,
// the describe answering it gone is; one still described past the settle is could-not-tell, and
// a refused delete says so; and an owner billet made no access point for has nothing to delete.
func TestAHomesAccessPointIsProvedGoneByID(t *testing.T) {
	t.Parallel()

	h, efs, _, _ := testEFSHomes(t)
	ctx := t.Context()
	owner := agentauth.Owner{Org: 7, User: 8}

	if err := h.DeleteHome(ctx, owner); err != nil || efs.deletes != 0 {
		t.Fatalf("an owner with no access point: DeleteHome = %v after %d deletes, want nothing done", err,
			efs.deletes)
	}

	given, err := h.Home(ctx, ownedWorkspace(7, 8), workspace.Compute{})
	if err != nil {
		t.Fatal(err)
	}

	efs.deleteFails = true

	if err := h.DeleteHome(ctx, owner); err == nil || !strings.Contains(err.Error(), "delete owner") {
		t.Fatalf("a refused delete: DeleteHome = %v, want it said", err)
	}

	efs.deleteFails = false
	efs.lag = 1000

	h.settle = 3 * h.poll

	if err := h.DeleteHome(ctx, owner); err == nil || !strings.Contains(err.Error(), "still described") {
		t.Fatalf("an access point still described: DeleteHome = %v, want could-not-tell", err)
	}

	efs.mu.Lock()
	efs.deleting[given.EFS.AccessPoint] = 2
	efs.mu.Unlock()

	h.settle = 100 * h.poll

	if err := h.DeleteHome(ctx, owner); err != nil {
		t.Fatalf("an access point gone after its delete: DeleteHome = %v", err)
	}

	if _, err := h.efs.DescribeAccessPoint(ctx, given.EFS.AccessPoint); !notFound(err) {
		t.Errorf("the access point is described after DeleteHome answered it gone: %v", err)
	}

	// AND ONCE GONE, DELETED AGAIN: already gone is gone.
	if err := h.DeleteHome(ctx, owner); err != nil {
		t.Errorf("an access point already gone: DeleteHome = %v", err)
	}
}
