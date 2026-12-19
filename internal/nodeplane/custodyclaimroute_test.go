package nodeplane_test

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
)

// post sends body to path as the node process incarnation, with header set beside it, answering
// the status and the body.
func post(t *testing.T, srv *httptest.Server, path, incarnation string, header map[string]string, body any) (int, []byte) {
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

func registerOver(t *testing.T, srv *httptest.Server, incarnation, custodyHash string) {
	t.Helper()

	header := map[string]string{}
	if custodyHash != "" {
		header[nodeapi.HeaderCustodyHash] = custodyHash
	}

	status, body := post(t, srv, "/v1/register", incarnation, header, nodeapi.RegisterRequest{
		Version: nodeapi.Version, Node: "n1", Provider: config.ProviderDocker,
		Deployment: deployment, Incarnation: incarnation, VCPU: 8, Memory: 32 * config.GiB,
	})
	if status != http.StatusOK {
		t.Fatalf("register %s answered %d: %s", incarnation, status, body)
	}
}

// A PROVED CLAIM OVER THE WIRE MOVES A CRASHED PREDECESSOR'S LEASE AND NOTHING ELSE, AND THE ROUTE
// REFUSES A PROOF IT CANNOT READ (#2332): the first process registers its custody hash in its header
// and is given l1; a second process of its host, superseded by a replacement, presents the first's
// secret in a proved claim naming l1, the replacement's request-less adoption l2 and l3, which no
// one owns, and holds l1 alone. A secret that is not hex, one of the wrong length, more predecessors
// than one claim may name, and either field without the other are each refused before anything is
// judged.
func TestAProvedClaimOverTheWireMovesACrashedPredecessorsLease(t *testing.T) {
	t.Parallel()

	secret := make([]byte, nodeapi.CustodySecretSize)
	if _, err := rand.Read(secret); err != nil {
		t.Fatalf("rand: %v", err)
	}

	hash := sha256.Sum256(secret)
	lease := &alloc.Lease{
		ID: "l1", Tier: "billet-2vcpu", VCPU: 2, Memory: 8 * config.GiB, GuestOS: config.GuestLinux,
		Providers: []config.ProviderKind{config.ProviderDocker}, Epoch: 1, Node: "n1", RequestID: 7,
	}

	log := slog.New(slog.DiscardHandler)
	// WITH A CATALOGUE, without which the plane refuses the launch before it is dispatched.
	p := nodeplane.New(log, deployment, time.Minute, nodeplane.WithCommandTimeout(5*time.Second),
		nodeplane.WithTierCatalog([]config.Tier{{
			Label: "billet-2vcpu", Provider: config.ProviderDocker, GuestOS: config.GuestLinux,
			VCPU: 2, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64",
		}}))

	srv := httptest.NewServer(nodeplane.Handler(log, p, &fakeStore{lease: lease}, nil))
	t.Cleanup(srv.Close)

	registerOver(t, srv, "first", hex.EncodeToString(hash[:]))

	go func() {
		//nolint:errcheck // the launch's fate is not what this test is about
		_ = p.NewRunner().Launch(t.Context(), lease, dispatch.Job{RequestID: 7})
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

	registerOver(t, srv, "second", "")
	registerOver(t, srv, "current", "")

	p.AdoptOwnership("n1", "current", []string{"l2"})

	for _, tc := range []struct {
		name         string
		predecessors []string
		plain        bool
		status       int
	}{
		{name: "not hex", predecessors: []string{strings.Repeat("z", 64)}, status: http.StatusBadRequest},
		{name: "the wrong length", predecessors: []string{hex.EncodeToString(secret[:16])}, status: http.StatusBadRequest},
		{name: "too many", predecessors: slices.Repeat([]string{hex.EncodeToString(secret)}, nodeapi.MaxPredecessors+1),
			status: http.StatusForbidden},
		{name: "secrets on a plain claim", predecessors: []string{hex.EncodeToString(secret)}, plain: true,
			status: http.StatusBadRequest},
		{name: "a proved claim with no secret", status: http.StatusBadRequest},
	} {
		status, body := post(t, srv, "/v1/nodes/n1/custody", "second", nil, nodeapi.ClaimCustodyRequest{
			LeaseIDs: []string{"l1"}, Predecessors: tc.predecessors, ProvedOnly: !tc.plain,
		})
		if status != tc.status {
			t.Errorf("%s: the claim answered %d (%s), want %d", tc.name, status, body, tc.status)
		}

		if len(tc.predecessors) > 0 && bytes.Contains(body, []byte(tc.predecessors[0])) {
			t.Errorf("%s: the refusal quoted the secret", tc.name)
		}
	}

	status, body := post(t, srv, "/v1/nodes/n1/custody", "second", nil, nodeapi.ClaimCustodyRequest{
		LeaseIDs: []string{"l1", "l2", "l3"}, Predecessors: []string{hex.EncodeToString(secret)}, ProvedOnly: true,
	})
	if status != http.StatusOK {
		t.Fatalf("the proved claim answered %d: %s", status, body)
	}

	var res nodeapi.ClaimCustodyResponse
	if err := json.Unmarshal(body, &res); err != nil || !slices.Equal(res.Held, []string{"l1"}) {
		t.Fatalf("the proved claim held %v (%v), want l1 alone", res.Held, err)
	}

	if !p.OwnsForTest("l2", "n1", "current") {
		t.Error("a proved claim moved the current process's request-less adoption")
	}

	if p.OwnsForTest("l3", "n1", "second") {
		t.Error("a proved claim recorded a lease no one owned to the claimant")
	}
}
