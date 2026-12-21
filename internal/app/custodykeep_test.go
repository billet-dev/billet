package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeending"
)

// A NODE PROCESS THAT BECOMES A PROVED HOLDER KEEPS ITS CUSTODY SECRET, THROUGH THE CLIENT THE NODE IS BUILT
// WITH (#2391): beginCustody's Keep is what NewNodeClient hands the client, a proved claim that holds a lease
// calls it, and the secret is then answered to a process 60 starts later, past the newest 33 the file keeps.
func TestAProvedHoldersCustodySecretIsKeptThroughItsClient(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	begin := func(n int) *nodeending.Handle {
		h, err := nodeending.Begin(dir, nodeending.Entry{InvocationID: fmt.Sprintf("inv-%d", n),
			Role: nodeending.RoleNode, BootID: "boot", PID: 1000 + n, StartedAt: time.Unix(int64(n), 0).UTC()},
			time.Now)
		if err != nil {
			t.Fatalf("Begin %d: %v", n, err)
		}

		return h
	}

	begin0 := begin(0)
	if custody := beginCustody(begin0, false); custody.Secret.IsZero() {
		t.Fatal("the first process kept no custody secret")
	}

	holder := beginCustody(begin(1), false)
	if holder.Keep == nil || len(holder.Predecessors) != 1 {
		t.Fatalf("the holder's custody is %d predecessors and Keep %t, want one and a Keep", len(holder.Predecessors),
			holder.Keep != nil)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req nodeapi.ClaimCustodyRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		w.Header().Set("Content-Type", "application/json")

		//nolint:errcheck // the test's own server
		_ = json.NewEncoder(w).Encode(nodeapi.ClaimCustodyResponse{Version: nodeapi.Version, Held: req.LeaseIDs})
	}))
	t.Cleanup(srv.Close)

	client, err := NewNodeClient(&config.Config{Node: &config.NodeConfig{Name: "n1", ServerAddr: srv.URL}}, nil,
		holder)
	if err != nil {
		t.Fatalf("NewNodeClient: %v", err)
	}

	if held, err := client.ClaimPredecessors(t.Context(), []string{"l1"}); err != nil || len(held) != 1 {
		t.Fatalf("ClaimPredecessors held %v (%v), want the lease", held, err)
	}

	var last NodeCustody
	for n := 2; n < 62; n++ {
		last = beginCustody(begin(n), false)
	}

	if len(last.Predecessors) == 0 || last.Predecessors[0].Reveal() != holder.Secret.Reveal() {
		t.Error("a process 60 starts after the proved holder was not answered its secret first")
	}
}
