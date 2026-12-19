package node

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
)

// A DESTROY OF A REQUEST UNKNOWN BEFORE A RECOVERY IS COULD-NOT-TELL WHERE ITS LEASE IS CHARGED
// HERE, AND SUCCESS OTHERWISE (#1172).
//
// A process whose recovery keeps failing serves in draining mode, so the plane's destroys reach
// it. One for a request whose lease an earlier process launched here may still have compute this
// one has not adopted: answered success, the plane would release its lease with the instance
// still running, so it fails, which keeps the lease, and is no custody claim. One for any other
// request is success, since the plane sends a destroy whose owner it does not know to every node,
// and a recovering node failing them all would fail each such destroy in the fleet.
func TestADestroyOfAnUnknownRequestBeforeARecoveryIsCouldNotTellOnlyWhereItsLeaseIs(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)

	// AN EARLIER PROCESS launched a request here, the one its lease was assigned.
	earlier := New(a, host, &fakeJIT{setID: 7}, p, nil)
	if err := earlier.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	lease := assignedLease(t, a)

	assigned, err := a.Lease(t.Context(), lease.ID)
	if err != nil || assigned.RequestID == 0 {
		t.Fatalf("the ledger holds lease %s as %+v (%v), want a request assigned", lease.ID, assigned, err)
	}

	request := assigned.RequestID

	if err := earlier.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: request, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if charged, err := a.Lease(t.Context(), lease.ID); err != nil || charged.Node != host {
		t.Fatalf("the ledger holds lease %s as %+v (%v), want it charged here", lease.ID, charged, err)
	}

	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	if err := r.Destroy(t.Context(), request+1000); err != nil {
		t.Fatalf("a destroy of a request no lease here names, before any recovery, answered %v, want success", err)
	}

	err = r.Destroy(t.Context(), request)
	if err == nil || errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("a destroy of a request whose lease is charged here, before any recovery, answered %v, "+
			"want a failure that is no custody claim", err)
	}

	if len(p.destroyed) != 0 {
		t.Fatalf("a process that had not recovered destroyed %v", p.destroyed)
	}

	// ONCE RECOVERED, it holds the request, adopted rather than destroyed as an orphan, and its
	// destroy removes it.
	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if len(p.destroyed) != 0 {
		t.Fatalf("the recovery destroyed %v, so the destroy after it proves no adoption", p.destroyed)
	}

	if err := r.Destroy(t.Context(), request); err != nil {
		t.Fatalf("a destroy once recovered answered %v", err)
	}

	if len(p.destroyed) != 1 {
		t.Fatalf("the recovered process destroyed %v, want the request's instance", p.destroyed)
	}
}
