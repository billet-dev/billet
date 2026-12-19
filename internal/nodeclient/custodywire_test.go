package nodeclient_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeclient"
	"github.com/billet-dev/billet/internal/nodeending"
)

// A REGISTRATION SAYS ITS CUSTODY HASH, AND A CLAIM PRESENTS ITS PREDECESSORS' SECRETS WHERE THE
// PLANE READS THEM (#2332): the hash is sent at every version, in a header an older plane ignores,
// and never the secret; the predecessors' secrets go only to a plane at VersionPredecessorCustody,
// whose strict decoder is the only one that takes the field.
func TestACustodyHashIsSaidAndPredecessorsArePresentedWhereThePlaneReadsThem(t *testing.T) {
	t.Parallel()

	secret, err := nodeending.NewCustodySecret()
	if err != nil {
		t.Fatalf("NewCustodySecret: %v", err)
	}

	predecessor, err := nodeending.NewCustodySecret()
	if err != nil {
		t.Fatalf("NewCustodySecret: %v", err)
	}

	for _, wire := range []int{nodeapi.VersionPredecessorCustody, nodeapi.VersionPredecessorCustody - 1} {
		a := newController(t)

		var (
			mu         sync.Mutex
			hash       string
			registered []byte
			claimed    nodeapi.ClaimCustodyRequest
		)

		a.mu.Lock()
		a.respond = func(_ http.ResponseWriter, r *http.Request) bool {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read %s: %v", r.URL.Path, err)
			}

			r.Body = io.NopCloser(bytes.NewReader(body))

			mu.Lock()
			defer mu.Unlock()

			switch r.URL.Path {
			case registerRoute:
				hash, registered = r.Header.Get(nodeapi.HeaderCustodyHash), body
			case "/v1/nodes/n1/custody":
				if err := json.Unmarshal(body, &claimed); err != nil {
					t.Errorf("decode the claim: %v", err)
				}
			}

			return false
		}
		a.mu.Unlock()

		c, err := nodeclient.New(nodeclient.Options{
			Node: "n1", Base: a.srv.URL, CustodySecret: secret, Predecessors: []nodeending.CustodySecret{predecessor},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		c.SetWireCeilingForTest(wire)

		if err := c.Register(t.Context(), registration); err != nil {
			t.Fatalf("wire %d: Register: %v", wire, err)
		}

		if _, err := c.ClaimCustody(t.Context(), []string{"l1"}); err != nil {
			t.Fatalf("wire %d: ClaimCustody: %v", wire, err)
		}

		mu.Lock()

		if hash != secret.Hash() {
			t.Errorf("wire %d: the registration said custody hash %q, want the secret's", wire, hash)
		}

		if strings.Contains(string(registered), secret.Reveal()) || hash == secret.Reveal() {
			t.Errorf("wire %d: the registration carried the custody secret itself", wire)
		}

		want := []string(nil)
		if wire >= nodeapi.VersionPredecessorCustody {
			want = []string{predecessor.Reveal()}
		}

		if !slices.Equal(claimed.Predecessors, want) {
			t.Errorf("wire %d: the claim presented %d predecessors, want %d", wire, len(claimed.Predecessors), len(want))
		}

		mu.Unlock()
	}
}
