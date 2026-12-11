package mcp

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/workspace"
)

// requestingBackend is the tools' backend with a request side that records what it was asked.
type requestingBackend struct {
	*backend

	mu    sync.Mutex
	asked []string
}

func (r *requestingBackend) RequestGolden(_ context.Context, owner api.WorkspaceOwner, repository, note string,
) (workspace.GoldenRequest, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.asked = append(r.asked, owner.Login+" "+repository+" "+note)

	return workspace.GoldenRequest{ID: mine, Scope: repository, RequestedByID: owner.ID, RequestedBy: owner.Login,
		Note: note, State: workspace.GoldenRequestRequested, RequestedAt: "2026-12-07T09:00:00Z"}, false, nil
}

func (r *requestingBackend) GoldenRequestsOf(context.Context, int64, int) ([]workspace.GoldenRequest, error) {
	return nil, nil
}

func (r *requestingBackend) GoldenRequestOf(context.Context, string, int64) (workspace.GoldenRequest, error) {
	return workspace.GoldenRequest{}, api.ErrNoWorkspace
}

func (r *requestingBackend) CancelGoldenRequest(context.Context, string, int64) error {
	return api.ErrNoWorkspace
}

// request_golden ASKS FOR A REPOSITORY'S FIRST GOLDEN FOR ITS CALLER (#1588), its repository and
// note as given, and answers the request.
func TestRequestGoldenAsksForItsCaller(t *testing.T) {
	t.Parallel()

	b := &requestingBackend{backend: newBackend()}
	srv := edge(t, Handler(api.NewWorkspaceOps(b), api.NewScheduleOps(nil, time.Now), "test"),
		grants{"me": token(t, "1001")})
	cs := session(t, srv, "me", "", nil)

	res := call(t, cs, "request_golden", map[string]any{"repository": "acme/api", "note": "our toolchain"})
	if res.IsError {
		t.Fatalf("request_golden answered an error: %+v", res.Content)
	}

	var got api.GoldenRequestResponse
	structured(t, res, &got)

	if got.ID != mine || got.Repository != "acme/api" || got.Note != "our toolchain" || got.Pending {
		t.Fatalf("request_golden answered %+v", got)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if len(b.asked) != 1 || b.asked[0] != "p1001 acme/api our toolchain" {
		t.Fatalf("the backend was asked %q", b.asked)
	}
}
