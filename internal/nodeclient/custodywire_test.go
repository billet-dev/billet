package nodeclient_test

import (
	"bytes"
	"encoding/json"
	"errors"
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

// sentClaim is what one custody claim carried of the proof.
type sentClaim struct {
	predecessors []string
	provedOnly   bool
	// said is the custody hash its header said (#2345).
	said string
}

// custodyWatch records what a controller was sent: a registration's custody hash and body, and
// every custody claim's proof, in order.
type custodyWatch struct {
	mu         sync.Mutex
	hash       string
	registered []byte
	claims     []sentClaim
}

// watching has a's respond record into w, and, where refuse is set, refuse a claim carrying a
// proof as an older plane's strict decoder does.
func watching(t *testing.T, a *controller, w *custodyWatch, refuse bool) {
	t.Helper()

	a.mu.Lock()
	defer a.mu.Unlock()

	a.respond = func(rw http.ResponseWriter, r *http.Request) bool {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read %s: %v", r.URL.Path, err)
		}

		r.Body = io.NopCloser(bytes.NewReader(body))

		w.mu.Lock()
		defer w.mu.Unlock()

		switch r.URL.Path {
		case registerRoute:
			w.hash, w.registered = r.Header.Get(nodeapi.HeaderCustodyHash), body
		case custodyRoute:
			var claim nodeapi.ClaimCustodyRequest
			if err := json.Unmarshal(body, &claim); err != nil {
				t.Errorf("decode the claim: %v", err)
			}

			w.claims = append(w.claims, sentClaim{predecessors: claim.Predecessors, provedOnly: claim.ProvedOnly,
				said: r.Header.Get(nodeapi.HeaderCustodyHash)})

			if refuse && (len(claim.Predecessors) > 0 || claim.ProvedOnly) {
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(http.StatusBadRequest)

				return json.NewEncoder(rw).Encode(nodeapi.ErrorResponse{
					Code: nodeapi.CodeRefused, Message: `json: unknown field "predecessors"`,
				}) == nil
			}
		}

		return false
	}
}

func custodySecrets(t *testing.T) (nodeending.CustodySecret, nodeending.CustodySecret) {
	t.Helper()

	secret, err := nodeending.NewCustodySecret()
	if err != nil {
		t.Fatalf("NewCustodySecret: %v", err)
	}

	predecessor, err := nodeending.NewCustodySecret()
	if err != nil {
		t.Fatalf("NewCustodySecret: %v", err)
	}

	return secret, predecessor
}

// A REGISTRATION AND EVERY CUSTODY CLAIM SAY ITS CUSTODY HASH, AND ONLY THE PROVED CLAIM PRESENTS ITS
// PREDECESSORS' SECRETS (#2332, #2345): the hash is sent at every version, in a header an older plane
// ignores, and never the secret; the claim of what a process holds carries no secret, sent every few seconds as it is,
// and the proved claim a superseded recovery makes carries them and asks to move nothing else.
func TestACustodyHashIsSaidAndOnlyTheProvedClaimPresentsSecrets(t *testing.T) {
	t.Parallel()

	secret, predecessor := custodySecrets(t)

	for _, wire := range []int{nodeapi.VersionPredecessorCustody, nodeapi.VersionPredecessorCustody - 1} {
		a := newController(t)
		w := &custodyWatch{}
		watching(t, a, w, false)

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

		if _, err := c.ClaimPredecessors(t.Context(), []string{"l1"}); err != nil {
			t.Fatalf("wire %d: ClaimPredecessors: %v", wire, err)
		}

		w.mu.Lock()

		if w.hash != secret.Hash() {
			t.Errorf("wire %d: the registration said custody hash %q, want the secret's", wire, w.hash)
		}

		if strings.Contains(string(w.registered), secret.Reveal()) || w.hash == secret.Reveal() {
			t.Errorf("wire %d: the registration carried the custody secret itself", wire)
		}

		want := []sentClaim{{}, {predecessors: []string{predecessor.Reveal()}, provedOnly: true}}
		if !slices.EqualFunc(w.claims, want, func(a, b sentClaim) bool {
			return a.provedOnly == b.provedOnly && slices.Equal(a.predecessors, b.predecessors)
		}) {
			t.Errorf("wire %d: the claims carried %+v, want the held claim bare and the proved one proved", wire, w.claims)
		}

		// EVERY CLAIM SAYS THE PROCESS'S OWN HASH (#2345), what a plane records a proved move under.
		for i, claim := range w.claims {
			if claim.said != secret.Hash() {
				t.Errorf("wire %d: claim %d said custody hash %q, want the process's own", wire, i, claim.said)
			}
		}

		w.mu.Unlock()
	}
}

// A PROVED CLAIM AN OLDER CONTROLLER REFUSES IS NEVER SENT AGAIN AS A PLAIN ONE (#2332): the plain
// claim moves what no proof covers, so the refusal is the answer.
func TestAProvedClaimAnOlderControllerRefusesIsNotSentAgainPlain(t *testing.T) {
	t.Parallel()

	secret, predecessor := custodySecrets(t)

	a := newController(t)
	w := &custodyWatch{}
	watching(t, a, w, true)

	c, err := nodeclient.New(nodeclient.Options{
		Node: "n1", Base: a.srv.URL, CustodySecret: secret, Predecessors: []nodeending.CustodySecret{predecessor},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := c.Register(t.Context(), registration); err != nil {
		t.Fatalf("Register: %v", err)
	}

	if _, err := c.ClaimPredecessors(t.Context(), []string{"l1"}); !errors.Is(err, nodeclient.ErrRefused) {
		t.Fatalf("a proved claim an older controller refused answered %v, want its refusal", err)
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if len(w.claims) != 1 || !w.claims[0].provedOnly {
		t.Fatalf("the older controller was sent %+v, want the proved claim alone", w.claims)
	}
}

// A HOST WITH NO EARLIER PROCESSES MAKES NO PROVED CLAIM (#2332).
func TestAHostWithNoPredecessorsMakesNoProvedClaim(t *testing.T) {
	t.Parallel()

	a := newController(t)
	w := &custodyWatch{}
	watching(t, a, w, false)

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := c.Register(t.Context(), registration); err != nil {
		t.Fatalf("Register: %v", err)
	}

	if held, err := c.ClaimPredecessors(t.Context(), []string{"l1"}); err != nil || held != nil {
		t.Fatalf("a host with no predecessors claimed %v (%v)", held, err)
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if len(w.claims) != 0 || w.hash != "" {
		t.Fatalf("a host with no custody sent %d claims and the hash %q", len(w.claims), w.hash)
	}
}
