package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/workspace"
)

// newerWorkspaces is the backend with a reader of its repositories' newer goldens, which
// counts whom it was asked about and answers what a test sets.
type newerWorkspaces struct {
	*fakeWorkspaces

	mu     sync.Mutex
	asked  []string
	answer *api.NewerGolden
}

func (n *newerWorkspaces) NewerGolden(_ context.Context, ws workspace.Workspace) *api.NewerGolden {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.asked = append(n.asked, ws.ID)

	return n.answer
}

// A WORKSPACE'S SHOW SAYS ITS REPOSITORY'S NEWER GOLDEN (#1588), as the backend reads it; a
// list asks nothing, and a show the backend says nothing of names none.
func TestAWorkspacesShowSaysItsRepositorysNewerGolden(t *testing.T) {
	t.Parallel()

	ws := &newerWorkspaces{fakeWorkspaces: backend(), answer: &api.NewerGolden{ID: "g2",
		PublishedAt: "2026-12-07T09:00:00Z", Commit: "0123456789abcdef0123456789abcdef01234567"}}
	a := workspacesAPI(t, ws)

	show := func() (int, map[string]json.RawMessage, api.WorkspaceResponse) {
		code, body := send(t, a, person(t, ""), http.MethodGet, "/api/v1/workspaces/{id}",
			"/api/v1/workspaces/"+wsID(1), "")

		var members map[string]json.RawMessage
		if err := json.Unmarshal(body, &members); err != nil {
			t.Fatalf("the show is not an object: %s", body)
		}

		var shown api.WorkspaceResponse
		if err := json.Unmarshal(body, &shown); err != nil {
			t.Fatal(err)
		}

		return code, members, shown
	}

	code, _, shown := show()
	if code != http.StatusOK || shown.NewerGolden == nil || *shown.NewerGolden != *ws.answer {
		t.Fatalf("the show: %d, newer golden %+v, want %+v", code, shown.NewerGolden, ws.answer)
	}

	if len(ws.asked) != 1 || ws.asked[0] != wsID(1) {
		t.Fatalf("the backend was asked about %v, want the shown workspace alone", ws.asked)
	}

	code, body := send(t, a, person(t, ""), http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces", "")
	if code != http.StatusOK || len(ws.asked) != 1 {
		t.Fatalf("a list: %d, the backend asked about %v: %s", code, ws.asked, body)
	}

	ws.mu.Lock()
	ws.answer = nil
	ws.mu.Unlock()

	if code, members, _ := show(); code != http.StatusOK || members["newer_golden"] != nil {
		t.Fatalf("a show with no newer golden: %d, named %s", code, members["newer_golden"])
	}
}
