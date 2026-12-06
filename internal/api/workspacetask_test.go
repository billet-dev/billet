package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// A CREATE CARRIES ITS TASK TO THE BACKEND IN AN EXPLICIT MODE, AUTO WHEN NONE IS NAMED (#519),
// and every create the plane may not run is refused before the backend is asked: a mode
// without a task, a task beside a resumed conversation, an empty or over-long task, and a mode
// a schedule may not be saved in.
func TestACreateCarriesItsTask(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		body    string
		words   string
		status  int
		created string
	}{
		"a task, auto by default": {body: `{"repository":"acme/api","name":"w","prompt":"Fix the test."}`,
			status: http.StatusAccepted, created: "task=auto:Fix the test."},
		"a task in a mode": {body: `{"repository":"acme/api","name":"w","prompt":"Fix it.",` +
			`"permission_mode":"acceptEdits"}`, status: http.StatusAccepted, created: "task=acceptEdits:Fix it."},
		"no task": {body: `{"repository":"acme/api","name":"w"}`, status: http.StatusAccepted},
		"a mode without a task": {body: `{"repository":"acme/api","name":"w","permission_mode":"auto"}`, words: "only beside a prompt",
			status: http.StatusBadRequest},
		"a task beside a resume": {body: `{"name":"w","prompt":"Fix it.",` +
			`"resume":"11111111-2222-4333-8444-555555555555"}`, status: http.StatusBadRequest, words: "give one or the other"},
		"an empty task": {body: `{"repository":"acme/api","name":"w","prompt":"   "}`, words: "a prompt is required",
			status: http.StatusBadRequest},
		"a task past its bound": {body: `{"repository":"acme/api","name":"w","prompt":"` +
			strings.Repeat("x", 8<<10+1) + `"}`, status: http.StatusBadRequest, words: "at most 8192 bytes"},
		"the agent's default mode": {body: `{"repository":"acme/api","name":"w","prompt":"Fix it.",` +
			`"permission_mode":"default"}`, status: http.StatusBadRequest, words: "auto, acceptEdits or bypassPermissions"},
		"a mode nobody has": {body: `{"repository":"acme/api","name":"w","prompt":"Fix it.",` +
			`"permission_mode":"yolo"}`, status: http.StatusBadRequest, words: "auto, acceptEdits or bypassPermissions"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ws := backend()
			code, raw := send(t, workspacesAPI(t, ws), person(t, ""), http.MethodPost, "/api/v1/workspaces",
				"/api/v1/workspaces", tc.body)
			if code != tc.status {
				t.Fatalf("%d, want %d: %s", code, tc.status, raw)
			}

			if tc.status != http.StatusAccepted {
				var refusal struct {
					Error struct{ Code, Message string } `json:"error"`
				}
				if err := json.Unmarshal(raw, &refusal); err != nil || refusal.Error.Code != "bad_request" ||
					!strings.Contains(refusal.Error.Message, tc.words) || len(ws.created) != 0 {
					t.Errorf("a refused create: %s, the backend asked %q", raw, ws.created)
				}

				return
			}

			if len(ws.created) != 1 || strings.Contains(ws.created[0], "task=") != (tc.created != "") ||
				(tc.created != "" && !strings.HasSuffix(ws.created[0], tc.created)) {
				t.Errorf("the backend was asked %q, want a create ending %q", ws.created, tc.created)
			}
		})
	}
}
