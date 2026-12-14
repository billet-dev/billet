package api_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/openapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// THE DOCUMENT REFUSES THE SHARE REQUESTS THE ROUTE REFUSES FOR THEIR SHAPE, AND NO OTHER (#1334): a role
// outside viewer and collaborator, or a body naming no grantee or two, is refused by both; a body of one
// grantee and a role is taken by both. The route is asked of a workspace the caller does not own, so a body it
// takes answers 404 and records nothing.
func TestTheDocumentRefusesTheShareRequestsTheRouteRefuses(t *testing.T) {
	t.Parallel()

	ws := sharedBackend("")
	a := workspacesAPI(t, ws)
	me := person(t, "")
	target := "/api/v1/workspaces/" + wsID(2) + "/shares"

	for _, body := range []string{
		`{"login":"hubot","role":"viewer"}`,
		`{"writers":true,"role":"viewer"}`,
		`{"login":"hubot","writers":false,"role":"viewer"}`,
		`{"login":"","writers":true,"role":"viewer"}`,
		`{"login":"hubot","writers":true,"role":"viewer"}`,
		`{"role":"viewer"}`,
		`{"writers":false,"role":"viewer"}`,
		`{"login":"","role":"viewer"}`,
		`{"login":"hubot","role":"owner"}`,
		`{"login":"hubot","role":""}`,
		`{"login":"hubot","role":"Viewer"}`,
		`{"login":"hubot"}`,
	} {
		code, got := send(t, a, me, http.MethodPut, "/api/v1/workspaces/{id}/shares", target, body)
		docErr := openapi.ValidateRequest(api.Schema, http.MethodPut, "/api/v1/workspaces/{id}/shares", []byte(body))
		if routeRefused := code == http.StatusBadRequest; routeRefused != (docErr != nil) {
			t.Errorf("%s: the route answered %d %s, the document %v", body, code, got, docErr)
		}
	}
	if len(ws.sharing.shares[wsID(2)]) != 0 {
		t.Fatalf("a share was recorded: %v", ws.sharing.shares)
	}
}

// A SHARE'S ROLES IN THE DOCUMENT ARE THE WORKSPACE'S OWN, both ways, in a request and in a share answered.
func TestAShareRolesInTheDocumentAreTheWorkspaces(t *testing.T) {
	t.Parallel()

	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Enum []string `json:"enum"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(api.Schema, &doc); err != nil {
		t.Fatal(err)
	}

	var want []string
	for _, r := range workspace.Roles() {
		want = append(want, string(r))
	}
	slices.Sort(want)
	if len(want) == 0 {
		t.Fatal("the workspace names no role")
	}
	for _, schema := range []string{"apiwire.ShareRequest", "apiwire.WorkspaceShare"} {
		got := slices.Sorted(slices.Values(doc.Components.Schemas[schema].Properties["role"].Enum))
		if !slices.Equal(got, want) {
			t.Errorf("%s's roles are %v, want the workspace's %v", schema, got, want)
		}
	}
}
