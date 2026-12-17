package api_test

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
)

// removingWorkspaces is the backend with a home-removal side: a home in organisation 42 alone, one open
// removal of it once asked, and every ask recorded.
type removingWorkspaces struct {
	*fakeWorkspaces

	mu      sync.Mutex
	asked   []int64
	open    *api.HomeRemovalRecord
	refusal error
}

func (r *removingWorkspaces) RequestHomeRemoval(_ context.Context, owner api.WorkspaceOwner, org int64,
) (api.HomeRemovalRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.asked = append(r.asked, org)

	switch {
	case r.refusal != nil:
		return api.HomeRemovalRecord{}, r.refusal
	case org != 42:
		return api.HomeRemovalRecord{}, &api.Refusal{Status: http.StatusNotFound, Code: api.CodeNotFound,
			Message: "no home of yours in that organisation"}
	case r.open == nil:
		r.open = &api.HomeRemovalRecord{ID: "0123456789abcdef0123456789abcdef", State: apiwire.HomeRemovalOpen,
			RequestedAt: "2026-12-17T09:00:00Z", AskedByOwner: owner.ID == 1001}
	}

	return *r.open, nil
}

func (r *removingWorkspaces) HomeRemovalOf(_ context.Context, _ api.WorkspaceOwner, org int64,
) (api.HomeRemovalRecord, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if org != 42 || r.open == nil {
		return api.HomeRemovalRecord{}, false, nil
	}

	return *r.open, true, nil
}

// A PERSON ASKS THAT THEIR OWN HOME BE REMOVED, CONFIRMING ITS ORGANISATION (#1465): accepted, open and
// held for an operator, saying that no workspace of theirs is created there meanwhile; asked again, the same removal;
// read back as it stands.
func TestAPersonAsksThatTheirHomeBeRemoved(t *testing.T) {
	t.Parallel()

	ws := &removingWorkspaces{fakeWorkspaces: backend()}
	a := workspacesAPI(t, ws)

	for range 2 {
		code, body := send(t, a, person(t, ""), http.MethodPost, "/api/v1/homes/{org}/removal",
			"/api/v1/homes/42/removal", `{"confirm":"42"}`)

		got := decode[apiwire.HomeRemovalResponse](t, body)
		if code != http.StatusAccepted || got.Removal == nil || got.Removal.State != apiwire.HomeRemovalOpen ||
			got.Removal.Organisation != 42 || !got.Removal.AskedByOwner ||
			got.Removal.Message == "" {
			t.Fatalf("a request: %d %s", code, body)
		}

		if want := "Your home's removal is recorded and held for an operator, who carries it out or declines it. " +
			"Until then, no workspace of yours can be created in this organisation."; got.Removal.Message != want {
			t.Errorf("the request says %q; want %q", got.Removal.Message, want)
		}
	}

	code, body := send(t, a, person(t, ""), http.MethodGet, "/api/v1/homes/{org}/removal", "/api/v1/homes/42/removal",
		"")
	if got := decode[apiwire.HomeRemovalResponse](t, body); code != http.StatusOK || got.Removal == nil ||
		got.Removal.State != apiwire.HomeRemovalOpen {
		t.Fatalf("the removal read back: %d %s", code, body)
	}
}

// A REQUEST THAT DOES NOT CONFIRM ITS ORGANISATION OPENS NOTHING (#1465): no confirmation, another id, or
// an organisation that is not an id is refused before the backend is asked; another organisation's home
// is one that does not exist; a backend's refusal is answered in its words.
func TestARequestToRemoveAHomeIsHeldToItsWords(t *testing.T) {
	t.Parallel()

	ws := &removingWorkspaces{fakeWorkspaces: backend()}
	a := workspacesAPI(t, ws)

	for name, tc := range map[string]struct {
		path, body string
		status     int
	}{
		"no confirmation":        {"/api/v1/homes/42/removal", `{}`, http.StatusBadRequest},
		"another organisation":   {"/api/v1/homes/42/removal", `{"confirm":"43"}`, http.StatusBadRequest},
		"a padded id":            {"/api/v1/homes/042/removal", `{"confirm":"042"}`, http.StatusBadRequest},
		"no id":                  {"/api/v1/homes/acme/removal", `{"confirm":"acme"}`, http.StatusBadRequest},
		"an id below one":        {"/api/v1/homes/0/removal", `{"confirm":"0"}`, http.StatusBadRequest},
		"something else in body": {"/api/v1/homes/42/removal", `{"confirm":"42","force":true}`, http.StatusBadRequest},
	} {
		if code, body := send(t, a, person(t, ""), http.MethodPost, "/api/v1/homes/{org}/removal", tc.path,
			tc.body); code != tc.status {
			t.Errorf("%s: %d %s; want %d", name, code, body, tc.status)
		}
	}

	if len(ws.asked) != 0 {
		t.Fatalf("refused requests reached the backend: %v", ws.asked)
	}

	if code, _ := send(t, a, person(t, ""), http.MethodPost, "/api/v1/homes/{org}/removal",
		"/api/v1/homes/43/removal", `{"confirm":"43"}`); code != http.StatusNotFound {
		t.Errorf("another organisation's home: %d; want 404", code)
	}

	ws.refusal = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "the owner has 1 workspace(s) that are not destroyed"}

	if code, body := send(t, a, person(t, ""), http.MethodPost, "/api/v1/homes/{org}/removal",
		"/api/v1/homes/42/removal", `{"confirm":"42"}`); code != http.StatusConflict ||
		messageOf(t, body) != "the owner has 1 workspace(s) that are not destroyed" {
		t.Errorf("a backend's refusal: %d %s", code, body)
	}

	// A BACKEND THAT TAKES NO REQUESTS SAYS SO.
	if code, _ := send(t, workspacesAPI(t, backend()), person(t, ""), http.MethodPost, "/api/v1/homes/{org}/removal",
		"/api/v1/homes/42/removal", `{"confirm":"42"}`); code != http.StatusNotImplemented {
		t.Errorf("a backend with no removals: %d; want 501", code)
	}
}
