package api_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/workspace"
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

	// A CREATE'S AND A REMOVAL'S ANSWERS name them too.
	code, body = send(t, a, me, http.MethodPost, "/api/v1/workspaces", "/api/v1/workspaces",
		`{"repository":"acme/api","name":"fresh"}`)
	if err := json.Unmarshal(body, &one); err != nil || code != http.StatusAccepted || len(one.Previews) != 1 ||
		one.Previews[0].URL != "https://p3000-"+one.ID+".previews.example.net" {
		t.Errorf("a create's answer: %d %s", code, body)
	}

	code, body = send(t, a, me, http.MethodDelete, "/api/v1/workspaces/{id}",
		"/api/v1/workspaces/"+wsID(1)+"?discard=true", "")
	if err := json.Unmarshal(body, &one); err != nil || code != http.StatusAccepted || !slices.Equal(one.Previews, want) {
		t.Errorf("a removal's answer: %d %s", code, body)
	}

	// AN EDGE THAT SERVES NO PREVIEWS names none, as an empty list.
	code, body = send(t, workspacesAPI(t, backend()), me, http.MethodGet, "/api/v1/workspaces/{id}",
		"/api/v1/workspaces/"+wsID(1), "")

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || code != http.StatusOK || string(raw["previews"]) != "[]" {
		t.Errorf("a show where the edge serves no previews: %d previews %s", code, raw["previews"])
	}
}

// A PERSON IT IS SHARED WITH IS NAMED ITS PREVIEWS (ADR-051): they open them, through its show
// and the list of what is shared with them.
func TestAGranteeIsNamedTheWorkspacesPreviews(t *testing.T) {
	t.Parallel()

	a, err := api.New(&fakeJobs{}, sharedBackend(workspace.RoleViewer), nil, nil, func() time.Time { return now },
		api.WithPreviews(func(w workspace.Workspace) []api.PreviewURL {
			return []api.PreviewURL{{Port: 3000, URL: "https://p3000-" + w.ID + ".previews.example.net"}}
		}))
	if err != nil {
		t.Fatal(err)
	}

	want := []api.PreviewURL{{Port: 3000, URL: "https://p3000-" + wsID(1) + ".previews.example.net"}}

	code, got, body := getAs(t, a, hubot(t), wsID(1))
	if code != http.StatusOK || got.Role != "viewer" || !slices.Equal(got.Previews, want) {
		t.Errorf("a viewer's show: %d %s", code, body)
	}

	code, raw := send(t, a, hubot(t), http.MethodGet, "/api/v1/workspaces", "/api/v1/workspaces?shared=true", "")
	var list api.WorkspaceList
	if err := json.Unmarshal(raw, &list); err != nil || code != http.StatusOK || len(list.Workspaces) != 1 ||
		!slices.Equal(list.Workspaces[0].Previews, want) {
		t.Errorf("the list shared with a viewer: %d %s", code, raw)
	}
}

// A RULE THAT NAMES NO PORT IS ANSWERED AN EMPTY LIST, never null: the edge's rule gives none
// for a workspace whose ports the configuration no longer allows, or whose network does not
// read.
func TestPreviewsTheRuleNamesNoneOfAreAnEmptyList(t *testing.T) {
	t.Parallel()

	a, err := api.New(&fakeJobs{}, backend(), nil, nil, func() time.Time { return now },
		api.WithPreviews(func(workspace.Workspace) []api.PreviewURL { return nil }))
	if err != nil {
		t.Fatal(err)
	}

	code, body := send(t, a, person(t, ""), http.MethodGet, "/api/v1/workspaces/{id}",
		"/api/v1/workspaces/"+wsID(1), "")

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || code != http.StatusOK || string(raw["previews"]) != "[]" {
		t.Errorf("a show whose rule names no port: %d previews %s", code, raw["previews"])
	}
}
