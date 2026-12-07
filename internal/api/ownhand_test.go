package api_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/webauth"
)

// clientToken is a token for the API, as the edge makes its grant, minted to client.
func clientToken(t *testing.T, client string) *webauth.Grant {
	t.Helper()

	p := webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "octocat", SubjectID: "1001",
		TokenID: "tok-" + client, TokenClient: client}
	g := webauth.NewTokenGrant(t.Context(), p, "https://billet.example.com/api/v1",
		[]string{webauth.ScopeWorkspaces}, now.Add(time.Hour))
	t.Cleanup(g.End)

	return g
}

// anotherClient is a token for the API minted to a client that registered itself.
func anotherClient(t *testing.T) *webauth.Grant {
	t.Helper()

	return clientToken(t, "billet-client.x")
}

// billetCLI is a token for the API minted to billet's command line.
func billetCLI(t *testing.T) *webauth.Grant {
	t.Helper()

	return clientToken(t, webauth.CLIClientID)
}

// ONLY THE OWNER'S OWN HAND STARTS AN AGENT'S WORK (#1623): a task given, or confirmed, with a
// token minted to another client than billet's command line (a connector holding a token for the
// API beside its MCP one) is refused before anything is proved or asked; billet's command line's
// token and a session are not refused for it; and that client's create's prompt is recorded
// waiting for the owner, never given.
func TestOnlyTheOwnersOwnHandGivesATask(t *testing.T) {
	t.Parallel()

	task := strings.Repeat("ab", 16)

	for name, tc := range map[string]struct {
		as      func(*testing.T) *webauth.Grant
		refused bool
	}{
		"another client's token":        {as: anotherClient, refused: true},
		"billet's command line's token": {as: billetCLI},
		"a session":                     {as: theOwner},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			for _, route := range []struct{ pattern, path, body string }{
				{"/api/v1/workspaces/{id}/agent/task", "/api/v1/workspaces/" + wsID(1) + "/agent/task",
					`{"prompt":"Fix it."}`},
				{"/api/v1/workspaces/{id}/tasks/{task}/confirm",
					"/api/v1/workspaces/" + wsID(1) + "/tasks/" + task + "/confirm", ""},
			} {
				ws := asking(backend())

				code, body := send(t, workspacesAPI(t, ws), tc.as(t), http.MethodPost, route.pattern, route.path,
					route.body)

				ws.mu.Lock()
				proved := len(ws.proved)
				ws.mu.Unlock()

				switch {
				case tc.refused && (code != http.StatusForbidden || proved != 0 ||
					!strings.Contains(string(body), "own hand")):
					t.Errorf("%s answered %d %s after %d proofs, want 403 and nothing proved", route.pattern, code,
						body, proved)
				case !tc.refused && code == http.StatusForbidden:
					t.Errorf("%s refused the owner's own hand: %s", route.pattern, body)
				}
			}
		})
	}

	ws := asking(backend())

	if _, refused := workspacesAPI(t, ws).Workspaces().Create(t.Context(), clientToken(t, "billet-client.x"),
		api.CreateWorkspaceRequest{Repository: "acme/api", Name: "w", Prompt: "Fix it."}); refused != nil {
		t.Fatalf("another client's create with a prompt: %+v", refused)
	}

	ws.amu.Lock()
	recorded := len(ws.createdFor)
	ws.amu.Unlock()

	ws.mu.Lock()
	given := len(ws.created)
	ws.mu.Unlock()

	if recorded != 1 || given != 0 {
		t.Errorf("another client's create recorded %d asks and gave %d tasks, want it recorded alone", recorded, given)
	}
}

// ONLY THE OWNER'S OWN HAND CONFIRMS A SCHEDULE IN AUTO (#1321, #1622's rule held on the API): a
// token minted to another client than billet's command line saves one paused, may not resume one
// paused or fire it, and may not set bypassPermissions; billet's command line's token may.
func TestOnlyTheOwnersOwnHandConfirmsASchedule(t *testing.T) {
	t.Parallel()

	create := `{"name":"nightly-2","repository":"acme/api","prompt":"Fix it.",` +
		`"rule":{"interval":2,"unit":"week","days":["monday","friday"],"at":"09:30"}}`
	mine := "/api/v1/schedules/" + scheduleID(1)

	for name, tc := range map[string]struct {
		client  string
		refused bool
	}{
		"another client's token":        {client: "billet-client.x", refused: true},
		"billet's command line's token": {client: webauth.CLIClientID},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFakeSchedules()
			a := schedulesAPI(t, f)
			g := clientToken(t, tc.client)

			if code, body := send(t, a, g, http.MethodPost, "/api/v1/schedules", "/api/v1/schedules", create); code !=
				http.StatusCreated || len(f.created) != 1 || f.created[0].Paused != tc.refused {
				t.Errorf("a create in auto answered %d %s, created %+v, want it paused %t", code, body, f.created,
					tc.refused)
			}

			s := f.rows[scheduleID(1)]
			s.PermissionMode, s.PausedAt = schedule.PermissionAuto, now
			f.rows[scheduleID(1)] = s

			for _, act := range []struct{ method, pattern, path, body string }{
				{http.MethodPost, "/api/v1/schedules/{id}/run", mine + "/run", ""},
				{http.MethodPatch, "/api/v1/schedules/{id}", mine, `{"permission_mode":"bypassPermissions"}`},
				{http.MethodPatch, "/api/v1/schedules/{id}", mine, `{"paused":false}`},
			} {
				code, body := send(t, a, g, act.method, act.pattern, act.path, act.body)
				if refused := code == http.StatusForbidden; refused != tc.refused {
					t.Errorf("%s %s %s answered %d %s, want refused %t", act.method, act.path, act.body, code, body,
						tc.refused)
				}
			}
		})
	}
}
