package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/webauth"
)

// A SCHEDULE IS RECORDED AS MADE AND CHANGED BY THE GRANT ITS CALLER PRESENTED (#1656): its client
// and whether it was its owner's own hand, from the grant and never the request, whose body naming
// a maker is refused as any unknown member is; an edit and a deletion each hand the backend their
// own grant.
func TestAScheduleIsMadeAndChangedByItsCallersGrant(t *testing.T) {
	t.Parallel()

	create := `{"name":"nightly-2","repository":"acme/api","prompt":"Fix it.","permission_mode":"acceptEdits",` +
		`"rule":{"interval":1,"unit":"day","days":["monday"],"at":"09:30"}}`
	mine := "/api/v1/schedules/" + scheduleID(1)

	for name, tc := range map[string]struct {
		as   func(*testing.T) *webauth.Grant
		want schedule.Attribution
	}{
		// AND THE CREDENTIAL IT CAME FROM, whose revocation pauses the schedule (#1421).
		"billet's command line's token": {as: billetCLI, want: schedule.Attribution{Client: webauth.CLIClientID,
			OwnHand: true, Credential: schedule.TokenCredential("tok-" + webauth.CLIClientID)}},
		"a session": {as: theOwner, want: schedule.Attribution{Client: webauth.ClientSession, OwnHand: true,
			Credential: schedule.SessionCredential(lease(999))}},
		"another client's token": {as: anotherClient, want: schedule.Attribution{Client: "billet-client.x",
			Credential: schedule.TokenCredential("tok-billet-client.x")}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFakeSchedules()
			a := schedulesAPI(t, f)
			g := tc.as(t)

			if code, body := send(t, a, g, http.MethodPost, "/api/v1/schedules", "/api/v1/schedules",
				create); code != http.StatusCreated || len(f.created) != 1 || f.created[0].By != tc.want {
				t.Fatalf("a create answered %d %s and recorded %+v; want it made by %+v", code, body, f.created,
					tc.want)
			}

			// A BODY NAMING ITS MAKER is no member a request has.
			forged := strings.Replace(create, `"name":"nightly-2",`,
				`"name":"nightly-3","made_by":{"client":"billet-cli","own_hand":true},`, 1)
			if code, _ := send(t, a, g, http.MethodPost, "/api/v1/schedules", "/api/v1/schedules", forged); code !=
				http.StatusBadRequest || len(f.created) != 1 {
				t.Errorf("a create naming its maker answered %d, recorded %d; want 400 and nothing", code,
					len(f.created))
			}

			// A RUN ASKED NOW is handed the caller's grant too, which the backend holds to its credential
			// (#1421).
			if tc.want.OwnHand {
				code, body := send(t, a, g, http.MethodPost, "/api/v1/schedules/{id}/run", mine+"/run", "")
				if code != http.StatusAccepted || len(f.ranBy) == 0 || f.ranBy[len(f.ranBy)-1] != tc.want {
					t.Errorf("a run now answered %d %s and handed the backend %+v; want %+v", code, body, f.ranBy,
						tc.want)
				}
			}

			for _, act := range []struct{ method, body string }{
				{http.MethodPatch, `{"prompt":"Fix the other one."}`},
				{http.MethodDelete, ""},
			} {
				code, body := send(t, a, g, act.method, "/api/v1/schedules/{id}", mine, act.body)
				if code != http.StatusOK || len(f.edits) == 0 || f.edits[len(f.edits)-1] != tc.want {
					t.Errorf("%s answered %d %s and handed the backend %+v; want %+v", act.method, code, body,
						f.edits, tc.want)
				}
			}
		})
	}
}

// A SCHEDULE'S RECORD IS ANSWERED IN WORDS, LABELLED AS BILLET'S (#1656): a recorded grant with its
// client and whether it was the owner's own hand, and one written before billet kept a record with
// neither, said as not recorded, never as not the owner's own hand.
func TestAScheduleAnswersItsRecordOfWhoMadeAndChangedIt(t *testing.T) {
	t.Parallel()

	f := newFakeSchedules()
	s := f.rows[scheduleID(1)]
	s.MadeBy = schedule.Attribution{Client: "billet-client.x"}
	f.rows[scheduleID(1)] = s

	code, body := send(t, schedulesAPI(t, f), theOwner(t), http.MethodGet, "/api/v1/schedules/{id}",
		"/api/v1/schedules/"+scheduleID(1), "")
	if code != http.StatusOK {
		t.Fatalf("answered %d %s", code, body)
	}

	var got apiwire.ScheduleResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}

	if m := got.MadeBy; !m.Recorded || m.Client != "billet-client.x" || m.OwnHand == nil || *m.OwnHand ||
		m.Description != "through another client's token, not your own hand" {
		t.Errorf("made by %+v", m)
	}

	if c := got.ChangedBy; c.Recorded || c.Client != "" || c.OwnHand != nil ||
		!strings.HasPrefix(c.Description, "not recorded: the schedule was changed before billet recorded") {
		t.Errorf("changed by %+v; want no record", c)
	}

	// ABSENT, NOT FALSE, in the JSON a client reads.
	if !strings.Contains(string(body), `"changed_by":{"recorded":false,"description":`) {
		t.Errorf("an unrecorded grant is answered as %s", body)
	}
}

// EACH GRANT IS SAID IN THE WORDS THE OWNER READS (#1656).
func TestEachRecordedGrantIsSaidInWords(t *testing.T) {
	t.Parallel()

	for client, want := range map[string]string{
		webauth.CLIClientID:       "through billet's command line, your own hand",
		webauth.ClientSession:     "through a browser session, your own hand",
		webauth.ClientIssuer:      "through an issuer's token, not your own hand",
		webauth.ClientApplication: "through an application's key, not your own hand",
		"billet-client.x":         "through another client's token, not your own hand",
	} {
		f := newFakeSchedules()
		s := f.rows[scheduleID(1)]
		s.MadeBy = schedule.Attribution{Client: client,
			OwnHand: client == webauth.CLIClientID || client == webauth.ClientSession}
		f.rows[scheduleID(1)] = s

		_, body := send(t, schedulesAPI(t, f), theOwner(t), http.MethodGet, "/api/v1/schedules/{id}",
			"/api/v1/schedules/"+scheduleID(1), "")

		var got apiwire.ScheduleResponse
		if err := json.Unmarshal(body, &got); err != nil || got.MadeBy.Description != want {
			t.Errorf("%s: said %q (%v), want %q", client, got.MadeBy.Description, err, want)
		}
	}
}

// A TASK'S CONFIRM AND DISCARD HAND THE BACKEND THE GRANT THAT DECIDED IT (#1656), never anything
// the request says.
func TestATasksDecisionCarriesItsGrant(t *testing.T) {
	t.Parallel()

	task := strings.Repeat("ab", 16)

	ws := asking(backend())
	code, body := send(t, workspacesAPI(t, ws), theOwner(t), http.MethodPost,
		"/api/v1/workspaces/{id}/tasks/{task}/confirm", "/api/v1/workspaces/"+wsID(1)+"/tasks/"+task+"/confirm", "")
	if code != http.StatusAccepted {
		t.Fatalf("a confirm answered %d %s", code, body)
	}

	discarding := asking(backend())
	if code, body := send(t, workspacesAPI(t, discarding), anotherClient(t), http.MethodPost,
		"/api/v1/workspaces/{id}/tasks/{task}/discard", "/api/v1/workspaces/"+wsID(1)+"/tasks/"+task+"/discard",
		""); code != http.StatusOK {
		t.Fatalf("a discard answered %d %s", code, body)
	}

	for name, tc := range map[string]struct {
		got  []api.Decider
		want api.Decider
	}{
		"confirm": {ws.deciders, api.Decider{By: "octocat", Client: webauth.ClientSession, OwnHand: true}},
		"discard": {discarding.deciders, api.Decider{By: "octocat", Client: "billet-client.x"}},
	} {
		if len(tc.got) != 1 || tc.got[0] != tc.want {
			t.Errorf("a %s handed the backend %+v; want %+v", name, tc.got, tc.want)
		}
	}
}

// A SCHEDULE A REVOCATION PAUSED SAYS SO, NAMING THE CREDENTIAL (#1421), until its owner resumes it: a
// schedule paused otherwise says nothing of it.
func TestAScheduleARevocationPausedSaysWhich(t *testing.T) {
	t.Parallel()

	f := newFakeSchedules()
	a := schedulesAPI(t, f)
	g := theOwner(t)
	mine := "/api/v1/schedules/" + scheduleID(1)

	read := func() api.ScheduleResponse {
		t.Helper()

		code, body := send(t, a, g, http.MethodGet, "/api/v1/schedules/{id}", mine, "")

		var out api.ScheduleResponse
		if err := json.Unmarshal(body, &out); err != nil || code != http.StatusOK {
			t.Fatalf("GET answered %d %s", code, body)
		}

		return out
	}

	f.mu.Lock()
	s := f.rows[scheduleID(1)]
	s.PausedAt = now
	f.rows[scheduleID(1)] = s
	f.mu.Unlock()

	if got := read(); got.RevocationNote != "" {
		t.Errorf("a schedule paused by its owner says %q, want nothing of a revocation", got.RevocationNote)
	}

	f.mu.Lock()
	s.PausedBy = schedule.TokenCredential("tok-x")
	f.rows[scheduleID(1)] = s
	f.mu.Unlock()

	if got := read(); got.RevocationNote != api.RevokedNote(s.Name, s.PausedBy) ||
		!strings.Contains(got.RevocationNote, "token tok-x") {
		t.Errorf("a schedule a revocation paused says %q, want the token named", got.RevocationNote)
	}
}
