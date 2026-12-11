package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/workspace"
)

const aRequestID = "0123456789abcdef0123456789abcdef"

// requestingWorkspaces is the backend with a request side: one request a repository, a second
// answered pending, every read the requester's alone; and every workspace from the base golden.
type requestingWorkspaces struct {
	*fakeWorkspaces

	mu       sync.Mutex
	requests map[string]workspace.GoldenRequest
	asked    []api.WorkspaceOwner
	refusal  error
	// ofRepository is what a show says of its repository's request, and notBase a backend whose
	// workspaces are not from the base golden.
	ofRepository *api.RepositoryGoldenRequest
	notBase      bool
	// reads and cancels count the backend's reads and withdrawals of one request.
	reads, cancels int
}

func (r *requestingWorkspaces) RequestGolden(_ context.Context, owner api.WorkspaceOwner, repository, note string,
) (workspace.GoldenRequest, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.asked = append(r.asked, owner)

	if r.refusal != nil {
		return workspace.GoldenRequest{}, false, r.refusal
	}

	for id := range r.requests {
		if got := r.requests[id]; got.Scope == repository && got.State.Open() {
			return got, true, nil
		}
	}

	got := workspace.GoldenRequest{ID: aRequestID, Scope: repository, RequestedByID: owner.ID,
		RequestedBy: owner.Login, Note: note, State: workspace.GoldenRequestRequested,
		RequestedAt: "2026-12-07T09:00:00Z"}
	r.requests[got.ID] = got

	return got, false, nil
}

func (r *requestingWorkspaces) GoldenRequestsOf(_ context.Context, ownerID int64, _ int,
) ([]workspace.GoldenRequest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	var out []workspace.GoldenRequest

	for id := range r.requests {
		if r.requests[id].RequestedByID == ownerID {
			out = append(out, r.requests[id])
		}
	}

	return out, nil
}

func (r *requestingWorkspaces) GoldenRequestOf(_ context.Context, id string, ownerID int64,
) (workspace.GoldenRequest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.reads++

	got, ok := r.requests[id]
	if !ok || got.RequestedByID != ownerID {
		return workspace.GoldenRequest{}, &api.Refusal{Status: http.StatusNotFound, Code: api.CodeNotFound,
			Message: "no such golden request"}
	}

	return got, nil
}

func (r *requestingWorkspaces) CancelGoldenRequest(ctx context.Context, id string, ownerID int64) error {
	r.mu.Lock()
	r.cancels++
	r.mu.Unlock()

	got, err := r.GoldenRequestOf(ctx, id, ownerID)
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	got.State = workspace.GoldenRequestCancelled
	r.requests[id] = got

	return nil
}

func (r *requestingWorkspaces) SetupState(context.Context, workspace.Workspace) (bool, *api.SetupState) {
	return !r.notBase, nil
}

func (r *requestingWorkspaces) RepositoryGoldenRequest(context.Context, workspace.Workspace,
) *api.RepositoryGoldenRequest {
	return r.ofRepository
}

func requesting() *requestingWorkspaces {
	return &requestingWorkspaces{fakeWorkspaces: backend(), requests: map[string]workspace.GoldenRequest{}}
}

func decode[T any](t *testing.T, body []byte) T {
	t.Helper()

	var v T
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}

	return v
}

// A PERSON ASKS FOR A REPOSITORY'S FIRST GOLDEN (#1588): one recorded, or, pending, the one already
// open; every read and withdrawal is the requester's own.
func TestAPersonAsksForARepositorysFirstGolden(t *testing.T) {
	t.Parallel()

	ws := requesting()
	a := workspacesAPI(t, ws)

	code, body := send(t, a, person(t, ""), http.MethodPost, "/api/v1/golden-requests", "/api/v1/golden-requests",
		`{"repository":"acme/api","note":"our CI image"}`)
	if code != http.StatusOK {
		t.Fatalf("a request: %d %s", code, body)
	}

	got := decode[apiwire.GoldenRequestResponse](t, body)
	if got.Pending || got.ID != aRequestID || got.Repository != "acme/api" || got.Note != "our CI image" ||
		got.State != "requested" || got.RequestedBy != "octocat" {
		t.Fatalf("answered %+v", got)
	}

	if len(ws.asked) != 1 || ws.asked[0].ID != 1001 || ws.asked[0].Login != "octocat" {
		t.Fatalf("the backend was asked for %+v, want octocat by id", ws.asked)
	}

	code, body = send(t, a, person(t, ""), http.MethodPost, "/api/v1/golden-requests", "/api/v1/golden-requests",
		`{"repository":"acme/api"}`)
	if again := decode[apiwire.GoldenRequestResponse](t, body); code != http.StatusOK || !again.Pending ||
		again.ID != aRequestID || again.Note != "our CI image" || again.RequestedBy != "octocat" {
		t.Fatalf("a second request of the requester's own: %d %+v; want it whole", code, again)
	}

	code, body = send(t, a, person(t, ""), http.MethodGet, "/api/v1/golden-requests", "/api/v1/golden-requests", "")
	if list := decode[apiwire.GoldenRequestList](t, body); code != http.StatusOK || len(list.Requests) != 1 {
		t.Fatalf("the list: %d %+v", code, list)
	}

	code, _ = send(t, a, person(t, ""), http.MethodGet, "/api/v1/golden-requests/{id}",
		"/api/v1/golden-requests/"+aRequestID, "")
	if code != http.StatusOK {
		t.Fatalf("one request: %d", code)
	}

	code, body = send(t, a, person(t, ""), http.MethodDelete, "/api/v1/golden-requests/{id}",
		"/api/v1/golden-requests/"+aRequestID, "")
	if got := decode[apiwire.GoldenRequest](t, body); code != http.StatusOK || got.State != "cancelled" {
		t.Fatalf("a withdrawal: %d %+v", code, got)
	}

	// A MALFORMED ID IS NO REQUEST, and the backend is asked nothing of it.
	ws.reads, ws.cancels = 0, 0

	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		if code, _ := send(t, a, person(t, ""), method, "/api/v1/golden-requests/{id}",
			"/api/v1/golden-requests/not-an-id", ""); code != http.StatusNotFound {
			t.Fatalf("%s of a malformed id: %d, want 404", method, code)
		}
	}

	if ws.reads != 0 || ws.cancels != 0 {
		t.Fatalf("a malformed id was asked of the backend: %d reads, %d withdrawals", ws.reads, ws.cancels)
	}
}

// WHAT A REQUEST CANNOT BE IS REFUSED BEFORE THE BACKEND IS ASKED, and the backend's own refusals
// are answered in its words; a backend that takes no requests says so.
func TestARequestForAFirstGoldenIsHeldToItsWords(t *testing.T) {
	t.Parallel()

	ws := requesting()
	a := workspacesAPI(t, ws)

	for name, body := range map[string]string{
		"no repository":     `{}`,
		"a bare name":       `{"repository":"api"}`,
		"three segments":    `{"repository":"acme/api/x"}`,
		"a note too long":   `{"repository":"acme/api","note":"` + strings.Repeat("x", 513) + `"}`,
		"an unknown member": `{"repository":"acme/api","image":"x"}`,
	} {
		if code, _ := send(t, a, person(t, ""), http.MethodPost, "/api/v1/golden-requests",
			"/api/v1/golden-requests", body); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, code)
		}
	}

	if len(ws.asked) != 0 {
		t.Fatalf("the backend was asked %d times for requests refused before it", len(ws.asked))
	}

	ws.refusal = &api.Refusal{Status: http.StatusTooManyRequests, Code: api.CodeTooManyRequests,
		Message: "too many golden requests in a day"}

	if code, body := send(t, a, person(t, ""), http.MethodPost, "/api/v1/golden-requests",
		"/api/v1/golden-requests", `{"repository":"acme/api"}`); code != http.StatusTooManyRequests ||
		!strings.Contains(string(body), "too many golden requests") {
		t.Fatalf("a bounded request: %d %s", code, body)
	}

	plain := workspacesAPI(t, backend())
	if code, _ := send(t, plain, person(t, ""), http.MethodPost, "/api/v1/golden-requests",
		"/api/v1/golden-requests", `{"repository":"acme/api"}`); code != http.StatusNotImplemented {
		t.Fatalf("a backend that takes no requests: %d, want 501", code)
	}
}

// A WORKSPACE FROM THE BASE GOLDEN SAYS ITS REPOSITORY'S REQUEST, or that one may be asked.
func TestAWorkspaceFromTheBaseSaysItsRepositorysRequest(t *testing.T) {
	t.Parallel()

	ws := requesting()
	ws.ofRepository = &api.RepositoryGoldenRequest{ID: aRequestID, State: "requested",
		RequestedAt: "2026-12-07T09:00:00Z"}
	a := workspacesAPI(t, ws)

	code, body := send(t, a, person(t, ""), http.MethodGet, "/api/v1/workspaces/{id}", "/api/v1/workspaces/"+wsID(1),
		"")
	shown := decode[api.WorkspaceResponse](t, body)

	if code != http.StatusOK || shown.GoldenRequest == nil || *shown.GoldenRequest != *ws.ofRepository {
		t.Fatalf("the show: %d, golden request %+v", code, shown.GoldenRequest)
	}
}

// ANOTHER PERSON'S OPEN REQUEST IS ANSWERED AS A SHOW SAYS IT: its id, state and time, never who
// asked, their note, or how it was decided.
func TestAnotherPersonsPendingRequestSaysNothingOfThem(t *testing.T) {
	t.Parallel()

	ws := requesting()
	ws.requests[aRequestID] = workspace.GoldenRequest{ID: aRequestID, Scope: "acme/api", RequestedByID: 2002,
		RequestedBy: "hubot", Note: "our private toolchain at x", State: workspace.GoldenRequestRequested,
		RequestedAt: "2026-12-07T09:00:00Z", Detail: "d", DecidedAt: "2026-12-07T09:01:00Z"}
	a := workspacesAPI(t, ws)

	code, body := send(t, a, person(t, ""), http.MethodPost, "/api/v1/golden-requests", "/api/v1/golden-requests",
		`{"repository":"acme/api"}`)
	got := decode[apiwire.GoldenRequestResponse](t, body)

	if code != http.StatusOK || !got.Pending || got.ID != aRequestID || got.State != "requested" ||
		got.RequestedAt == "" {
		t.Fatalf("another's pending request: %d %+v", code, got)
	}

	for _, secret := range []string{"hubot", "private toolchain", "decided_at", "\"detail\""} {
		if strings.Contains(string(body), secret) {
			t.Errorf("the answer says %q of another's request: %s", secret, body)
		}
	}
}

// A WORKSPACE NOT FROM THE BASE GOLDEN SAYS NOTHING OF REQUESTS: its repository has a golden.
func TestAWorkspaceOfItsOwnGoldenSaysNoRequest(t *testing.T) {
	t.Parallel()

	ws := requesting()
	ws.notBase = true
	ws.ofRepository = &api.RepositoryGoldenRequest{Requestable: true}
	a := workspacesAPI(t, ws)

	code, body := send(t, a, person(t, ""), http.MethodGet, "/api/v1/workspaces/{id}", "/api/v1/workspaces/"+wsID(1),
		"")
	if code != http.StatusOK || strings.Contains(string(body), "golden_request") {
		t.Fatalf("a workspace of its own golden: %d %s", code, body)
	}
}
