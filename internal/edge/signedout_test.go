package edge

import (
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"testing"
)

// A SESSION THE EDGE ENDS TELLS WHO IT WAS (#2099): the hook hears the GitHub id of the person whose
// session's grant ended, so what the control plane keeps of them in memory goes with it.
func TestASessionsEndTellsWhoItWas(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)

	var (
		mu    sync.Mutex
		heard []int64
	)
	r.srv.opts.PeopleSignedOut = func(people []int64) {
		mu.Lock()
		defer mu.Unlock()

		heard = append(heard, people...)
	}

	b := r.signIn()
	rec := r.do(http.MethodGet, "/api/v1/session", b.send)
	var who struct {
		GitHubID int64 `json:"github_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &who); err != nil || who.GitHubID <= 0 {
		t.Fatalf("the session: %d %s", rec.Code, rec.Body)
	}

	r.srv.drop(r.store.only().ID)

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(heard, []int64{who.GitHubID}) {
		t.Errorf("the hook heard %v, want the session's person %d", heard, who.GitHubID)
	}
}
