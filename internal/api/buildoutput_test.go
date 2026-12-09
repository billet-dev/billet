package api_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/workspace"
)

// outputWorkspaces is the request side with what each golden's failed build said.
type outputWorkspaces struct {
	*requestingWorkspaces

	outputs map[string]string
	broken  bool
	asked   []string
}

func (o *outputWorkspaces) GoldenBuildOutput(_ context.Context, owner api.WorkspaceOwner, r workspace.GoldenRequest,
) (string, error) {
	o.asked = append(o.asked, r.GoldenID)

	// THE REQUESTER, as the edge signed them in, is who the backend proves again.
	if owner.ID != 1001 || owner.Login != "octocat" {
		return "", errors.New("proved someone else")
	}

	if o.broken {
		return "", errors.New("GitHub could not say, or the ledger could not be read")
	}

	return o.outputs[r.GoldenID], nil
}

// A REQUEST WHOSE GOLDEN FAILED SAYS WHAT ITS BUILD SAID, read alone: build_output beside its
// detail, the build's guest's word; a list says none, nor does a request not failed, and an
// output that could not be read is left out rather than refusing the request.
func TestAFailedRequestSaysWhatItsBuildSaid(t *testing.T) {
	t.Parallel()

	const golden = "0123456789abcdef0123456789abcdef"

	for name, c := range map[string]struct {
		state  workspace.GoldenRequestState
		broken bool
		want   string
		asked  bool
		unread bool
	}{
		"failed": {state: workspace.GoldenRequestFailed, want: "npm ERR! missing script\n", asked: true},
		"failed, its requester not proved again": {state: workspace.GoldenRequestFailed, broken: true, asked: true,
			unread: true},
		"still building": {state: workspace.GoldenRequestBuilding},
	} {
		ws := &outputWorkspaces{requestingWorkspaces: requesting(), outputs: map[string]string{
			golden: "npm ERR! missing script\n"}, broken: c.broken}
		ws.requests[aRequestID] = workspace.GoldenRequest{ID: aRequestID, Scope: "acme/api", RequestedByID: 1001,
			RequestedBy: "octocat", State: c.state, RequestedAt: "2026-12-07T09:00:00Z", GoldenID: golden,
			Detail: "its guest refused at its hold: build"}

		a := workspacesAPI(t, ws)

		code, body := send(t, a, person(t, ""), http.MethodGet, "/api/v1/golden-requests/{id}",
			"/api/v1/golden-requests/"+aRequestID, "")
		if got := decode[apiwire.GoldenRequest](t, body); code != http.StatusOK || got.BuildOutput != c.want ||
			got.BuildOutputUnread != c.unread {
			t.Errorf("%s: one request read %d %+v, want build_output %q (unread %t)", name, code, got, c.want, c.unread)
		}

		if (len(ws.asked) > 0) != c.asked {
			t.Errorf("%s: the build's output was asked %d times, want asked %t", name, len(ws.asked), c.asked)
		}

		code, body = send(t, a, person(t, ""), http.MethodGet, "/api/v1/golden-requests", "/api/v1/golden-requests", "")
		if list := decode[apiwire.GoldenRequestList](t, body); code != http.StatusOK || len(list.Requests) != 1 ||
			list.Requests[0].BuildOutput != "" {
			t.Errorf("%s: the list read %d %+v, want no build output", name, code, list)
		}
	}
}
