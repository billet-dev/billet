package nodeplane

import (
	"crypto/sha256"
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/dispatch"
)

// planeWithCrashedPredecessor is a plane on which the process "first" of n1 registered with the
// custody hash of secret and was given l1 (request 7), then a second process of the host ("second")
// registered, and a replacement on another host ("current") took the name and holds l2 (request 8)
// under its own hash, and l3 by an adoption, with no request.
func planeWithCrashedPredecessor(t *testing.T, secret, replacement []byte) *Plane {
	t.Helper()

	p := testPlane(t, WithCommandTimeout(5*time.Second))

	registerAs(t, p, "first")

	p.mu.Lock()
	p.custodyHashes = map[[2]string][sha256.Size]byte{{"n1", "first"}: sha256.Sum256(secret)}
	p.mu.Unlock()

	go func() {
		//nolint:errcheck // the launch's fate is not what these tests are about
		_ = p.NewRunner().Launch(t.Context(), testLease(), dispatch.Job{RequestID: 7})
	}()

	deadline := time.Now().Add(60 * time.Second)

	for {
		_, took, err := p.Poll(t.Context(), "n1", "first")
		if err != nil {
			t.Fatalf("poll: %v", err)
		}

		if took {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("the launch was never delivered")
		}
	}

	if owner, ok := ownerOf(p, "l1"); !ok || owner.custodyHash != sha256.Sum256(secret) {
		t.Fatalf("the delivery recorded %+v (%v), want the first process's custody hash", owner, ok)
	}

	registerAs(t, p, "second")
	registerAs(t, p, "current")

	p.mu.Lock()
	p.custodyHashes[[2]string{"n1", "current"}] = sha256.Sum256(replacement)
	p.owners["l2"] = leaseOwner{node: "n1", incarnation: "current", requestID: 8,
		custodyHash: sha256.Sum256(replacement)}
	p.owners["l3"] = leaseOwner{node: "n1", incarnation: "current", custodyHash: sha256.Sum256(replacement)}
	p.mu.Unlock()

	return p
}

// A PROVED CLAIM MOVES A CRASHED PREDECESSOR'S LEASE ON ITS SECRET, AND NOTHING ELSE (#2332).
//
// The second process, superseded, claims what its host runs: l1 moves on the first's secret, and on
// nothing else, though the first's incarnation is no secret. The replacement's leases never move,
// even on its own secret, since the node's current process is never a predecessor, and neither its
// request-less adoption (l3) nor a lease with no owner (l4) moves without a proof, as an ordinary
// claim would move them.
func TestAProvedClaimMovesACrashedPredecessorsLeaseOnItsSecretAndNothingElse(t *testing.T) {
	t.Parallel()

	secret := []byte("the first process's custody secret")
	other := []byte("some other secret")
	replacement := []byte("the replacement's custody secret")

	claims := []CustodyClaim{{LeaseID: "l1", RequestID: 7}, {LeaseID: "l2", RequestID: 8},
		{LeaseID: "l3", RequestID: 9}, {LeaseID: "l4", RequestID: 10}}

	for _, tc := range []struct {
		name   string
		proofs [][sha256.Size]byte
		want   []string
	}{
		{name: "the first's secret", proofs: [][sha256.Size]byte{sha256.Sum256(other), sha256.Sum256(secret),
			sha256.Sum256(replacement)}, want: []string{"l1"}},
		{name: "no secret, only the incarnation"},
		{name: "another secret", proofs: [][sha256.Size]byte{sha256.Sum256(other)}},
	} {
		p := planeWithCrashedPredecessor(t, secret, replacement)

		held, _ := p.ClaimCustodyProved("n1", "second", claims, tc.proofs)
		if !slices.Equal(held, tc.want) {
			t.Errorf("%s: the proved claim held %v, want %v", tc.name, held, tc.want)
		}

		for _, id := range []string{"l2", "l3"} {
			if owner, _ := ownerOf(p, id); owner.incarnation != "current" {
				t.Errorf("%s: the current process's %s moved to %q", tc.name, id, owner.incarnation)
			}
		}

		if _, ok := ownerOf(p, "l4"); ok {
			t.Errorf("%s: a lease with no owner was recorded to the claimant without a proof", tc.name)
		}
	}
}

// AN ORDINARY CLAIM MOVES NO PREDECESSOR'S DELIVERED LEASE (#2332): only the proved claim does, so
// the claim of what a process holds, sent every few seconds, carries no secret and proves nothing.
func TestAnOrdinaryClaimMovesNoPredecessorsDeliveredLease(t *testing.T) {
	t.Parallel()

	p := planeWithCrashedPredecessor(t, []byte("the first's secret"), []byte("the replacement's"))

	if held, _ := p.ClaimCustody("n1", "second", []CustodyClaim{{LeaseID: "l1", RequestID: 7}}); len(held) != 0 {
		t.Fatalf("an ordinary claim held %v, want nothing of a delivered predecessor's lease", held)
	}
}
