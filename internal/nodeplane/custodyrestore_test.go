package nodeplane

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// claimAs makes a custody claim of leases over srv as incarnation: a proved one presenting secrets,
// or, with none, the plain claim a superseded process sends of what it holds.
func claimAs(t *testing.T, srv *httptest.Server, incarnation string, leases []string, secrets ...[]byte) []string {
	t.Helper()

	req := nodeapi.ClaimCustodyRequest{LeaseIDs: leases, ProvedOnly: len(secrets) > 0}
	for _, s := range secrets {
		req.Predecessors = append(req.Predecessors, hex.EncodeToString(s))
	}

	status, body := wirePost(t, srv, "/v1/nodes/n1/custody", incarnation, nil, req)
	if status != http.StatusOK {
		t.Fatalf("%s's claim answered %d: %s", incarnation, status, body)
	}

	var res nodeapi.ClaimCustodyResponse
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("decode the claim's answer: %v", err)
	}

	return res.Held
}

var (
	firstSecret   = bytes.Repeat([]byte{1}, nodeapi.CustodySecretSize)
	claimSecret   = bytes.Repeat([]byte{4}, nodeapi.CustodySecretSize)
	currentSecret = bytes.Repeat([]byte{2}, nodeapi.CustodySecretSize)
)

// provedBeforeRestart is n1's lease launched by "first", moved by "second"'s proved claim to it on a
// controller that then stops: "current" is the node's current process, which the claim fenced out.
func provedBeforeRestart(t *testing.T, a *alloc.Allocator) string {
	t.Helper()

	_, before := planeOver(t, a)
	registerHashed(t, before, "first", firstSecret)
	id := launchedOn(t, a)
	registerHashed(t, before, "second", claimSecret)
	registerHashed(t, before, "current", currentSecret)
	advanceTo(t, a, id, alloc.PhaseCustody)

	if held := claimAs(t, before, "second", []string{id}, firstSecret); !slices.Equal(held, []string{id}) {
		t.Fatalf("the proved claim held %v, want the lease", held)
	}

	launch, err := a.LeaseLaunch(t.Context(), id)
	sum := sha256.Sum256(claimSecret)
	if err != nil || launch.ProvedHolder != "second" || launch.ProvedCustodyHash != hex.EncodeToString(sum[:]) {
		t.Fatalf("the ledger keeps the proved move as %+v (%v), want its claimant and the hash it registered with",
			launch, err)
	}

	if status, code := renew(t, a, before, "current", id); status != http.StatusConflict ||
		code != nodeapi.CodeHeldElsewhere {
		t.Fatalf("before the restart the current process's renewal answered %d %q, want it held elsewhere",
			status, code)
	}

	return id
}

// wantFenced holds that the current process is refused the lease held elsewhere and its claimant
// renews it.
func wantFenced(t *testing.T, a *alloc.Allocator, srv *httptest.Server, plane *Plane, id, when string) {
	t.Helper()

	if status, code := renew(t, a, srv, "current", id); status != http.StatusConflict ||
		code != nodeapi.CodeHeldElsewhere {
		t.Errorf("%s, the current process's renewal answered %d %q, want %d %q", when, status, code,
			http.StatusConflict, nodeapi.CodeHeldElsewhere)
	}

	if status, code := renew(t, a, srv, "second", id); status != http.StatusNoContent {
		t.Errorf("%s, the claimant's renewal answered %d %q, want it admitted", when, status, code)
	}

	sum := sha256.Sum256(claimSecret)
	if owner, ok := ownerOf(plane, id); !ok || owner.incarnation != "second" || !owner.proved ||
		owner.custodyHash != sum {
		t.Errorf("%s, the plane holds the lease by %+v (%v), want the claimant's proved record with its hash",
			when, owner, ok)
	}
}

// A PROVED CLAIM'S FENCE SURVIVES A CONTROLLER'S RESTART, WHICHEVER PROCESS SPEAKS FIRST (#2345). A
// restarted plane remembers nothing; the ledger's proved holder and its hash put the fence back, at the
// current process's registration or at the claimant's plain claim, so exactly one process renews the
// lease, across two restarts in a row.
func TestAProvedClaimsFenceSurvivesAControllerRestart(t *testing.T) {
	t.Parallel()

	t.Run("the current process registers first", func(t *testing.T) {
		t.Parallel()

		a := openLedger(t)
		id := provedBeforeRestart(t, a)

		for _, restart := range []string{"after one restart", "after a second restart"} {
			plane, after := planeOver(t, a)
			registerHashed(t, after, "current", currentSecret)
			wantFenced(t, a, after, plane, id, restart)
		}
	})

	t.Run("the claimant claims first", func(t *testing.T) {
		t.Parallel()

		a := openLedger(t)
		id := provedBeforeRestart(t, a)

		for _, restart := range []string{"after one restart", "after a second restart"} {
			plane, after := planeOver(t, a)
			if held := claimAs(t, after, "second", []string{id}); !slices.Equal(held, []string{id}) {
				t.Fatalf("%s, the claimant's plain claim held %v, want the lease", restart, held)
			}

			registerHashed(t, after, "current", currentSecret)
			wantFenced(t, a, after, plane, id, restart)
		}
	})
}

// A LEASE WHOSE CLAIMANT ENDED MOVES TO THE CURRENT PROCESS ON ITS SECRET, AND ON NOTHING ELSE (#2347).
// After a restart restored the fence, the current process's proved claim moves the lease only on the
// claimant's own secret, which a later process of its host knows only once the claimant has ended: not
// on the launching process's secret, nor on none. Then the current process renews it and the claimant
// is refused.
func TestALeaseWhoseClaimantEndedMovesOnItsSecret(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	id := provedBeforeRestart(t, a)

	plane, after := planeOver(t, a)
	registerHashed(t, after, "current", currentSecret)

	if held := claimAs(t, after, "current", []string{id}, firstSecret); len(held) != 0 {
		t.Fatalf("a claim on the launching process's secret, the claimant alive, held %v", held)
	}

	if held := claimAs(t, after, "current", []string{id}); len(held) != 0 {
		t.Fatalf("a plain claim by the current process held %v", held)
	}

	wantFenced(t, a, after, plane, id, "while the claimant runs")

	if held := claimAs(t, after, "current", []string{id}, firstSecret, claimSecret); !slices.Equal(held, []string{id}) {
		t.Fatalf("a claim on the claimant's secret held %v, want the lease", held)
	}

	if status, code := renew(t, a, after, "current", id); status != http.StatusNoContent {
		t.Errorf("once it holds the lease, the current process's renewal answered %d %q, want it admitted",
			status, code)
	}

	if status, code := renew(t, a, after, "second", id); status != http.StatusConflict ||
		code != nodeapi.CodeSuperseded {
		t.Errorf("the ended claimant's renewal answered %d %q, want %d %q", status, code,
			http.StatusConflict, nodeapi.CodeSuperseded)
	}
}

// A MOVE RECORDED WITHOUT A HASH IS NOT RESTORED (#2345): before migration 180 the ledger kept the
// claimant and no hash, and a fence restored from it could never be lifted by a proof, so after a
// restart the current process is admitted as it was, by its registration or beside the claimant's plain
// claim.
func TestAMoveRecordedWithoutAHashIsNotRestored(t *testing.T) {
	t.Parallel()

	for _, claimantFirst := range []bool{false, true} {
		a := openLedger(t)
		id := provedBeforeRestart(t, a)

		if err := a.RecordProvedHolder(t.Context(), id, "second", ""); err != nil {
			t.Fatalf("record the move as an older controller did: %v", err)
		}

		plane, after := planeOver(t, a)
		if claimantFirst {
			claimAs(t, after, "second", []string{id})
		}

		registerHashed(t, after, "current", currentSecret)

		if status, code := renew(t, a, after, "current", id); status != http.StatusNoContent {
			t.Errorf("claimant first %v: the current process's renewal answered %d %q, want it admitted",
				claimantFirst, status, code)
		}

		if owner, ok := ownerOf(plane, id); ok && owner.proved {
			t.Errorf("claimant first %v: the plane restored %+v, want no proved record", claimantFirst, owner)
		}
	}
}
