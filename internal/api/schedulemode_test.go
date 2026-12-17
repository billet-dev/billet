package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/schedule"
)

// A SCHEDULE IS CREATED IN AUTO WHERE NO MODE IS NAMED, AND NEVER SAVED IN THE DEFAULT AGAIN (#1321):
// a create or an edit naming the default is refused before the backend is asked; a schedule saved in
// it before still pauses, and says its runs are refused until it is saved in another mode. One in
// auto that is paused says it awaits its owner's confirmation; no other says so.
func TestAScheduleIsNeverSavedInTheDefaultModeAgain(t *testing.T) {
	t.Parallel()

	f := newFakeSchedules()
	a := schedulesAPI(t, f)
	g := person(t, "")

	plain := `{"name":"nightly-2","repository":"acme/api","prompt":"Fix it.",` +
		`"rule":{"interval":2,"unit":"week","days":["monday","friday"],"at":"09:30"}}`

	if code, body := send(t, a, g, http.MethodPost, "/api/v1/schedules", "/api/v1/schedules", plain); code !=
		http.StatusCreated || len(f.created) != 1 || f.created[0].PermissionMode != schedule.PermissionAuto {
		t.Fatalf("a schedule naming no mode answered %d %s, created %+v, want it in auto", code, body, f.created)
	}

	withDefault := `{"name":"nightly-3","repository":"acme/api","prompt":"Fix it.","permission_mode":"default",` +
		`"rule":{"interval":2,"unit":"week","days":["monday","friday"],"at":"09:30"}}`

	if code, body := send(t, a, g, http.MethodPost, "/api/v1/schedules", "/api/v1/schedules", withDefault); code !=
		http.StatusBadRequest || len(f.created) != 1 ||
		!strings.Contains(string(body), "auto, acceptEdits or bypassPermissions") {
		t.Errorf("a schedule in the default mode answered %d %s, created %d, want 400 and nothing asked", code, body,
			len(f.created))
	}

	mine := "/api/v1/schedules/" + scheduleID(1)

	if code, body := send(t, a, g, http.MethodPatch, "/api/v1/schedules/{id}", mine,
		`{"permission_mode":"default"}`); code != http.StatusBadRequest ||
		!strings.Contains(string(body), "auto, acceptEdits or bypassPermissions") {
		t.Errorf("an edit to the default mode answered %d %s, want 400", code, body)
	}

	// SAVED IN THE DEFAULT BEFORE: it still pauses, and says its runs are refused until it is saved.
	code, body := send(t, a, g, http.MethodPatch, "/api/v1/schedules/{id}", mine, `{"paused":true}`)

	var paused api.ScheduleResponse
	if err := json.Unmarshal(body, &paused); err != nil || code != http.StatusOK || !paused.Paused ||
		string(paused.PermissionMode) != string(schedule.PermissionDefault) || paused.PermissionNote != schedule.DefaultModeNote ||
		paused.Confirmation != "" {
		t.Errorf("pausing a schedule saved in the default answered %d %s, want paused, its note said", code, body)
	}

	// SAVED IN AUTO, still paused: its note is gone, and it says it awaits its owner's confirmation.
	code, body = send(t, a, g, http.MethodPatch, "/api/v1/schedules/{id}", mine, `{"permission_mode":"auto"}`)

	var saved api.ScheduleResponse
	if err := json.Unmarshal(body, &saved); err != nil || code != http.StatusOK ||
		string(saved.PermissionMode) != string(schedule.PermissionAuto) || saved.PermissionNote != "" ||
		saved.Confirmation != api.AwaitingConfirmation(saved.Name) {
		t.Errorf("saving it in auto answered %d %s, want auto and no note", code, body)
	}
}
