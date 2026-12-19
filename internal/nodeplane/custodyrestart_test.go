package nodeplane

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// launchedOn reserves a lease and binds it to node, whose current process the ledger then records
// as its holder.
func launchedOn(t *testing.T, a *alloc.Allocator, node string) string {
	t.Helper()

	lease, err := a.Reserve(t.Context(), testTier().Label)
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}

	if err := a.Bind(t.Context(), lease.ID, lease.Epoch, node); err != nil {
		t.Fatalf("bind: %v", err)
	}

	return lease.ID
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

// A PREDECESSOR'S LEASE STAYS PROVABLE ACROSS A CONTROLLER RESTART (#2340). The first process of n1
// registers with its custody hash and is given a lease; the controller restarts, so its memory of the
// owner and the hash is gone; a second process of the host registers, and a replacement takes the name.
// The second's proved claim, presenting the first's secret, holds the lease on the ledger's word: its
// holder and the hash kept for it. Another secret holds nothing, and a lease the replacement holds is
// never moved, even on the replacement's own secret.
func TestAPredecessorsLeaseIsProvableAcrossAControllerRestart(t *testing.T) {
	t.Parallel()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 64, MaxMemory: 256 * config.GiB}, []config.Tier{testTier()})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	first := bytes.Repeat([]byte{1}, nodeapi.CustodySecretSize)
	replacement := bytes.Repeat([]byte{2}, nodeapi.CustodySecretSize)
	other := bytes.Repeat([]byte{3}, nodeapi.CustodySecretSize)

	_, before := planeOver(t, a)
	registerHashed(t, before, "n1", "first", first)
	predecessors := launchedOn(t, a, "n1")

	// THE CONTROLLER RESTARTS: a new plane over the same ledger, remembering nothing.
	_, after := planeOver(t, a)
	registerHashed(t, after, "n1", "second", nil)
	registerHashed(t, after, "n1", "current", replacement)
	currents := launchedOn(t, a, "n1")

	if held := claimProved(t, after, "second", []string{predecessors}, other); len(held) != 0 {
		t.Fatalf("a proved claim on another secret held %v", held)
	}

	if held := claimProved(t, after, "second", []string{currents}, replacement); len(held) != 0 {
		t.Fatalf("a proved claim moved the current process's lease, held %v", held)
	}

	if held := claimProved(t, after, "second", []string{predecessors}, first); !slices.Equal(held, []string{predecessors}) {
		t.Fatalf("after the restart, a proved claim on the predecessor's secret held %v, want its lease", held)
	}
}

// A CUSTODY HASH NO CLAIM CAN NEED IS FORGOTTEN (#2340): a process that is neither its node's current
// one nor the holder of an open lease on it has its hash pruned at its node's next registration, and
// one that holds an open lease keeps it.
func TestACustodyHashNoClaimCanNeedIsForgotten(t *testing.T) {
	t.Parallel()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 64, MaxMemory: 256 * config.GiB}, []config.Tier{testTier()})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	_, srv := planeOver(t, a)

	registerHashed(t, srv, "n1", "holds", bytes.Repeat([]byte{1}, nodeapi.CustodySecretSize))
	launchedOn(t, a, "n1")
	registerHashed(t, srv, "n1", "idle", bytes.Repeat([]byte{2}, nodeapi.CustodySecretSize))
	registerHashed(t, srv, "n1", "now", bytes.Repeat([]byte{3}, nodeapi.CustodySecretSize))

	for _, tc := range []struct {
		incarnation string
		kept        bool
	}{
		{"holds", true}, {"idle", false}, {"now", true},
	} {
		if _, kept, err := a.NodeCustodyHash(t.Context(), "n1", tc.incarnation); err != nil || kept != tc.kept {
			t.Errorf("%s's custody hash kept %v (%v), want %v", tc.incarnation, kept, err, tc.kept)
		}
	}
}
