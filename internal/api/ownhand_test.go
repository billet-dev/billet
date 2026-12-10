package api_test

import (
	"net/http"
	"slices"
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

				ws.amu.Lock()
				acted := len(ws.confirmed)
				ws.amu.Unlock()

				acted += len(ws.givenOf())

				switch {
				case tc.refused && (code != http.StatusForbidden || proved != 0 || acted != 0 ||
					!strings.Contains(string(body), "own hand")):
					t.Errorf("%s answered %d %s after %d proofs and %d acts, want 403 and nothing proved",
						route.pattern, code, body, proved, acted)
				case !tc.refused && (code != http.StatusAccepted || acted != 1):
					t.Errorf("%s answered the owner's own hand %d %s after %d acts, want 202 and one", route.pattern,
						code, body, acted)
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

	ws.fakeWorkspaces.mu.Lock()
	given := len(ws.created)
	ws.fakeWorkspaces.mu.Unlock()

	if recorded != 1 || given != 0 {
		t.Errorf("another client's create recorded %d asks and gave %d tasks, want it recorded alone", recorded, given)
	}

	// THE OWNER'S OWN HAND'S CREATE GIVES ITS PROMPT, recording nothing to confirm.
	own := asking(backend())

	if _, refused := workspacesAPI(t, own).Workspaces().Create(t.Context(), billetCLI(t),
		api.CreateWorkspaceRequest{Repository: "acme/api", Name: "w", Prompt: "Fix it."}); refused != nil {
		t.Fatalf("billet's command line's create with a prompt: %+v", refused)
	}

	own.amu.Lock()
	recorded = len(own.createdFor)
	own.amu.Unlock()

	own.fakeWorkspaces.mu.Lock()
	created := append([]string(nil), own.created...)
	own.fakeWorkspaces.mu.Unlock()

	if recorded != 0 || len(created) != 1 || !strings.Contains(created[0], "task=auto:Fix it.") {
		t.Errorf("billet's command line's create recorded %d asks and created %v, want its task given", recorded,
			created)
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

			// IN AUTO, AND IN acceptEdits, WHOSE AGENT ALSO WORKS WITH NOBODY THERE.
			edits := strings.Replace(create, `"prompt":"Fix it.",`, `"prompt":"Fix it.","permission_mode":"acceptEdits",`, 1)

			for i, body := range []string{create, edits} {
				if code, answer := send(t, a, g, http.MethodPost, "/api/v1/schedules", "/api/v1/schedules", body); code !=
					http.StatusCreated || len(f.created) != i+1 || f.created[i].Paused != tc.refused {
					t.Errorf("a create %s answered %d %s, created %+v, want it paused %t", body, code, answer, f.created,
						tc.refused)
				}
			}

			if len(f.created) == 2 && f.created[1].PermissionMode != schedule.PermissionAcceptEdits {
				t.Fatalf("the second create is in %s, want acceptEdits", f.created[1].PermissionMode)
			}

			s := f.rows[scheduleID(1)]
			s.PermissionMode, s.PausedAt = schedule.PermissionAuto, now
			f.rows[scheduleID(1)] = s

			for _, act := range []struct {
				method, pattern, path, body string
				ok                          int
			}{
				{http.MethodPost, "/api/v1/schedules/{id}/run", mine + "/run", "", http.StatusAccepted},
				{http.MethodPatch, "/api/v1/schedules/{id}", mine, `{"permission_mode":"bypassPermissions"}`,
					http.StatusOK},
				{http.MethodPatch, "/api/v1/schedules/{id}", mine, `{"paused":false}`, http.StatusOK},
			} {
				code, body := send(t, a, g, act.method, act.pattern, act.path, act.body)

				want := act.ok
				if tc.refused {
					want = http.StatusForbidden
				}

				if code != want {
					t.Errorf("%s %s %s answered %d %s, want %d", act.method, act.path, act.body, code, body, want)
				}
			}

			f.mu.Lock()
			after := f.rows[scheduleID(1)]
			f.mu.Unlock()

			if after.Paused() != tc.refused || (after.PermissionMode == schedule.PermissionBypass) == tc.refused {
				t.Errorf("the schedule is paused %t in %s, want it changed only by the owner's own hand", after.Paused(),
					after.PermissionMode)
			}
		})
	}
}

// A RECOVERY BY ANOTHER CLIENT THAN THE OWNER'S OWN HAND ACKNOWLEDGES WHAT IT GIVES UP (#1770): a
// token minted to another client (a connector holding one for the API beside its MCP one) is refused
// without acknowledge_loss before anything is asked, and recorded with it; billet's command line's
// token and a session recover without it, as billet ws and the app do.
func TestARecoveryByAnotherClientAcknowledgesItsLoss(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		as      func(*testing.T) *webauth.Grant
		body    string
		refused bool
	}{
		"another client's token, unacknowledged":       {as: anotherClient, refused: true},
		"another client's token, acknowledged falsely": {as: anotherClient, body: `{"acknowledge_loss":false}`, refused: true},
		"another client's token, acknowledged":         {as: anotherClient, body: `{"acknowledge_loss":true}`},
		"billet's command line's token":                {as: billetCLI},
		"a session":                                    {as: theOwner},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ws := backend()

			code, body := send(t, workspacesAPI(t, ws), tc.as(t), http.MethodPost, "/api/v1/workspaces/{id}/recover",
				"/api/v1/workspaces/"+wsID(1)+"/recover", tc.body)

			ws.mu.Lock()
			asked := slices.Clone(ws.requests)
			ws.mu.Unlock()

			switch {
			case tc.refused && (code != http.StatusBadRequest || len(asked) != 0 ||
				!strings.Contains(string(body), "acknowledge_loss")):
				t.Errorf("answered %d %s after asking %q, want 400 naming acknowledge_loss and nothing asked", code,
					body, asked)
			case !tc.refused && (code != http.StatusAccepted || len(asked) != 1 ||
				!strings.HasPrefix(asked[0], "recover ")):
				t.Errorf("answered %d %s after asking %q, want 202 and the recovery asked", code, body, asked)
			}
		})
	}
}
