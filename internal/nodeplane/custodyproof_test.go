package nodeplane

import (
	"crypto/sha256"
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/dispatch"
)

// A CLAIM PROVES A CRASHED PREDECESSOR'S LEASE ITS HOST'S OWN BY THAT PROCESS'S SECRET (#2332).
//
// The first process registered with a custody hash and was given l1; it crashed, a second process
// of the host registered, and a replacement on another host took the name. The second, superseded,
// claims l1: presenting the first's secret moves it; naming nothing, or another secret, moves
// nothing, though the first's incarnation is no secret; and the replacement's own lease never
// moves, even on its own secret, since the node's current process is never a predecessor.
func TestAClaimProvesAPredecessorsLeaseByItsSecret(t *testing.T) {
	t.Parallel()

	secret := []byte("the first process's custody secret")
	other := []byte("some other secret")
	replacement := []byte("the replacement's custody secret")

	for _, tc := range []struct {
		name   string
		proofs [][sha256.Size]byte
		want   bool
	}{
		{name: "the first's secret", proofs: [][sha256.Size]byte{sha256.Sum256(other), sha256.Sum256(secret)}, want: true},
		{name: "no secret, only the incarnation"},
		{name: "another secret", proofs: [][sha256.Size]byte{sha256.Sum256(other)}},
	} {
		p := testPlane(t, WithCommandTimeout(5*time.Second))

		registerAs(t, p, "first")

		p.mu.Lock()
		p.custodyHashes = map[string][sha256.Size]byte{"first": sha256.Sum256(secret)}
		p.mu.Unlock()

		go func() {
			//nolint:errcheck // the launch's fate is not what this test is about
			_ = p.NewRunner().Launch(t.Context(), testLease(), dispatch.Job{RequestID: 7})
		}()

		deadline := time.Now().Add(60 * time.Second)

		for {
			_, took, err := p.Poll(t.Context(), "n1", "first")
			if err != nil {
				t.Fatalf("%s: poll: %v", tc.name, err)
			}

			if took {
				break
			}

			if time.Now().After(deadline) {
				t.Fatalf("%s: the launch was never delivered", tc.name)
			}
		}

		if owner, ok := ownerOf(p, "l1"); !ok || owner.custodyHash != sha256.Sum256(secret) {
			t.Fatalf("%s: the delivery recorded %+v (%v), want the first process's custody hash", tc.name, owner, ok)
		}

		registerAs(t, p, "second")
		registerAs(t, p, "current")

		p.mu.Lock()
		p.custodyHashes["current"] = sha256.Sum256(replacement)
		p.owners["l2"] = leaseOwner{node: "n1", incarnation: "current", requestID: 8,
			custodyHash: sha256.Sum256(replacement)}
		p.mu.Unlock()

		held, _ := p.ClaimCustody("n1", "second", []CustodyClaim{{LeaseID: "l1", RequestID: 7}}, tc.proofs...)
		if got := slices.Contains(held, "l1"); got != tc.want {
			t.Errorf("%s: the claim held l1 %v, want %v", tc.name, got, tc.want)
		}

		owner, _ := ownerOf(p, "l1")
		if moved := owner.incarnation == "second"; moved != tc.want {
			t.Errorf("%s: l1's owner is %q, want moved %v", tc.name, owner.incarnation, tc.want)
		}

		held, _ = p.ClaimCustody("n1", "second", []CustodyClaim{{LeaseID: "l2", RequestID: 8}},
			sha256.Sum256(replacement))
		if slices.Contains(held, "l2") {
			t.Errorf("%s: the node's current process's lease moved on its own secret", tc.name)
		}
	}
}
