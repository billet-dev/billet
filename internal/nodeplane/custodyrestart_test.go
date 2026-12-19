package nodeplane

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// planeOver is a plane over a's ledger, served over the wire: a controller, which a test may build
// again over the same ledger to restart it.
func planeOver(t *testing.T, a *alloc.Allocator) (*Plane, *httptest.Server) {
	t.Helper()

	log := slog.New(slog.DiscardHandler)
	p := New(log, deployment, time.Minute, WithRegistrar(a), WithTierCatalog([]config.Tier{testTier()}))

	srv := httptest.NewServer(Handler(log, p, a, nil))
	t.Cleanup(srv.Close)

	return p, srv
}

// wirePost sends body to path as incarnation, with header beside it, answering the status and body.
func wirePost(t *testing.T, srv *httptest.Server, path, incarnation string, header map[string]string, body any) (int, []byte) {
	t.Helper()

	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("request: %v", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(nodeapi.HeaderIncarnation, incarnation)

	for k, v := range header {
		req.Header.Set(k, v)
	}

	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("post %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	var out bytes.Buffer
	if _, err := out.ReadFrom(resp.Body); err != nil {
		t.Fatalf("read %s's answer: %v", path, err)
	}

	return resp.StatusCode, out.Bytes()
}

// registerHashed registers node as incarnation over srv, saying secret's hash where it is not nil.
func registerHashed(t *testing.T, srv *httptest.Server, node, incarnation string, secret []byte) {
	t.Helper()

	header := map[string]string{}
	if secret != nil {
		sum := sha256.Sum256(secret)
		header[nodeapi.HeaderCustodyHash] = hex.EncodeToString(sum[:])
	}

	status, body := wirePost(t, srv, "/v1/register", incarnation, header, nodeapi.RegisterRequest{
		Version: nodeapi.Version, Node: node, Provider: config.ProviderDocker,
		Deployment: deployment, Incarnation: incarnation, VCPU: 8, Memory: 32 * config.GiB,
	})
	if status != http.StatusOK {
		t.Fatalf("register %s as %s answered %d: %s", node, incarnation, status, body)
	}
}

// launchedOn reserves a lease, binds it to node, whose current process the ledger then records as
// its launch, and runs it to busy, so a registration on a new plane adopts it.
func launchedOn(t *testing.T, a *alloc.Allocator, node string) string {
	t.Helper()

	lease, err := a.Reserve(t.Context(), testTier().Label)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}

	if err := a.Bind(t.Context(), lease.ID, lease.Epoch, node); err != nil {
		t.Fatalf("bind: %v", err)
	}

	// ASSIGNED A REQUEST, as GitHub's job assigns one, which a claim carries into its record.
	if err := a.Assign(t.Context(), lease.ID, lease.Epoch, 1, 42); err != nil {
		t.Fatalf("assign: %v", err)
	}

	advanceTo(t, a, lease.ID, alloc.PhaseLaunching, alloc.PhaseOnline, alloc.PhaseBusy)

	return lease.ID
}

// advanceTo moves a lease through phases, each at its epoch then.
func advanceTo(t *testing.T, a *alloc.Allocator, id string, phases ...alloc.Phase) {
	t.Helper()

	for _, phase := range phases {
		lease, err := a.Lease(t.Context(), id)
		if err != nil {
			t.Fatalf("read lease %s before %s: %v", id, phase, err)
		}

		if err := a.Advance(t.Context(), id, lease.Epoch, phase); err != nil {
			t.Fatalf("advance %s to %s: %v", id, phase, err)
		}
	}
}

// claimProved makes a proved claim of leases over srv as incarnation, presenting secrets.
func claimProved(t *testing.T, srv *httptest.Server, incarnation string, leases []string, secrets ...[]byte) []string {
	t.Helper()

	presented := make([]string, 0, len(secrets))
	for _, s := range secrets {
		presented = append(presented, hex.EncodeToString(s))
	}

	status, body := wirePost(t, srv, "/v1/nodes/n1/custody", incarnation, nil, nodeapi.ClaimCustodyRequest{
		LeaseIDs: leases, Predecessors: presented, ProvedOnly: true,
	})
	if status != http.StatusOK {
		t.Fatalf("the proved claim answered %d: %s", status, body)
	}

	var res nodeapi.ClaimCustodyResponse
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("decode the claim's answer: %v", err)
	}

	return res.Held
}

// renew heartbeats lease id over srv as incarnation, answering the status and the error code.
func renew(t *testing.T, a *alloc.Allocator, srv *httptest.Server, incarnation, id string) (int, string) {
	t.Helper()

	lease, err := a.Lease(t.Context(), id)
	if err != nil {
		t.Fatalf("read lease %s: %v", id, err)
	}

	status, body := wirePost(t, srv, fmt.Sprintf("/v1/nodes/n1/leases/%s/heartbeat", id), incarnation, nil,
		nodeapi.HeartbeatRequest{Epoch: lease.Epoch})

	var res nodeapi.ErrorResponse
	if status != http.StatusNoContent {
		if err := json.Unmarshal(body, &res); err != nil {
			t.Fatalf("decode the heartbeat's refusal %d: %v (%s)", status, err, body)
		}
	}

	return status, res.Code
}

// openLedger is a throwaway ledger's allocator, on the wall clock.
func openLedger(t *testing.T) *alloc.Allocator {
	t.Helper()

	return openLedgerOn(t, nil)
}

// leaseTTL is the lease TTL a ledger on a test clock reaps at.
const leaseTTL = 30 * time.Second

// openLedgerOn is a throwaway ledger's allocator on clock, or the wall clock where it is nil.
func openLedgerOn(t *testing.T, clock *testClock) *alloc.Allocator {
	t.Helper()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	opts := []alloc.Option{}
	if clock != nil {
		opts = append(opts, alloc.WithClock(clock.now), alloc.WithLeaseTTL(leaseTTL))
	}

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 64, MaxMemory: 256 * config.GiB}, []config.Tier{testTier()},
		opts...)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	return a
}

// reaped moves clock past a lease's TTL and runs the reaper, which quarantines id at a new epoch.
func reaped(t *testing.T, a *alloc.Allocator, clock *testClock, id string) {
	t.Helper()

	before, err := a.Lease(t.Context(), id)
	if err != nil {
		t.Fatalf("read lease %s: %v", id, err)
	}

	clock.nanos.Add(int64(2 * leaseTTL))

	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("reap: %v", err)
	}

	after, err := a.Lease(t.Context(), id)
	if err != nil {
		t.Fatalf("read lease %s after the reap: %v", id, err)
	}

	if after.Phase != alloc.PhaseQuarantine || after.Epoch <= before.Epoch {
		t.Fatalf("the reaper left lease %s %s at epoch %d (from %d), want it quarantined at a later epoch",
			id, after.Phase, after.Epoch, before.Epoch)
	}
}

// adoptedAfterRestart is n1's lease launched by process "first" (secret 1), held in custody when
// "current" (secret 2) took the name after "second", and adopted by "current" on a plane restarted
// over the same ledger, where "second" never registers.
func adoptedAfterRestart(t *testing.T, a *alloc.Allocator) (*Plane, *httptest.Server, string) {
	t.Helper()

	_, before := planeOver(t, a)
	registerHashed(t, before, "n1", "first", bytes.Repeat([]byte{1}, nodeapi.CustodySecretSize))
	id := launchedOn(t, a, "n1")
	registerHashed(t, before, "n1", "second", nil)
	registerHashed(t, before, "n1", "current", bytes.Repeat([]byte{2}, nodeapi.CustodySecretSize))
	advanceTo(t, a, id, alloc.PhaseCustody)

	plane, after := planeOver(t, a)
	registerHashed(t, after, "n1", "current", bytes.Repeat([]byte{2}, nodeapi.CustodySecretSize))

	return plane, after, id
}

// A PREDECESSOR'S RUNNING LEASE STAYS PROVABLE ACROSS A CONTROLLER RESTART, BY ITS LAUNCH (#2340).
// The first process of n1 registers with its custody hash and is given a lease, which runs; later
// processes take the name, and the lease goes into custody, which rewrites its holder to the current
// one. The controller restarts and the current process registers first, adopting the lease as a
// guess; the claimant, a process superseded before the restart, never registers again. Its proved
// claim holds the lease only on the first process's secret, the one its launch recorded: not another,
// and not the current process's, whose name the rewritten holder carries. Once it holds it, it alone
// renews it, and the adopter is told the lease is held elsewhere.
func TestAPredecessorsLeaseIsProvableAcrossAControllerRestart(t *testing.T) {
	t.Parallel()

	clock := newTestClock()
	a := openLedgerOn(t, clock)

	first := bytes.Repeat([]byte{1}, nodeapi.CustodySecretSize)
	current := bytes.Repeat([]byte{2}, nodeapi.CustodySecretSize)
	other := bytes.Repeat([]byte{3}, nodeapi.CustodySecretSize)

	_, before := planeOver(t, a)
	registerHashed(t, before, "n1", "first", first)
	predecessors := launchedOn(t, a, "n1")
	registerHashed(t, before, "n1", "second", nil)
	registerHashed(t, before, "n1", "current", current)
	advanceTo(t, a, predecessors, alloc.PhaseCustody)

	lease, err := a.Lease(t.Context(), predecessors)
	if err != nil {
		t.Fatalf("read the predecessor's lease: %v", err)
	}

	if lease.HolderIncarnation != "current" {
		t.Fatalf("custody left the lease's holder %q; the test needs it rewritten to the current process",
			lease.HolderIncarnation)
	}

	// THE CONTROLLER RESTARTS: a new plane over the same ledger, remembering nothing, and the current
	// process registers on it first, adopting what the ledger says runs on n1.
	plane, after := planeOver(t, a)
	registerHashed(t, after, "n1", "current", current)

	if owner, ok := ownerOf(plane, predecessors); !ok || owner.incarnation != "current" || owner.requestID != 0 {
		t.Fatalf("the restarted plane holds the lease by %+v (%v), want the current process's adoption, "+
			"which is what the claim must override", owner, ok)
	}

	if status, code := renew(t, a, after, "current", predecessors); status != http.StatusNoContent {
		t.Fatalf("the adopter's renewal before any claim answered %d %s, want it admitted", status, code)
	}

	if held := claimProved(t, after, "second", []string{predecessors}, other); len(held) != 0 {
		t.Fatalf("a proved claim on another secret held %v", held)
	}

	if held := claimProved(t, after, "second", []string{predecessors}, current); len(held) != 0 {
		t.Fatalf("a proved claim on the current process's secret, the rewritten holder's, held %v", held)
	}

	if held := claimProved(t, after, "second", []string{predecessors}, first); !slices.Equal(held, []string{predecessors}) {
		t.Fatalf("after the restart, a proved claim on the launching process's secret held %v, want its lease", held)
	}

	if status, code := renew(t, a, after, "second", predecessors); status != http.StatusNoContent {
		t.Fatalf("the claimant's renewal answered %d %s, want it admitted", status, code)
	}

	if owner, ok := ownerOf(plane, predecessors); !ok || owner.incarnation != "second" || !owner.proved {
		t.Fatalf("after the claim the lease is held by %+v (%v), want the claimant's proved record", owner, ok)
	}

	if status, code := renew(t, a, after, "current", predecessors); status != http.StatusConflict ||
		code != nodeapi.CodeHeldElsewhere {
		t.Fatalf("the adopter's renewal after the claim answered %d %q, want %d %q", status, code,
			http.StatusConflict, nodeapi.CodeHeldElsewhere)
	}

	// THE FENCE IS THE CURRENT PROCESS'S ALONE: any other process of the node is refused as it always
	// was, superseded.
	if status, code := renew(t, a, after, "first", predecessors); status != http.StatusConflict ||
		code != nodeapi.CodeSuperseded {
		t.Fatalf("another superseded process's renewal answered %d %q, want %d %q", status, code,
			http.StatusConflict, nodeapi.CodeSuperseded)
	}

	// THE CURRENT PROCESS MAY STILL READ IT, as its recovery reads every lease its host runs.
	if status, body := wireGet(t, after, "/v1/nodes/n1/leases/"+predecessors, "current"); status != http.StatusOK {
		t.Fatalf("the current process's read of the lease answered %d: %s", status, body)
	}

	// A LEASE PAST ITS EXPIRY THAT THE REAPER HAS NOT QUARANTINED IS NOT LISTED YET: a forced release
	// is refused while it is in custody, and the reaper is about to quarantine it.
	clock.nanos.Add(int64(2 * leaseTTL))

	if fenced, err := a.FencedUnrenewed(t.Context()); err != nil || len(fenced) != 0 {
		t.Fatalf("before the reap, the leases fenced and unrenewed are %+v (%v), want none", fenced, err)
	}

	// A QUARANTINE ITS CLAIMANT RENEWS IS NO WAY OUT: a live claimant that missed one renewal adopts the
	// quarantined lease at its new epoch, as its fenced renewal does, and keeps it.
	reaped(t, a, clock, predecessors)

	if status, code := renew(t, a, after, "second", predecessors); status != http.StatusNoContent {
		t.Fatalf("the live claimant's renewal at the quarantine's epoch answered %d %q, want it admitted",
			status, code)
	}

	if status, code := renew(t, a, after, "current", predecessors); status != http.StatusConflict ||
		code != nodeapi.CodeHeldElsewhere {
		t.Fatalf("the current process's renewal of a lease its live claimant renewed past the reap answered "+
			"%d %q, want %d %q", status, code, http.StatusConflict, nodeapi.CodeHeldElsewhere)
	}

	// AND NO TIME HANDS IT BACK: once its claimant stops renewing it, the current process is still
	// refused, and the lease is listed for an operator, naming its claimant, until something renews it.
	if fenced, err := a.FencedUnrenewed(t.Context()); err != nil || len(fenced) != 0 {
		t.Fatalf("while its claimant renews it, the leases fenced and unrenewed are %+v (%v), want none", fenced, err)
	}

	clock.nanos.Add(int64(2 * leaseTTL))

	if status, code := renew(t, a, after, "current", predecessors); status != http.StatusConflict ||
		code != nodeapi.CodeHeldElsewhere {
		t.Fatalf("the current process's renewal once its claimant stopped answered %d %q, want %d %q", status,
			code, http.StatusConflict, nodeapi.CodeHeldElsewhere)
	}

	fenced, err := a.FencedUnrenewed(t.Context())
	if err != nil || len(fenced) != 1 || fenced[0].ID != predecessors || fenced[0].Holder != "second" ||
		fenced[0].Node != "n1" || fenced[0].ProvedAt == "" {
		t.Fatalf("once its claimant stopped, the leases fenced and unrenewed are %+v (%v), want the lease, "+
			"naming its claimant", fenced, err)
	}

	if owner, ok := ownerOf(plane, predecessors); !ok || owner.incarnation != "second" || !owner.proved {
		t.Fatalf("once its claimant stopped, the lease is held by %+v (%v), want the claimant's proved record still",
			owner, ok)
	}

	if status, code := renew(t, a, after, "second", predecessors); status != http.StatusNoContent {
		t.Fatalf("the claimant's renewal after a pause answered %d %q, want it admitted", status, code)
	}

	if fenced, err := a.FencedUnrenewed(t.Context()); err != nil || len(fenced) != 0 {
		t.Fatalf("once renewed again, the leases fenced and unrenewed are %+v (%v), want none", fenced, err)
	}
}

// A LEASE QUARANTINED BEFORE ITS PROVED CLAIM STAYS THE CLAIMANT'S (#2340): the controller was down
// longer than a lease's TTL, so the reaper quarantined it before the claim. The quarantine is no way
// out for the current process.
func TestALeaseQuarantinedBeforeItsProvedClaimStaysTheClaimants(t *testing.T) {
	t.Parallel()

	clock := newTestClock()
	a := openLedgerOn(t, clock)

	_, after, id := adoptedAfterRestart(t, a)
	reaped(t, a, clock, id)

	first := bytes.Repeat([]byte{1}, nodeapi.CustodySecretSize)
	if held := claimProved(t, after, "second", []string{id}, first); !slices.Equal(held, []string{id}) {
		t.Fatalf("a proved claim of the quarantined lease held %v, want it", held)
	}

	if status, code := renew(t, a, after, "second", id); status != http.StatusNoContent {
		t.Fatalf("the claimant's first renewal answered %d %q, want it admitted", status, code)
	}

	if status, code := renew(t, a, after, "current", id); status != http.StatusConflict ||
		code != nodeapi.CodeHeldElsewhere {
		t.Fatalf("the current process's renewal of a lease quarantined before the claim answered %d %q, "+
			"want %d %q", status, code, http.StatusConflict, nodeapi.CodeHeldElsewhere)
	}

	if status, code := renew(t, a, after, "second", id); status != http.StatusNoContent {
		t.Fatalf("the claimant's renewal answered %d %q, want it admitted", status, code)
	}
}

// wireGet reads path over srv as incarnation, answering the status and body.
func wireGet(t *testing.T, srv *httptest.Server, path, incarnation string) (int, []byte) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path, nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}

	req.Header.Set(nodeapi.HeaderIncarnation, incarnation)

	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("get %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	var out bytes.Buffer
	if _, err := out.ReadFrom(resp.Body); err != nil {
		t.Fatalf("read %s's answer: %v", path, err)
	}

	return resp.StatusCode, out.Bytes()
}

// THE CURRENT PROCESS'S LEASE NEVER MOVES ON ITS LAUNCH, EVEN BEFORE IT REGISTERS AGAIN (#2340). A
// lease launched by the node's current process is refused to a proved claim on that process's own
// secret, on a plane that knows the current process and on one restarted before anyone registered,
// where only the ledger says which process is current.
func TestTheCurrentProcesssLeaseNeverMovesOnItsLaunch(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	current := bytes.Repeat([]byte{2}, nodeapi.CustodySecretSize)

	_, before := planeOver(t, a)
	registerHashed(t, before, "n1", "second", nil)
	registerHashed(t, before, "n1", "current", current)
	currents := launchedOn(t, a, "n1")

	if held := claimProved(t, before, "second", []string{currents}, current); len(held) != 0 {
		t.Fatalf("a proved claim moved the current process's lease on a plane that knows it, held %v", held)
	}

	_, unregistered := planeOver(t, a)
	if held := claimProved(t, unregistered, "second", []string{currents}, current); len(held) != 0 {
		t.Fatalf("a proved claim moved the current process's lease before it registered again, held %v", held)
	}
}

// A LEASE'S LAUNCH IS WRITTEN AT ITS BINDING AND KEPT (#2340): the process the binding gave it to and
// that process's custody hash, unchanged by a later process's registration or by custody, which
// rewrites the holder.
func TestALeasesLaunchIsWrittenAtItsBindingAndKept(t *testing.T) {
	t.Parallel()

	a := openLedger(t)
	first := bytes.Repeat([]byte{1}, nodeapi.CustodySecretSize)
	sum := sha256.Sum256(first)

	_, srv := planeOver(t, a)
	registerHashed(t, srv, "n1", "first", first)
	id := launchedOn(t, a, "n1")
	registerHashed(t, srv, "n1", "later", bytes.Repeat([]byte{4}, nodeapi.CustodySecretSize))
	advanceTo(t, a, id, alloc.PhaseCustody)

	launch, err := a.LeaseLaunch(t.Context(), id)
	if err != nil {
		t.Fatalf("read the lease's launch: %v", err)
	}

	want := alloc.LeaseLaunch{Incarnation: "first", CustodyHash: hex.EncodeToString(sum[:]), Current: "later"}
	if launch != want {
		t.Fatalf("the lease's launch is %+v, want %+v", launch, want)
	}
}

// A DELIVERY IS NEVER OVERRIDDEN BY A LAUNCH (#2340): a lease this plane delivered to another process
// of the node, with its request, is not moved by a proved claim on the ledger's launch; one held by
// an adoption alone, by the launching process's own delivery, or by no record, is.
func TestALaunchOverridesAnAdoptionAndNeverADelivery(t *testing.T) {
	t.Parallel()

	secret := bytes.Repeat([]byte{1}, nodeapi.CustodySecretSize)
	sum := sha256.Sum256(secret)
	claim := CustodyClaim{LeaseID: "l", RequestID: 7, Launch: &LedgerLaunch{Incarnation: "first", CustodyHash: sum,
		Current: "current"}}
	proofs := [][sha256.Size]byte{sum}
	current := &node{incarnation: "current"}

	for _, tc := range []struct {
		name  string
		owner leaseOwner
		taken bool
		want  bool
	}{
		{"no record", leaseOwner{}, false, true},
		{"an adoption", leaseOwner{node: "n1", incarnation: "current"}, true, true},
		{"the launching process's own delivery", leaseOwner{node: "n1", incarnation: "first", requestID: 7}, true, true},
		{"a delivery to another process", leaseOwner{node: "n1", incarnation: "current", requestID: 7}, true, false},
		{"another node's record", leaseOwner{node: "n2", incarnation: "x"}, true, false},
	} {
		if got := provedByLaunch(claim, tc.owner, tc.taken, "n1", "second", current, proofs); got != tc.want {
			t.Errorf("%s: moved %v, want %v", tc.name, got, tc.want)
		}
	}

	// THE PLANE'S OWN WORD ON WHICH PROCESS IS CURRENT REFUSES TOO, where it knows a registration
	// the ledger's read, taken before the plane's lock, did not.
	if provedByLaunch(claim, leaseOwner{}, false, "n1", "second", &node{incarnation: "first"}, proofs) {
		t.Error("a lease launched by the process the plane holds current was moved")
	}
}

// A BROADCAST DESTROY'S ANSWERS NEVER FORGET A PROVED CLAIM'S RECORD (#2340): a claim that landed
// while the destroy was out moved the lease to its claimant, and the current process, told it is
// held elsewhere, answers truthfully that it has nothing, which says nothing of the claimant's
// compute. The record stays and the destroy is not confirmed; without one, it is.
func TestABroadcastDestroyNeverForgetsAProvedClaimsRecord(t *testing.T) {
	t.Parallel()

	p := testPlane(t)
	p.owners = map[string]leaseOwner{
		"proved":  {node: "n1", incarnation: "second", requestID: 7, proved: true},
		"adopted": {node: "n1", incarnation: "current", requestID: 8},
	}

	if p.forgetForRequestOn(7, map[string]uint64{"n1": 0}) {
		t.Error("a broadcast for a request a proved claim holds was confirmed")
	}

	if _, kept := p.owners["proved"]; !kept {
		t.Error("a broadcast's answers forgot a proved claim's record")
	}

	if !p.forgetForRequestOn(8, map[string]uint64{"n1": 0}) {
		t.Error("a broadcast for an adopted request was not confirmed")
	}

	if _, kept := p.owners["adopted"]; kept {
		t.Error("a broadcast's answers kept an adoption's record")
	}
}
