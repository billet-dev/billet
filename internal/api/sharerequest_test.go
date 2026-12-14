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

	for body, want := range map[string]int{
		`{"login":"hubot","role":"viewer"}`:                 http.StatusNotFound,
		`{"writers":true,"role":"viewer"}`:                  http.StatusNotFound,
		`{"login":"hubot","writers":false,"role":"viewer"}`: http.StatusNotFound,
		`{"login":"","writers":true,"role":"viewer"}`:       http.StatusNotFound,
		`{"login":"hubot","writers":true,"role":"viewer"}`:  http.StatusBadRequest,
		`{"role":"viewer"}`:                                 http.StatusBadRequest,
		`{"writers":false,"role":"viewer"}`:                 http.StatusBadRequest,
		`{"login":"","role":"viewer"}`:                      http.StatusBadRequest,
		`{"login":"hubot","role":"owner"}`:                  http.StatusBadRequest,
		`{"login":"hubot","role":""}`:                       http.StatusBadRequest,
		`{"login":"hubot","role":"Viewer"}`:                 http.StatusBadRequest,
		`{"login":"hubot"}`:                                 http.StatusBadRequest,
		`{"login":"hubot","role":"viewer","extra":true}`:    http.StatusBadRequest,
		`{"login":"hubot","role":"viewer","writers":null}`:  http.StatusBadRequest,
	} {
		code, got := send(t, a, me, http.MethodPut, "/api/v1/workspaces/{id}/shares", target, body)
		if code != want {
			t.Errorf("%s: the route answered %d %s, want %d", body, code, got, want)
		}
		docErr := openapi.ValidateRequest(api.Schema, http.MethodPut, "/api/v1/workspaces/{id}/shares", []byte(body))
		if refused := want == http.StatusBadRequest; refused != (docErr != nil) {
			t.Errorf("%s: the document says %v, want refused %t", body, docErr, refused)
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
