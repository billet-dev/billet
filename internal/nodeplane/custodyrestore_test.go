package nodeplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// claimAs makes a custody claim of leases over srv as incarnation, saying own's hash as the node's client
// does on every claim (none where own is nil, as an older node): a proved one presenting secrets, or, with
// none, the plain claim a superseded process sends of what it holds.
func claimAs(t *testing.T, srv *httptest.Server, incarnation string, own []byte, leases []string,
	secrets ...[]byte,
) []string {
	t.Helper()

	req := nodeapi.ClaimCustodyRequest{LeaseIDs: leases, ProvedOnly: len(secrets) > 0}
	for _, s := range secrets {
		req.Predecessors = append(req.Predecessors, hex.EncodeToString(s))
	}

	header := map[string]string{}
	if own != nil {
		header[nodeapi.HeaderCustodyHash] = hashOf(own)
	}

	status, body := wirePost(t, srv, "/v1/nodes/n1/custody", incarnation, header, req)
	if status != http.StatusOK {
		t.Fatalf("%s's claim answered %d: %s", incarnation, status, body)
	}

	var res nodeapi.ClaimCustodyResponse
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("decode the claim's answer: %v", err)
	}

	return res.Held
}

// hashOf is a secret's custody hash in the ledger's spelling.
func hashOf(secret []byte) string {
	sum := sha256.Sum256(secret)

	return hex.EncodeToString(sum[:])
}

// registerListing registers n1 as incarnation with secret's hash and an inventory naming instances.
func registerListing(t *testing.T, srv *httptest.Server, incarnation string, secret []byte, instances ...string) {
	t.Helper()

	status, body := wirePost(t, srv, "/v1/register", incarnation,
		map[string]string{nodeapi.HeaderCustodyHash: hashOf(secret)}, nodeapi.RegisterRequest{
			Version: nodeapi.Version, Node: "n1", Provider: config.ProviderDocker,
			Deployment: deployment, Incarnation: incarnation, VCPU: 8, Memory: 32 * config.GiB,
			InventoryKnown: true, Instances: instances,
		})
	if status != http.StatusOK {
		t.Fatalf("register n1 as %s answered %d: %s", incarnation, status, body)
	}
}

var (
	firstSecret   = bytes.Repeat([]byte{1}, nodeapi.CustodySecretSize)
	claimSecret   = bytes.Repeat([]byte{4}, nodeapi.CustodySecretSize)
	currentSecret = bytes.Repeat([]byte{2}, nodeapi.CustodySecretSize)
)

// provedBeforeRestart is n1's lease launched by "first", moved by "second"'s proved claim to it on a
// controller that then stops: "current" is the node's current process, which the claim fenced out.
// "second" registered saying no hash, so the plane knows its hash only from its claim's header, as a
// restarted plane, or one that pruned it, does.
func provedBeforeRestart(t *testing.T, a *alloc.Allocator) string {
	t.Helper()

	_, before := planeOver(t, a)
	registerHashed(t, before, "first", firstSecret)
	id := launchedOn(t, a)
	registerHashed(t, before, "second", nil)
	registerHashed(t, before, "current", currentSecret)
	advanceTo(t, a, id, alloc.PhaseCustody)

	if held := claimAs(t, before, "second", claimSecret, []string{id}, firstSecret); !slices.Equal(held, []string{id}) {
		t.Fatalf("the proved claim held %v, want the lease", held)
	}

	launch, err := a.LeaseLaunch(t.Context(), id)
	if err != nil || launch.ProvedHolder != "second" || launch.ProvedCustodyHash != hashOf(claimSecret) {
		t.Fatalf("the ledger keeps the proved move as %+v (%v), want its claimant and the hash it said", launch, err)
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

	if owner, ok := ownerOf(plane, id); !ok || owner.incarnation != "second" || !owner.proved ||
		owner.custodyHash != sha256.Sum256(claimSecret) {
		t.Errorf("%s, the plane holds the lease by %+v (%v), want the claimant's proved record with its hash",
			when, owner, ok)
	}
}

// A PROVED CLAIM'S FENCE SURVIVES A CONTROLLER'S RESTART, WHICHEVER PROCESS SPEAKS FIRST (#2345). A
// restarted plane remembers nothing; the ledger's proved holder and its hash put the fence back, at the
// current process's registration (with or without an inventory naming the lease) or at the claimant's
// plain claim, so exactly one process renews the lease, across two restarts in a row.
func TestAProvedClaimsFenceSurvivesAControllerRestart(t *testing.T) {
	t.Parallel()

	for _, order := range []string{"registers", "registers listing it", "claimant claims first"} {
		t.Run(order, func(t *testing.T) {
			t.Parallel()

			a := openLedger(t)
			id := provedBeforeRestart(t, a)

			for _, restart := range []string{"after one restart", "after a second restart"} {
				plane, after := planeOver(t, a)

				switch order {
				case "registers":
					registerHashed(t, after, "current", currentSecret)
				case "registers listing it":
					registerListing(t, after, "current", currentSecret, id)
				default:
					if held := claimAs(t, after, "second", claimSecret, []string{id}); !slices.Equal(held, []string{id}) {
						t.Fatalf("%s, the claimant's plain claim held %v, want the lease", restart, held)
					}

					registerHashed(t, after, "current", currentSecret)
				}

				wantFenced(t, a, after, plane, id, restart)
			}
		})
	}
}

// A LEASE WHOSE CLAIMANT ENDED MOVES TO THE CURRENT PROCESS ON ITS SECRET, AND ON NOTHING ELSE (#2347).
// After a restart restored the fence, the current process's proved claim moves the lease only on the
// claimant's own secret, which a later process of its host knows only once the claimant has ended: not
// on the launching process's secret, nor on none. Then the current process renews it, the claimant is
// refused, and the move outlives another restart.
func TestALeaseWhoseClaimantEndedMovesOnItsSecret(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	id := provedBeforeRestart(t, a)

	plane, after := planeOver(t, a)
	registerHashed(t, after, "current", currentSecret)

	if held := claimAs(t, after, "current", currentSecret, []string{id}, firstSecret); len(held) != 0 {
		t.Fatalf("a claim on the launching process's secret, the claimant alive, held %v", held)
	}

	if held := claimAs(t, after, "current", currentSecret, []string{id}); len(held) != 0 {
		t.Fatalf("a plain claim by the current process held %v", held)
	}

	wantFenced(t, a, after, plane, id, "while the claimant runs")

	if held := claimAs(t, after, "current", currentSecret, []string{id}, firstSecret, claimSecret); !slices.Equal(held, []string{id}) {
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

	// AND THE MOVE OUTLIVES ANOTHER RESTART: the ledger names the current process its proved holder now,
	// so no fence comes back for the ended claimant, by the registration or by a claim of its.
	launch, err := a.LeaseLaunch(t.Context(), id)
	if err != nil || launch.ProvedHolder != "current" || launch.ProvedCustodyHash != hashOf(currentSecret) {
		t.Fatalf("after the exit claim the ledger keeps %+v (%v), want the current process and its hash", launch, err)
	}

	_, again := planeOver(t, a)
	registerHashed(t, again, "current", currentSecret)

	if held := claimAs(t, again, "second", claimSecret, []string{id}); len(held) != 0 {
		t.Errorf("after another restart the ended claimant's plain claim held %v", held)
	}

	if status, code := renew(t, a, again, "current", id); status != http.StatusNoContent {
		t.Errorf("after another restart the current process's renewal answered %d %q, want it admitted",
			status, code)
	}
}

// A MOVE RECORDED WITHOUT A HASH IS NOT RESTORED (#2345): before migration 180, or from a node that says
// none on its claim, the ledger keeps the claimant and no hash, and a fence restored from it could never
// be lifted by a proof, so after a restart the current process is admitted as it was, by its
// registration or beside the claimant's plain claim.
func TestAMoveRecordedWithoutAHashIsNotRestored(t *testing.T) {
	t.Parallel()

	for _, claimantFirst := range []bool{false, true} {
		a := openLedger(t)

		_, before := planeOver(t, a)
		registerHashed(t, before, "first", firstSecret)
		id := launchedOn(t, a)
		registerHashed(t, before, "second", nil)
		registerHashed(t, before, "current", currentSecret)
		advanceTo(t, a, id, alloc.PhaseCustody)

		if held := claimAs(t, before, "second", nil, []string{id}, firstSecret); !slices.Equal(held, []string{id}) {
			t.Fatalf("an older node's proved claim held %v, want the lease", held)
		}

		launch, err := a.LeaseLaunch(t.Context(), id)
		if err != nil || launch.ProvedHolder != "second" || launch.ProvedCustodyHash != "" {
			t.Fatalf("an older node's proved move is kept as %+v (%v), want its claimant and no hash", launch, err)
		}

		plane, after := planeOver(t, a)
		if claimantFirst {
			if held := claimAs(t, after, "second", nil, []string{id}); !slices.Equal(held, []string{id}) {
				t.Fatalf("the claimant's plain claim held %v, want the lease", held)
			}
		}

		registerHashed(t, after, "current", currentSecret)

		if status, code := renew(t, a, after, "current", id); status != http.StatusNoContent {
			t.Errorf("claimant first %v: the current process's renewal answered %d %q, want it admitted",
				claimantFirst, status, code)
		}

		want := "current"
		if claimantFirst {
			want = "second"
		}

		if owner, ok := ownerOf(plane, id); !ok || owner.proved || owner.incarnation != want {
			t.Errorf("claimant first %v: the plane holds the lease by %+v (%v), want %s's record, not proved",
				claimantFirst, owner, ok, want)
		}
	}
}

// recordFailing is a's store whose next fail records of a proved holder fail, and whose proved leases'
// read fails while unreadable is set.
type recordFailing struct {
	*alloc.Allocator

	fail       atomic.Int32
	unreadable atomic.Bool
}

func (s *recordFailing) RecordProvedHolder(ctx context.Context, leaseID, holder, custodyHash string) error {
	if s.fail.Load() > 0 && s.fail.Add(-1) >= 0 {
		return errors.New("the ledger refused the write")
	}

	return s.Allocator.RecordProvedHolder(ctx, leaseID, holder, custodyHash)
}

func (s *recordFailing) ProvedLeases(ctx context.Context, node string) ([]alloc.ProvedLease, error) {
	if s.unreadable.Load() {
		return nil, errors.New("the ledger did not answer")
	}

	return s.Allocator.ProvedLeases(ctx, node)
}

// planeOverStore is planeOver with store in front of its allocator's ledger.
func planeOverStore(t *testing.T, store *recordFailing) (*Plane, *httptest.Server) {
	t.Helper()

	log := slog.New(slog.DiscardHandler)
	p := New(log, deployment, time.Minute, WithRegistrar(store.Allocator), WithTierCatalog([]config.Tier{testTier()}))

	srv := httptest.NewServer(Handler(log, p, store, nil))
	t.Cleanup(srv.Close)

	return p, srv
}

// A PROVED MOVE WHOSE RECORD FAILED IS RECORDED BY ITS CLAIMANT'S NEXT CLAIM (#2345): the fence then
// survives a restart, though the write at the move was refused.
func TestAProvedMoveWhoseRecordFailedIsRecordedByTheNextClaim(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	store := &recordFailing{Allocator: a}

	_, before := planeOverStore(t, store)
	registerHashed(t, before, "first", firstSecret)
	id := launchedOn(t, a)
	registerHashed(t, before, "second", nil)
	registerHashed(t, before, "current", currentSecret)
	advanceTo(t, a, id, alloc.PhaseCustody)

	store.fail.Store(1)

	if held := claimAs(t, before, "second", claimSecret, []string{id}, firstSecret); !slices.Equal(held, []string{id}) {
		t.Fatalf("the proved claim held %v, want the lease", held)
	}

	if launch, err := a.LeaseLaunch(t.Context(), id); err != nil || launch.ProvedHolder != "" {
		t.Fatalf("the refused write left %+v (%v), want nothing recorded, or this proves nothing", launch, err)
	}

	if held := claimAs(t, before, "second", claimSecret, []string{id}); !slices.Equal(held, []string{id}) {
		t.Fatalf("the claimant's next plain claim held %v, want the lease", held)
	}

	launch, err := a.LeaseLaunch(t.Context(), id)
	if err != nil || launch.ProvedHolder != "second" || launch.ProvedCustodyHash != hashOf(claimSecret) {
		t.Fatalf("after the next claim the ledger keeps %+v (%v), want the claimant and its hash", launch, err)
	}

	plane, after := planeOver(t, a)
	registerHashed(t, after, "current", currentSecret)
	wantFenced(t, a, after, plane, id, "after the restart")
}

// A REGISTRATION THAT CANNOT READ WHAT A PROVED CLAIM MOVED IS REFUSED (#2345): could-not-tell is never
// "nothing moved", which would let the registrant adopt a lease fenced to another process.
func TestARegistrationThatCannotReadProvedLeasesIsRefused(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	id := provedBeforeRestart(t, a)

	store := &recordFailing{Allocator: a}
	store.unreadable.Store(true)

	plane, after := planeOverStore(t, store)

	status, body := wirePost(t, after, "/v1/register", "current",
		map[string]string{nodeapi.HeaderCustodyHash: hashOf(currentSecret)}, nodeapi.RegisterRequest{
			Version: nodeapi.Version, Node: "n1", Provider: config.ProviderDocker,
			Deployment: deployment, Incarnation: "current", VCPU: 8, Memory: 32 * config.GiB,
		})
	if status != http.StatusServiceUnavailable ||
		!strings.Contains(string(body), "could not read the leases a proved claim moved") {
		t.Fatalf("a registration that could not read the proved leases answered %d: %s, want 503 saying so",
			status, body)
	}

	if owner, ok := ownerOf(plane, id); ok {
		t.Errorf("the refused registration left %+v holding the lease", owner)
	}
}

// A NON-CLAIMANT'S PLAIN CLAIM RESTORES NO FENCE (#2345): only the process the ledger names its proved
// holder is restored as proved; another process's plain claim on a restarted plane is the plain claim it
// always was.
func TestANonClaimantsPlainClaimRestoresNoFence(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	id := provedBeforeRestart(t, a)

	plane, after := planeOver(t, a)

	if held := claimAs(t, after, "third", nil, []string{id}); !slices.Equal(held, []string{id}) {
		t.Fatalf("another process's plain claim held %v, want the lease, an ordinary claim on an unheld lease", held)
	}

	if owner, ok := ownerOf(plane, id); !ok || owner.incarnation != "third" || owner.proved {
		t.Errorf("another process's plain claim recorded %+v (%v), want its own record, not proved", owner, ok)
	}
}

// A LEASE A WITHDRAWN CLAIMANT LEFT TO THE REGISTRANT IS RECORDED AS THE REGISTRANT'S (#2345): its next
// restart fences it to nobody gone.
func TestALeaseAWithdrawnClaimantLeftIsRecordedAsTheRegistrants(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	id := provedBeforeRestart(t, a)

	plane, after := planeOver(t, a)
	registerHashed(t, after, "current", currentSecret)
	wantFenced(t, a, after, plane, id, "after the restart")

	plane.mu.Lock()
	plane.withdrawn = map[string]map[string]bool{"n1": {"second": true}}
	plane.mu.Unlock()

	registerListing(t, after, "current", currentSecret, id)

	if owner, ok := ownerOf(plane, id); !ok || owner.incarnation != "current" {
		t.Fatalf("the withdrawn claimant's lease is held by %+v (%v), want the registrant's, or this proves nothing",
			owner, ok)
	}

	launch, err := a.LeaseLaunch(t.Context(), id)
	if err != nil || launch.ProvedHolder != "current" || launch.ProvedCustodyHash != hashOf(currentSecret) {
		t.Fatalf("the ledger keeps %+v (%v), want the registrant and its hash", launch, err)
	}

	_, again := planeOver(t, a)
	registerHashed(t, again, "current", currentSecret)

	if status, code := renew(t, a, again, "current", id); status != http.StatusNoContent {
		t.Errorf("after another restart the registrant's renewal answered %d %q, want it admitted", status, code)
	}
}

// A PROVED LEASE OF A QUARANTINE IS RESTORED, AND ANOTHER NODE'S IS NOT (#2345): the registration reads
// the node's own proved leases, quarantined ones included.
func TestAQuarantinedProvedLeaseIsRestoredAndAnotherNodesIsNot(t *testing.T) {
	t.Parallel()

	clock := newTestClock()
	a := openLedgerOn(t, clock)
	id := provedBeforeRestart(t, a)
	reaped(t, a, clock, id)

	leases, err := a.ProvedLeases(t.Context(), "n2")
	if err != nil || len(leases) != 0 {
		t.Fatalf("another node's proved leases are %+v (%v), want none", leases, err)
	}

	plane, after := planeOver(t, a)
	registerHashed(t, after, "current", currentSecret)

	if owner, ok := ownerOf(plane, id); !ok || owner.incarnation != "second" || !owner.proved {
		t.Fatalf("the quarantined proved lease is held by %+v (%v), want its claimant's proved record", owner, ok)
	}

	if status, code := renew(t, a, after, "current", id); status != http.StatusConflict ||
		code != nodeapi.CodeHeldElsewhere {
		t.Errorf("the current process's renewal of the quarantined lease answered %d %q, want it held elsewhere",
			status, code)
	}
}
