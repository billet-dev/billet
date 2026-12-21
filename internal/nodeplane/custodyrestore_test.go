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
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// claimAs makes a custody claim of leases over srv as incarnation, with header beside it: a proved one
// presenting secrets, or, with none, the plain claim a superseded process sends of what it holds.
func claimAs(t *testing.T, srv *httptest.Server, incarnation string, header map[string]string, leases []string,
	secrets ...[]byte,
) []string {
	t.Helper()

	req := nodeapi.ClaimCustodyRequest{LeaseIDs: leases, ProvedOnly: len(secrets) > 0}
	for _, s := range secrets {
		req.Predecessors = append(req.Predecessors, hex.EncodeToString(s))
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
	madeUpSecret  = bytes.Repeat([]byte{9}, nodeapi.CustodySecretSize)
)

// deliveredOn reserves a lease for n1, binds and assigns it (request 42), and delivers its launch over
// plane to process "first", which takes it, so the plane records it as that process's own delivery; then
// runs it to busy.
func deliveredOn(t *testing.T, a *alloc.Allocator, plane *Plane) string {
	t.Helper()

	reserved, err := a.Reserve(t.Context(), testTier().Label)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}

	if err := a.Bind(t.Context(), reserved.ID, reserved.Epoch, "n1"); err != nil {
		t.Fatalf("bind: %v", err)
	}

	const incarnation = "first"

	if err := a.Assign(t.Context(), reserved.ID, reserved.Epoch, 1, 42); err != nil {
		t.Fatalf("assign: %v", err)
	}

	lease, err := a.Lease(t.Context(), reserved.ID)
	if err != nil {
		t.Fatalf("read lease: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	t.Cleanup(func() {
		cancel()
		<-done
	})

	go func() {
		defer close(done)

		//nolint:errcheck // the launch's answer is not what these tests are about; its delivery is
		_ = plane.NewRunner().Launch(ctx, lease, dispatch.Job{RequestID: 42})
	}()

	deadline := time.Now().Add(60 * time.Second)

	for {
		_, took, err := plane.Poll(t.Context(), "n1", incarnation)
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

	if owner, ok := ownerOf(plane, lease.ID); !ok || owner.incarnation != incarnation || owner.requestID != 42 {
		t.Fatalf("the delivery recorded %+v (%v), want %s's own delivery of request 42", owner, ok, incarnation)
	}

	advanceTo(t, a, lease.ID, alloc.PhaseLaunching, alloc.PhaseOnline, alloc.PhaseBusy)

	return lease.ID
}

// provedBeforeRestart is n1's lease delivered to "first", moved by "second"'s proved claim to it on a
// controller that then stops: "current" is the node's current process, which the claim fenced out. As
// in a deployment, "second" registered with its hash and, holding nothing, was forgotten by the plane
// when "current" registered, so its move is recorded under the hash the ledger kept for its registration.
// claimantHash says whether "second" registered saying its hash.
func provedBeforeRestart(t *testing.T, a *alloc.Allocator, claimantHash bool) string {
	t.Helper()

	before, srv := planeOver(t, a)
	registerHashed(t, srv, "first", firstSecret)
	id := deliveredOn(t, a, before)

	var said []byte
	if claimantHash {
		said = claimSecret
	}

	registerHashed(t, srv, "second", said)
	registerHashed(t, srv, "current", currentSecret)
	advanceTo(t, a, id, alloc.PhaseCustody)

	if before.KnowsCustodyHash("n1", "second") {
		t.Fatal("the plane still knows the claimant's hash after the current process registered; the test " +
			"needs it forgotten, as a deployment's plane forgets it")
	}

	if held := claimAs(t, srv, "second", nil, []string{id}, firstSecret); !slices.Equal(held, []string{id}) {
		t.Fatalf("the proved claim held %v, want the lease", held)
	}

	want := ""
	if claimantHash {
		want = hashOf(claimSecret)
	}

	launch, err := a.LeaseLaunch(t.Context(), id)
	if err != nil || launch.ProvedHolder != "second" || launch.ProvedCustodyHash != want {
		t.Fatalf("the ledger keeps the proved move as %+v (%v), want its claimant and the hash %q", launch, err, want)
	}

	if status, code := renew(t, a, srv, "current", id); status != http.StatusConflict ||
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
		owner.custodyHash != sha256.Sum256(claimSecret) || owner.requestID != 42 {
		t.Errorf("%s, the plane holds the lease by %+v (%v), want the claimant's proved record with its hash "+
			"and request", when, owner, ok)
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
			id := provedBeforeRestart(t, a, true)

			for _, restart := range []string{"after one restart", "after a second restart"} {
				plane, after := planeOver(t, a)

				switch order {
				case "registers":
					registerHashed(t, after, "current", currentSecret)
				case "registers listing it":
					registerListing(t, after, "current", currentSecret, id)

					plane.mu.Lock()
					listed := plane.nodes["n1"] != nil && plane.nodes["n1"].inventoryKnown
					plane.mu.Unlock()

					if !listed {
						t.Fatalf("%s, the registration's inventory was not taken; the test needs it", restart)
					}
				default:
					if held := claimAs(t, after, "second", nil, []string{id}); !slices.Equal(held, []string{id}) {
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
	id := provedBeforeRestart(t, a, true)

	plane, after := planeOver(t, a)
	registerHashed(t, after, "current", currentSecret)

	if held := claimAs(t, after, "current", nil, []string{id}, firstSecret); len(held) != 0 {
		t.Fatalf("a claim on the launching process's secret, the claimant alive, held %v", held)
	}

	if held := claimAs(t, after, "current", nil, []string{id}); len(held) != 0 {
		t.Fatalf("a plain claim by the current process held %v", held)
	}

	wantFenced(t, a, after, plane, id, "while the claimant runs")

	if held := claimAs(t, after, "current", nil, []string{id}, firstSecret, claimSecret); !slices.Equal(held, []string{id}) {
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

	if held := claimAs(t, again, "second", nil, []string{id}); len(held) != 0 {
		t.Errorf("after another restart the ended claimant's plain claim held %v", held)
	}

	if status, code := renew(t, a, again, "current", id); status != http.StatusNoContent {
		t.Errorf("after another restart the current process's renewal answered %d %q, want it admitted",
			status, code)
	}
}

// A NAME IS NEVER A PROOF (#2345): a claim saying a hash for the claimant's process, as anything holding
// the node's certificate could, names nothing the plane keeps. The claimant's hash is its registration's
// alone, so a secret made up for it moves nothing, and the claimant's own still does.
func TestAClaimSayingAHashForTheClaimantChangesNothing(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	id := provedBeforeRestart(t, a, true)

	plane, after := planeOver(t, a)

	said := map[string]string{nodeapi.HeaderCustodyHash: hashOf(madeUpSecret)}
	if held := claimAs(t, after, "second", said, []string{id}); !slices.Equal(held, []string{id}) {
		t.Fatalf("the plain claim saying a made-up hash held %v, want the lease", held)
	}

	registerHashed(t, after, "current", currentSecret)
	wantFenced(t, a, after, plane, id, "after a claim said a made-up hash")

	if held := claimAs(t, after, "current", nil, []string{id}, madeUpSecret); len(held) != 0 {
		t.Fatalf("a claim on the made-up secret held %v", held)
	}

	if launch, err := a.LeaseLaunch(t.Context(), id); err != nil || launch.ProvedCustodyHash != hashOf(claimSecret) {
		t.Fatalf("the ledger keeps %+v (%v), want the claimant's registered hash", launch, err)
	}

	if held := claimAs(t, after, "current", nil, []string{id}, claimSecret); !slices.Equal(held, []string{id}) {
		t.Fatalf("a claim on the claimant's own secret held %v, want the lease", held)
	}

	// NOR IS A HASH SAID BEFORE THE MOVE what the move is recorded under: a claim saying a made-up hash for
	// the claimant, whose hash the plane forgot, then the claimant's own proved claim.
	b := openLedger(t)

	before, srv := planeOver(t, b)
	registerHashed(t, srv, "first", firstSecret)
	moved := deliveredOn(t, b, before)
	registerHashed(t, srv, "second", claimSecret)
	registerHashed(t, srv, "current", currentSecret)
	advanceTo(t, b, moved, alloc.PhaseCustody)

	if held := claimAs(t, srv, "second", said, []string{moved}); len(held) != 0 {
		t.Fatalf("a plain claim of the first process's delivery held %v, want nothing", held)
	}

	if held := claimAs(t, srv, "second", nil, []string{moved}, firstSecret); !slices.Equal(held, []string{moved}) {
		t.Fatalf("the claimant's proved claim held %v, want the lease", held)
	}

	if launch, err := b.LeaseLaunch(t.Context(), moved); err != nil || launch.ProvedCustodyHash != hashOf(claimSecret) {
		t.Errorf("the move is recorded as %+v (%v), want the claimant's registered hash", launch, err)
	}
}

// A MOVE RECORDED WITHOUT A HASH IS NOT RESTORED (#2345): before migration 181, or by a claimant whose
// registration said none or is not kept, the ledger keeps the claimant and no hash, and a fence restored
// from it could never be lifted by a proof, so after a restart the current process is admitted as it was,
// by its registration or beside the claimant's plain claim, and the ledger is left as it was.
func TestAMoveRecordedWithoutAHashIsNotRestored(t *testing.T) {
	t.Parallel()

	for _, claimantFirst := range []bool{false, true} {
		a := openLedger(t)
		id := provedBeforeRestart(t, a, false)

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

		if launch, err := a.LeaseLaunch(t.Context(), id); err != nil || launch.ProvedHolder != "second" ||
			launch.ProvedCustodyHash != "" {
			t.Errorf("claimant first %v: the ledger keeps %+v (%v), want the hashless move left as it was",
				claimantFirst, launch, err)
		}
	}
}

// A FENCE IS RESTORED WITH THE LEDGER'S HASH WHERE THE CLAIMANT'S REGISTRATION IS NOT KEPT (#2345): its
// plain claim on a restarted plane restores it under the hash the move recorded.
func TestAFenceIsRestoredWithTheLedgersHashAlone(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	id := provedBeforeRestart(t, a, false)

	if wrote, err := a.RecordProvedHolder(t.Context(), id, alloc.ProvedHolding{Holder: "second"},
		alloc.ProvedHolding{Holder: "second", CustodyHash: hashOf(claimSecret)}); err != nil || !wrote {
		t.Fatalf("record the move's hash: %v %v", wrote, err)
	}

	if kept, err := a.CustodyHashOf(t.Context(), "n1", "second"); err != nil || kept != "" {
		t.Fatalf("the claimant's registration keeps %q (%v), want none, or this proves nothing", kept, err)
	}

	plane, after := planeOver(t, a)
	if held := claimAs(t, after, "second", nil, []string{id}); !slices.Equal(held, []string{id}) {
		t.Fatalf("the claimant's plain claim held %v, want the lease", held)
	}

	registerHashed(t, after, "current", currentSecret)
	wantFenced(t, a, after, plane, id, "after the restart")

	// AND A KNOWN HASH IS NEVER WRITTEN OVER WITH NONE: the claimant's proved claim, whose registration's
	// hash is not kept, leaves the ledger's.
	if held := claimAs(t, after, "second", nil, []string{id}, firstSecret); !slices.Equal(held, []string{id}) {
		t.Fatalf("the claimant's proved claim held %v, want the lease", held)
	}

	if launch, err := a.LeaseLaunch(t.Context(), id); err != nil || launch.ProvedHolder != "second" ||
		launch.ProvedCustodyHash != hashOf(claimSecret) {
		t.Errorf("after the claimant's proved claim the ledger keeps %+v (%v), want its hash still", launch, err)
	}
}

// recordFailing is a's store whose next fail records of a proved holder fail, which counts the records
// written, and whose proved leases' read fails while unreadable is set.
type recordFailing struct {
	*alloc.Allocator

	fail       atomic.Int32
	written    atomic.Int32
	unreadable atomic.Bool
	// hashUnread fails every read of a process's registered custody hash.
	hashUnread atomic.Bool
	// hideProved answers that the node has no proved leases.
	hideProved atomic.Bool
	// afterRead, when set, runs after each read of a lease's launch and of a node's proved leases.
	afterRead func()
	// hashUnkept refuses every write of a process's registered custody hash.
	hashUnkept atomic.Bool
}

func (s *recordFailing) RecordCustodyHash(ctx context.Context, node, incarnation, custodyHash string) error {
	if s.hashUnkept.Load() {
		return errors.New("the ledger refused the write")
	}

	return s.Allocator.RecordCustodyHash(ctx, node, incarnation, custodyHash)
}

func (s *recordFailing) LeaseLaunch(ctx context.Context, leaseID string) (alloc.LeaseLaunch, error) {
	launch, err := s.Allocator.LeaseLaunch(ctx, leaseID)
	if s.afterRead != nil {
		s.afterRead()
	}

	return launch, err
}

func (s *recordFailing) CustodyHashOf(ctx context.Context, node, incarnation string) (string, error) {
	if s.hashUnread.Load() {
		return "", errors.New("the ledger did not answer")
	}

	return s.Allocator.CustodyHashOf(ctx, node, incarnation)
}

func (s *recordFailing) RecordProvedHolder(ctx context.Context, leaseID string,
	read, now alloc.ProvedHolding,
) (bool, error) {
	if s.fail.Load() > 0 && s.fail.Add(-1) >= 0 {
		return false, errors.New("the ledger refused the write")
	}

	wrote, err := s.Allocator.RecordProvedHolder(ctx, leaseID, read, now)
	if wrote {
		s.written.Add(1)
	}

	return wrote, err
}

func (s *recordFailing) ProvedLeases(ctx context.Context, node string) ([]alloc.ProvedLease, error) {
	if s.unreadable.Load() {
		return nil, errors.New("the ledger did not answer")
	}

	if s.hideProved.Load() {
		return nil, nil
	}

	leases, err := s.Allocator.ProvedLeases(ctx, node)
	if s.afterRead != nil {
		s.afterRead()
	}

	return leases, err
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

// A PROVED MOVE WHOSE RECORD FAILED IS RECORDED BY ITS CLAIMANT'S NEXT CLAIM, AND A RECORD THAT MATCHES
// IS NOT WRITTEN AGAIN (#2345): the fence then survives a restart, though the write at the move was
// refused, and a claim every few seconds rewrites nothing, its proved_at included.
func TestAProvedMoveWhoseRecordFailedIsRecordedByTheNextClaim(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	store := &recordFailing{Allocator: a}

	before, srv := planeOverStore(t, store)
	registerHashed(t, srv, "first", firstSecret)
	id := deliveredOn(t, a, before)
	registerHashed(t, srv, "second", claimSecret)
	registerHashed(t, srv, "current", currentSecret)
	advanceTo(t, a, id, alloc.PhaseCustody)

	store.fail.Store(1)

	if held := claimAs(t, srv, "second", nil, []string{id}, firstSecret); !slices.Equal(held, []string{id}) {
		t.Fatalf("the proved claim held %v, want the lease", held)
	}

	if launch, err := a.LeaseLaunch(t.Context(), id); err != nil || launch.ProvedHolder != "" {
		t.Fatalf("the refused write left %+v (%v), want nothing recorded, or this proves nothing", launch, err)
	}

	if held := claimAs(t, srv, "second", nil, []string{id}); !slices.Equal(held, []string{id}) {
		t.Fatalf("the claimant's next plain claim held %v, want the lease", held)
	}

	launch, err := a.LeaseLaunch(t.Context(), id)
	if err != nil || launch.ProvedHolder != "second" || launch.ProvedCustodyHash != hashOf(claimSecret) {
		t.Fatalf("after the next claim the ledger keeps %+v (%v), want the claimant and its hash", launch, err)
	}

	written := store.written.Load()

	if held := claimAs(t, srv, "second", nil, []string{id}); !slices.Equal(held, []string{id}) {
		t.Fatalf("the claimant's third claim held %v, want the lease", held)
	}

	if store.written.Load() != written {
		t.Errorf("a claim the ledger's record already matched wrote it %d more times", store.written.Load()-written)
	}

	plane, after := planeOver(t, a)
	registerHashed(t, after, "current", currentSecret)
	wantFenced(t, a, after, plane, id, "after the restart")
}

// A REGISTRATION THAT CANNOT READ WHAT A PROVED CLAIM MOVED IS REFUSED BEFORE IT IS TAKEN (#2345):
// could-not-tell is never "nothing moved", which would let the registrant adopt a lease fenced to another
// process.
func TestARegistrationThatCannotReadProvedLeasesIsRefused(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	id := provedBeforeRestart(t, a, true)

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

	plane.mu.Lock()
	registered := plane.nodes["n1"]
	plane.mu.Unlock()

	if registered != nil {
		t.Errorf("the refused registration made %q the node's process", registered.incarnation)
	}

	if owner, ok := ownerOf(plane, id); ok {
		t.Errorf("the refused registration left %+v holding the lease", owner)
	}
}

// THE FIRST CLAIM ON A RESTARTED PLANE NEVER TAKES A FENCED LEASE (#2345): the ledger's proved holder is
// the plane's record for every claimant, so another process's plain claim, and its proved claim on the
// launch's secret, hold nothing, before any registration and before the claimant speaks; the lease stays
// its claimant's, on the plane and in the ledger.
func TestTheFirstClaimOnARestartedPlaneNeverTakesAFencedLease(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	id := provedBeforeRestart(t, a, true)

	plane, after := planeOver(t, a)

	// THE PROVED CLAIM FIRST, so nothing the plain claim restored is what refuses it.
	if held := claimAs(t, after, "third", nil, []string{id}, firstSecret); len(held) != 0 {
		t.Errorf("another process's proved claim on the launch's secret held %v, want nothing", held)
	}

	if held := claimAs(t, after, "third", nil, []string{id}); len(held) != 0 {
		t.Errorf("another process's plain claim held %v, want nothing", held)
	}

	if owner, ok := ownerOf(plane, id); !ok || owner.incarnation != "second" || !owner.proved {
		t.Errorf("the lease is held by %+v (%v), want its claimant's proved record", owner, ok)
	}

	if launch, err := a.LeaseLaunch(t.Context(), id); err != nil || launch.ProvedHolder != "second" ||
		launch.ProvedCustodyHash != hashOf(claimSecret) {
		t.Errorf("the ledger keeps %+v (%v), want the claimant still", launch, err)
	}

	registerHashed(t, after, "current", currentSecret)
	wantFenced(t, a, after, plane, id, "after the other process's claims")
}

// A PROCESS MAY NOT REGISTER WITH ANOTHER HASH THAN THE ONE ITS NAME WAS FIRST REGISTERED WITH (#2345):
// the ledger proves the registrant is not that process, and its hash is what a lease fenced to that
// process is lifted by. The same hash, or none, registers.
func TestAProcessMayNotRegisterWithAnotherHash(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	id := provedBeforeRestart(t, a, true)

	plane, after := planeOver(t, a)

	status, body := wirePost(t, after, "/v1/register", "second",
		map[string]string{nodeapi.HeaderCustodyHash: hashOf(madeUpSecret)}, nodeapi.RegisterRequest{
			Version: nodeapi.Version, Node: "n1", Provider: config.ProviderDocker,
			Deployment: deployment, Incarnation: "second", VCPU: 8, Memory: 32 * config.GiB,
		})
	if status != http.StatusForbidden || !strings.Contains(string(body), "registered before with another custody hash") {
		t.Fatalf("a registration under the claimant's name with another hash answered %d: %s, want 403 saying so",
			status, body)
	}

	plane.mu.Lock()
	registered := plane.nodes["n1"]
	plane.mu.Unlock()

	if registered != nil {
		t.Errorf("the refused registration made %q the node's process", registered.incarnation)
	}

	if kept, err := a.CustodyHashOf(t.Context(), "n1", "second"); err != nil || kept != hashOf(claimSecret) {
		t.Errorf("the claimant's registered hash reads %q (%v), want its own", kept, err)
	}

	registerHashed(t, after, "current", currentSecret)
	registerHashed(t, after, "current", currentSecret)
	wantFenced(t, a, after, plane, id, "after the refused registration")

	// NONE REGISTERS.
	registerHashed(t, after, "second", nil)

	// AND A HASH THAT CANNOT BE READ REFUSES, as could-not-tell.
	store := &recordFailing{Allocator: a}
	store.hashUnread.Store(true)

	_, unread := planeOverStore(t, store)

	status, body = wirePost(t, unread, "/v1/register", "current",
		map[string]string{nodeapi.HeaderCustodyHash: hashOf(currentSecret)}, nodeapi.RegisterRequest{
			Version: nodeapi.Version, Node: "n1", Provider: config.ProviderDocker,
			Deployment: deployment, Incarnation: "current", VCPU: 8, Memory: 32 * config.GiB,
		})
	if status != http.StatusServiceUnavailable || !strings.Contains(string(body), "could not read the custody hash") {
		t.Errorf("a registration whose kept hash could not be read answered %d: %s, want 503 saying so", status, body)
	}
}

// A CLAIM WHOSE CLAIMANT'S HASH CANNOT BE READ IS REFUSED (#2345): could-not-tell, never a move recorded
// without the hash its fence is lifted by.
func TestAClaimWhoseClaimantsHashCannotBeReadIsRefused(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	store := &recordFailing{Allocator: a}

	before, srv := planeOverStore(t, store)
	registerHashed(t, srv, "first", firstSecret)
	id := deliveredOn(t, a, before)
	registerHashed(t, srv, "second", claimSecret)
	registerHashed(t, srv, "current", currentSecret)
	advanceTo(t, a, id, alloc.PhaseCustody)

	store.hashUnread.Store(true)

	status, body := wirePost(t, srv, "/v1/nodes/n1/custody", "second", nil, nodeapi.ClaimCustodyRequest{
		LeaseIDs: []string{id}, Predecessors: []string{hex.EncodeToString(firstSecret)}, ProvedOnly: true,
	})
	if status != http.StatusServiceUnavailable ||
		!strings.Contains(string(body), "the ledger did not answer for the claiming process's custody hash") {
		t.Fatalf("a claim whose claimant's hash could not be read answered %d: %s, want 503 saying so", status, body)
	}

	if owner, ok := ownerOf(before, id); !ok || owner.incarnation != "first" {
		t.Errorf("the refused claim left the lease held by %+v (%v), want the first process's delivery", owner, ok)
	}

	if launch, err := a.LeaseLaunch(t.Context(), id); err != nil || launch.ProvedHolder != "" {
		t.Errorf("the refused claim left %+v (%v), want nothing recorded", launch, err)
	}
}

// A RECORD THIS PLANE MADE IS NOT REPLACED BY THE LEDGER'S (#2345): the plane holds the lease as the
// claimant's proved move, the ledger names another, and the current process's registration leaves the
// plane's record alone.
func TestARecordThisPlaneMadeIsNotReplaced(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	id := provedBeforeRestart(t, a, true)

	plane, after := planeOver(t, a)
	if held := claimAs(t, after, "second", nil, []string{id}); !slices.Equal(held, []string{id}) {
		t.Fatalf("the claimant's plain claim held %v, want the lease", held)
	}

	if wrote, err := a.RecordProvedHolder(t.Context(), id,
		alloc.ProvedHolding{Holder: "second", CustodyHash: hashOf(claimSecret)},
		alloc.ProvedHolding{Holder: "fourth", CustodyHash: hashOf(madeUpSecret)}); err != nil || !wrote {
		t.Fatalf("name another holder in the ledger: %v %v", wrote, err)
	}

	registerHashed(t, after, "current", currentSecret)
	wantFenced(t, a, after, plane, id, "after the ledger named another")

	// NOR A PROVED RECORD WITH NO REQUEST, which is no guess.
	plane.mu.Lock()
	plane.owners[id] = leaseOwner{node: "n1", incarnation: "second", proved: true,
		custodyHash: sha256.Sum256(claimSecret)}
	plane.mu.Unlock()

	if held := claimAs(t, after, "third", nil, []string{id}); len(held) != 0 {
		t.Errorf("another process's plain claim held %v, want nothing", held)
	}

	if owner, ok := ownerOf(plane, id); !ok || owner.incarnation != "second" || !owner.proved {
		t.Errorf("a proved record with no request was replaced by %+v (%v)", owner, ok)
	}

	// NOR A RECORD WITH A REQUEST, a delivery or a claim this plane took, proved or not.
	plane.mu.Lock()
	plane.owners[id] = leaseOwner{node: "n1", incarnation: "fifth", requestID: 42}
	plane.mu.Unlock()

	claimAs(t, after, "third", nil, []string{id})

	if owner, ok := ownerOf(plane, id); !ok || owner.incarnation != "fifth" || owner.proved {
		t.Errorf("a record with a request was replaced by %+v (%v)", owner, ok)
	}
}

// A PROCESS KEEPS THE FIRST HASH IT REGISTERED WITH, ON THE PLANE AS IN THE LEDGER (#2345): where the
// ledger could not keep it, a registration under its name saying another is refused by the hash the plane
// heard first, and the process's own next registration keeps that hash in the ledger.
func TestAProcessKeepsTheFirstHashItRegisteredWith(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	store := &recordFailing{Allocator: a}
	store.hashUnkept.Store(true)

	plane, srv := planeOverStore(t, store)
	registerHashed(t, srv, "current", currentSecret)

	if kept, err := a.CustodyHashOf(t.Context(), "n1", "current"); err != nil || kept != "" {
		t.Fatalf("the ledger keeps %q (%v), want nothing, or this proves nothing", kept, err)
	}

	store.hashUnkept.Store(false)

	status, body := wirePost(t, srv, "/v1/register", "current",
		map[string]string{nodeapi.HeaderCustodyHash: hashOf(madeUpSecret)}, nodeapi.RegisterRequest{
			Version: nodeapi.Version, Node: "n1", Provider: config.ProviderDocker,
			Deployment: deployment, Incarnation: "current", VCPU: 8, Memory: 32 * config.GiB,
		})
	if status != http.StatusForbidden {
		t.Fatalf("a registration under the process's name with another hash answered %d: %s, want 403", status, body)
	}

	if kept, err := a.CustodyHashOf(t.Context(), "n1", "current"); err != nil || kept != "" {
		t.Errorf("the refused registration left the ledger keeping %q (%v), want nothing", kept, err)
	}

	registerHashed(t, srv, "current", currentSecret)

	if kept, err := a.CustodyHashOf(t.Context(), "n1", "current"); err != nil || kept != hashOf(currentSecret) {
		t.Errorf("after the process's own registration the ledger keeps %q (%v), want its hash", kept, err)
	}

	if heard := plane.HeardCustodyHash("n1", "current"); heard != hashOf(currentSecret) {
		t.Errorf("the plane holds the process's hash as %q, want the first it registered with", heard)
	}
}

// A FENCE RESTORED FOR A LEASE THAT ENDED WHILE IT WAS IN HAND IS FORGOTTEN (#2345): the lease is
// released between the read of its fence and the record the restore writes, at a claim and at a
// registration, and the plane keeps no record of it after either.
func TestAFenceRestoredForALeaseThatEndedIsForgotten(t *testing.T) {
	t.Parallel()

	for _, at := range []string{"a claim", "a registration"} {
		a := openLedger(t)
		id := provedBeforeRestart(t, a, true)

		store := &recordFailing{Allocator: a}

		var once atomic.Bool

		store.afterRead = func() {
			if !once.CompareAndSwap(false, true) {
				return
			}

			lease, err := a.Lease(t.Context(), id)
			if err != nil {
				t.Errorf("%s: read the lease to end it: %v", at, err)

				return
			}

			if err := a.Release(t.Context(), id, lease.Epoch, alloc.PhaseFailed); err != nil {
				t.Errorf("%s: end the lease: %v", at, err)
			}
		}

		plane, after := planeOverStore(t, store)

		if at == "a claim" {
			if held := claimAs(t, after, "third", nil, []string{id}); len(held) != 0 {
				t.Errorf("%s: the claim held %v, want nothing", at, held)
			}
		} else {
			registerHashed(t, after, "current", currentSecret)
		}

		if !once.Load() {
			t.Fatalf("%s: the lease was never ended, or this proves nothing", at)
		}

		if owner, ok := ownerOf(plane, id); ok {
			t.Errorf("%s: the plane keeps %+v for a lease that ended", at, owner)
		}
	}
}

// A FENCE IS RESTORED OVER A GUESS (#2345): where the current process adopted a fenced lease its
// registration restored nothing for, the claimant's claim puts the fence back over that adoption.
func TestAFenceIsRestoredOverAGuess(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	id := provedBeforeRestart(t, a, true)

	store := &recordFailing{Allocator: a}
	store.hideProved.Store(true)

	plane, after := planeOverStore(t, store)
	registerHashed(t, after, "current", currentSecret)

	if owner, ok := ownerOf(plane, id); !ok || owner.incarnation != "current" || owner.requestID != 0 {
		t.Fatalf("the registration that read no fences holds the lease by %+v (%v), want the current process's "+
			"adoption, or this proves nothing", owner, ok)
	}

	if held := claimAs(t, after, "second", nil, []string{id}); !slices.Equal(held, []string{id}) {
		t.Fatalf("the claimant's plain claim held %v, want the lease", held)
	}

	wantFenced(t, a, after, plane, id, "after the claimant's claim")
}

// A LEASE A WITHDRAWN CLAIMANT LEFT TO THE REGISTRANT IS THE REGISTRANT'S PROVED HOLDING, ON THE PLANE AND
// IN THE LEDGER (#2345): its next restart fences it to nobody gone. A proved claimant is superseded, and
// a superseded process's withdrawal is refused, so the plane's withdrawn mark is set here as the plane
// sets it.
func TestALeaseAWithdrawnClaimantLeftIsRecordedAsTheRegistrants(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	id := provedBeforeRestart(t, a, true)

	plane, after := planeOver(t, a)
	registerHashed(t, after, "current", currentSecret)
	wantFenced(t, a, after, plane, id, "after the restart")

	plane.mu.Lock()
	plane.withdrawn = map[string]map[string]bool{"n1": {"second": true}}
	plane.mu.Unlock()

	registerListing(t, after, "current", currentSecret, id)

	if owner, ok := ownerOf(plane, id); !ok || owner.incarnation != "current" || !owner.proved ||
		owner.custodyHash != sha256.Sum256(currentSecret) {
		t.Fatalf("the withdrawn claimant's lease is held by %+v (%v), want the registrant's proved record", owner, ok)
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

// A PROVED LEASE OF A QUARANTINE IS RESTORED (#2345): the registration reads the node's proved leases,
// quarantined ones included.
func TestAQuarantinedProvedLeaseIsRestored(t *testing.T) {
	t.Parallel()

	clock := newTestClock()
	a := openLedgerOn(t, clock)
	id := provedBeforeRestart(t, a, true)
	reaped(t, a, clock, id)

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

// A PROVED HOLDER IS MOVED ONLY ON ITS OWN SECRET, NEVER ITS LAUNCH'S, WHATEVER REQUEST ITS RECORD CARRIES
// (#2347): a proved record with no request is no adoption.
func TestAProvedHolderIsNeverMovedOnItsLaunch(t *testing.T) {
	t.Parallel()

	launch := &LedgerLaunch{Incarnation: "first", CustodyHash: sha256.Sum256(firstSecret), Current: "current"}
	claim := CustodyClaim{LeaseID: "l1", Launch: launch}
	proofs := [][sha256.Size]byte{sha256.Sum256(firstSecret)}
	current := &node{name: "n1", incarnation: "current"}

	for _, tc := range []struct {
		name  string
		owner leaseOwner
		want  bool
	}{
		{name: "an adoption", owner: leaseOwner{node: "n1", incarnation: "current"}, want: true},
		{name: "a proved holder with no request", owner: leaseOwner{node: "n1", incarnation: "second", proved: true}},
		{name: "a proved holder with a request", owner: leaseOwner{node: "n1", incarnation: "second", proved: true,
			requestID: 42}},
	} {
		if got := provedByLaunch(claim, tc.owner, true, "n1", "third", current, proofs); got != tc.want {
			t.Errorf("%s: provedByLaunch = %v, want %v", tc.name, got, tc.want)
		}
	}
}
