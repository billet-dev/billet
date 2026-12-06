package api_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/workspace"
)

// A WORKSPACE'S ANSWER NAMES ITS PREVIEWS' URLS AS THE EDGE SERVES THEM (ADR-040, #519): the
// list, a show and a request's answer each carry what the edge's rule gives for that
// workspace, and an edge that serves no previews names none, as an empty list, never absent.
func TestAWorkspaceNamesItsPreviewsAsTheEdgeServesThem(t *testing.T) {
	t.Parallel()

	ws := backend()
	asked := map[string]int{}

	a, err := api.New(&fakeJobs{}, ws, nil, nil, func() time.Time { return now },
		api.WithPreviews(func(w workspace.Workspace) []api.PreviewURL {
			asked[w.ID]++

			return []api.PreviewURL{{Port: 3000, URL: "https://p3000-" + w.ID + ".previews.example.net"}}
		}))
	if err != nil {
		t.Fatal(err)
	}

	me := person(t, "")
	want := []api.PreviewURL{{Port: 3000, URL: "https://p3000-" + wsID(1) + ".previews.example.net"}}

	code, body := send(t, a, me, http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces", "")
	var list api.WorkspaceList
	if err := json.Unmarshal(body, &list); err != nil || code != http.StatusOK || len(list.Workspaces) != 1 ||
		!slices.Equal(list.Workspaces[0].Previews, want) {
		t.Fatalf("the list: %d %s", code, body)
	}

	code, body = send(t, a, me, http.MethodGet, "/api/v1/workspaces/{id}", "/api/v1/workspaces/"+wsID(1), "")
	var one api.WorkspaceResponse
	if err := json.Unmarshal(body, &one); err != nil || code != http.StatusOK || !slices.Equal(one.Previews, want) {
		t.Fatalf("a show: %d %s", code, body)
	}

	code, body = send(t, a, me, http.MethodPost, "/api/v1/workspaces/{id}/suspend",
		"/api/v1/workspaces/"+wsID(1)+"/suspend", "")
	if err := json.Unmarshal(body, &one); err != nil || code != http.StatusAccepted || !slices.Equal(one.Previews, want) {
		t.Fatalf("a suspend's answer: %d %s", code, body)
	}

	// ASKED ONLY OF THE PERSON'S OWN: another's workspace is no answer to name previews in.
	if asked[wsID(2)] != 0 || asked[wsID(3)] != 0 {
		t.Errorf("previews were asked of workspaces not the person's: %v", asked)
	}

	// AN EDGE THAT SERVES NO PREVIEWS names none, as an empty list.
	code, body = send(t, workspacesAPI(t, backend()), me, http.MethodGet, "/api/v1/workspaces/{id}",
		"/api/v1/workspaces/"+wsID(1), "")

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || code != http.StatusOK || string(raw["previews"]) != "[]" {
		t.Errorf("a show where the edge serves no previews: %d previews %s", code, raw["previews"])
	}
}
