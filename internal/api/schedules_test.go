package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/openapi"
	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/webauth"
)

// fakeSchedules is the schedules backend, in memory: octocat (1001) holds one, hubot (2002)
// another.
type fakeSchedules struct {
	mu      sync.Mutex
	rows    map[string]schedule.Schedule
	runs    map[string]schedule.Run
	created []api.ScheduleCreate
	// edits are the grants each edit was handed, in order (#1656).
	edits []schedule.Attribution
	full  bool
	// goldenTooOld is what GoldenTooOld answers of every schedule.
	goldenTooOld bool
	// held is what Held answers of every schedule.
	held []string
	// noSealingKey is what NoSealingKey answers, and sealingAsked how often it was asked.
	noSealingKey bool
	sealingAsked int
	// ranBy are the grants each run asked now was handed, in order (#1421).
	ranBy []schedule.Attribution
	// runRefused is what RunNow answers, when set.
	runRefused error
}

func scheduleID(n int) string { return strings.Repeat("a", 31) + string(rune('0'+n)) }

func newFakeSchedules() *fakeSchedules {
	rule := schedule.Rule{Interval: 1, Unit: schedule.UnitDay, Days: schedule.Weekdays, At: 9 * 60}

	return &fakeSchedules{
		rows: map[string]schedule.Schedule{
			scheduleID(1): {ID: scheduleID(1), OwnerID: 1001, Owner: "octocat", Repository: "acme/api",
				Name: "nightly", Prompt: "Fix it.", Agent: schedule.AgentClaudeCode,
				PermissionMode: schedule.PermissionDefault, TimeLimit: time.Hour, End: schedule.EndDestroy, Rule: rule,
				Timezone: "UTC", NextSlot: now.Add(14 * time.Hour), CreatedAt: now, UpdatedAt: now},
			scheduleID(2): {ID: scheduleID(2), OwnerID: 2002, Owner: "hubot", Repository: "acme/api",
				Name: "theirs", Prompt: "Theirs.", Agent: schedule.AgentClaudeCode,
				PermissionMode: schedule.PermissionBypass, TimeLimit: time.Hour, End: schedule.EndKeep, Rule: rule,
				Timezone: "UTC", CreatedAt: now, UpdatedAt: now},
		},
		runs: map[string]schedule.Run{
			scheduleID(5): {ID: scheduleID(5), ScheduleID: scheduleID(1), State: schedule.RunEnded,
				Outcome: schedule.OutcomeFinished, WorkspaceName: "nightly-20261203-0900", PRNumber: 42,
				Slot: now, CreatedAt: now},
			// ANOTHER'S SCHEDULE'S RUN, which the fake's Runs lists beside the owner's, as a
			// backend that ignored the schedule asked would.
			scheduleID(7): {ID: scheduleID(7), ScheduleID: scheduleID(2), State: schedule.RunEnded,
				Outcome: schedule.OutcomeFinished, WorkspaceName: "theirs-20261203-0900", Slot: now, CreatedAt: now},
		},
	}
}

func (f *fakeSchedules) Create(_ context.Context, owner api.WorkspaceOwner, req api.ScheduleCreate) (
	schedule.Schedule, error,
) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.full {
		return schedule.Schedule{}, &schedule.Exceeded{Which: schedule.QuotaSchedules, Limit: 10}
	}

	f.created = append(f.created, req)
	s := schedule.Schedule{ID: scheduleID(3), OwnerID: owner.ID, Owner: owner.Login, Repository: req.Repository,
		Name: req.Name, Prompt: req.Prompt, Agent: req.Agent, PermissionMode: req.PermissionMode,
		TimeLimit: req.TimeLimit, End: req.End, Rule: req.Rule, Timezone: "UTC", NextSlot: now.Add(time.Hour),
		CreatedAt: now, UpdatedAt: now, MadeBy: req.By, ChangedBy: req.By}
	f.rows[s.ID] = s

	return s, nil
}

func (f *fakeSchedules) Schedule(_ context.Context, id string) (schedule.Schedule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	s, ok := f.rows[id]
	if !ok {
		return schedule.Schedule{}, alloc.ErrScheduleNotFound
	}

	return s, nil
}

func (f *fakeSchedules) SchedulesOf(context.Context, int64, bool) ([]schedule.Schedule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]schedule.Schedule, 0, len(f.rows))
	for id := range f.rows {
		out = append(out, f.rows[id])
	}

	return out, nil
}

func (f *fakeSchedules) Edit(_ context.Context, id string, _ int64, by schedule.Attribution,
	edit func(*schedule.Schedule) error) (
	schedule.Schedule, error,
) {
	f.mu.Lock()
	defer f.mu.Unlock()

	s := f.rows[id]
	if err := edit(&s); err != nil {
		return schedule.Schedule{}, err
	}

	f.edits = append(f.edits, by)
	s.ChangedBy = by
	f.rows[id] = s

	return s, nil
}

func (f *fakeSchedules) RunNow(_ context.Context, id string, by schedule.Attribution, guard func(schedule.Schedule) error) (schedule.Run,
	error,
) {
	f.mu.Lock()
	f.ranBy = append(f.ranBy, by)
	refused := f.runRefused
	f.mu.Unlock()
	if refused != nil {
		return schedule.Run{}, refused
	}

	if guard != nil {
		f.mu.Lock()
		s := f.rows[id]
		f.mu.Unlock()

		if err := guard(s); err != nil {
			return schedule.Run{}, err
		}
	}

	return schedule.Run{ID: scheduleID(6), ScheduleID: id, Manual: true, State: schedule.RunFiring, Slot: now,
		CreatedAt: now}, nil
}

func (f *fakeSchedules) Runs(_ context.Context, scheduleID string, _ int) ([]schedule.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []schedule.Run

	for id := range f.runs {
		out = append(out, f.runs[id])
	}

	return out, nil
}

func (f *fakeSchedules) Run(_ context.Context, id string) (schedule.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	r, ok := f.runs[id]
	if !ok {
		return schedule.Run{}, alloc.ErrScheduleRunNotFound
	}

	return r, nil
}

func (f *fakeSchedules) Timezone() string { return "UTC" }

func (f *fakeSchedules) Held(context.Context, *schedule.Schedule) []string { return f.held }

func (f *fakeSchedules) GoldenTooOld(context.Context, *schedule.Schedule) bool { return f.goldenTooOld }

// NoSealingKey answers noSealingKey, counting each time it is asked.
func (f *fakeSchedules) NoSealingKey(context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.sealingAsked++

	return f.noSealingKey
}

func schedulesAPI(t *testing.T, s api.Schedules) *api.API {
	t.Helper()

	a, err := api.New(&fakeJobs{}, backend(), nil, nil, func() time.Time { return now }, api.WithSchedules(s))
	if err != nil {
		t.Fatal(err)
	}

	return a
}

// A SCHEDULE IS ITS OWNER'S (#1321): the caller lists and reads their own, with its next run
// in the editor's words and the default mode's note; another's, read, changed or fired, is a
// schedule that does not exist, as is a run of another's.
func TestAScheduleIsItsOwners(t *testing.T) {
	t.Parallel()

	f := newFakeSchedules()
	a := schedulesAPI(t, f)
	g := person(t, "")

	code, body := send(t, a, g, http.MethodGet, "/api/v1/schedules", "/api/v1/schedules", "")

	var list api.ScheduleList
	if err := json.Unmarshal(body, &list); err != nil || code != http.StatusOK || len(list.Schedules) != 1 ||
		list.Schedules[0].Name != "nightly" || list.Schedules[0].NextRunIn != "in 14 hours" ||
		list.Schedules[0].PermissionNote == "" || list.Schedules[0].Description != "Every 1 day on weekdays at 9:00 AM" {
		t.Fatalf("the list answered %d %s", code, body)
	}

	for name, c := range map[string]struct{ method, pattern, target, body string }{
		"read":    {http.MethodGet, "/api/v1/schedules/{id}", "/api/v1/schedules/" + scheduleID(2), ""},
		"changed": {http.MethodPatch, "/api/v1/schedules/{id}", "/api/v1/schedules/" + scheduleID(2), `{"paused":true}`},
		"deleted": {http.MethodDelete, "/api/v1/schedules/{id}", "/api/v1/schedules/" + scheduleID(2), ""},
		"fired":   {http.MethodPost, "/api/v1/schedules/{id}/run", "/api/v1/schedules/" + scheduleID(2) + "/run", ""},
		"its runs": {http.MethodGet, "/api/v1/schedules/{id}/runs",
			"/api/v1/schedules/" + scheduleID(2) + "/runs", ""},
		"a run of another schedule": {http.MethodGet, "/api/v1/schedules/{id}/runs/{run}",
			"/api/v1/schedules/" + scheduleID(1) + "/runs/" + scheduleID(7), ""},
	} {
		if code, body := send(t, a, g, c.method, c.pattern, c.target, c.body); code != http.StatusNotFound {
			t.Errorf("another's schedule %s answered %d %s, want 404", name, code, body)
		}
	}

	if f.rows[scheduleID(2)].Paused() || f.rows[scheduleID(2)].Deleted() {
		t.Error("another's schedule was changed")
	}
}

// A RUN ASKED NOW PAST ITS OWNER'S RATE ANSWERS 429 WITH A RETRY-AFTER THE DOCUMENT DESCRIBES (#1244), in
// whole seconds rounded up. Only the bound on runs asked now refuses the call; a run past the owner's other
// quotas is recorded refused and answered 202.
func TestARunAskedPastItsRateSaysWhenToAskAgain(t *testing.T) {
	t.Parallel()

	f := newFakeSchedules()
	a := schedulesAPI(t, f)
	g := person(t, "")
	mine := "/api/v1/schedules/" + scheduleID(1) + "/run"

	for _, c := range []struct {
		refused *schedule.Exceeded
		retry   string
	}{
		{&schedule.Exceeded{Which: schedule.QuotaRunsNow, Limit: schedule.RunsNowPerMinute,
			RetryAfter: 1500 * time.Millisecond}, "2"},
		{&schedule.Exceeded{Which: schedule.QuotaRunsNow, Limit: schedule.RunsNowPerMinute,
			RetryAfter: 59 * time.Second}, "59"},
	} {
		f.mu.Lock()
		f.runRefused = c.refused
		f.mu.Unlock()

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, mine, http.NoBody)
		req = req.WithContext(webauth.WithGrant(req.Context(), g))
		rec := httptest.NewRecorder()
		a.ServeHTTP(rec, req)

		if err := openapi.Validate(schema(t), http.MethodPost, "/api/v1/schedules/{id}/run", rec.Code,
			rec.Body.Bytes()); err != nil {
			t.Errorf("%s: the answer is not the document's: %v", c.refused.Which, err)
		}
		if err := openapi.ValidateHeaders(schema(t), http.MethodPost, "/api/v1/schedules/{id}/run", rec.Code,
			rec.Result().Header); err != nil {
			t.Errorf("%s: the answer's headers are not the document's: %v", c.refused.Which, err)
		}
		if got := rec.Result().Header.Get("Retry-After"); rec.Code != http.StatusTooManyRequests || got != c.retry {
			t.Errorf("%s answered %d, Retry-After %q; want 429 and %q", c.refused.Which, rec.Code, got, c.retry)
		}
	}
}

// A SCHEDULE IS RECORDED ONLY AS ITS RULES ALLOW, refused before the backend is asked, and an
// owner's quota answers 429 naming it.
func TestAScheduleIsRecordedOnlyAsItsRulesAllow(t *testing.T) {
	t.Parallel()

	good := `{"name":"nightly-2","repository":"acme/api","prompt":"Fix it.","permission_mode":"acceptEdits",` +
		`"rule":{"interval":2,"unit":"week","days":["monday","friday"],"at":"09:30"}}`

	f := newFakeSchedules()
	a := schedulesAPI(t, f)
	g := person(t, "")

	code, body := send(t, a, g, http.MethodPost, "/api/v1/schedules", "/api/v1/schedules", good)
	if code != http.StatusCreated || len(f.created) != 1 ||
		f.created[0].Rule != (schedule.Rule{Interval: 2, Unit: schedule.UnitWeek,
			Days: schedule.Monday | schedule.Friday, At: 570}) || f.created[0].TimeLimit != time.Hour ||
		f.created[0].End != schedule.EndDestroy || f.created[0].MaxSuspended != 0 {
		t.Fatalf("a good schedule answered %d %s, asked %+v", code, body, f.created)
	}

	for name, bad := range map[string]string{
		"a rule every 13":      strings.Replace(good, `"interval":2`, `"interval":13`, 1),
		"a quarter past":       strings.Replace(good, `"09:30"`, `"09:15"`, 1),
		"a day that is none":   strings.Replace(good, `"friday"`, `"funday"`, 1),
		"a blank prompt":       strings.Replace(good, `"Fix it."`, `"  "`, 1),
		"an agent that is not": strings.Replace(good, `"prompt"`, `"agent":"codex","prompt"`, 1),
		"a mode that is not":   strings.Replace(good, `"acceptEdits"`, `"plan"`, 1),
		"a name with capitals": strings.Replace(good, `"nightly-2"`, `"Nightly"`, 1),
		"a ref git refuses":    strings.Replace(good, `"prompt"`, `"ref":"a..b","prompt"`, 1),
		"an unknown member":    strings.Replace(good, `"prompt"`, `"cron":"* * * * *","prompt"`, 1),
		"no suspended held":    strings.Replace(good, `"prompt"`, `"max_suspended":-1,"prompt"`, 1),
	} {
		if code, body := send(t, a, g, http.MethodPost, "/api/v1/schedules", "/api/v1/schedules", bad); code !=
			http.StatusBadRequest {
			t.Errorf("%s answered %d %s, want 400", name, code, body)
		}
	}

	// A CLOSED WORD A REQUEST NAMES WRONGLY IS REFUSED BY THE SCHEDULE'S OWN RULE, which names it (#2111): never
	// by the decoder of a body its typed members now read.
	for word, bad := range map[string]string{
		"funday": strings.Replace(good, `"friday"`, `"funday"`, 1),
		"codex":  strings.Replace(good, `"prompt"`, `"agent":"codex","prompt"`, 1),
		"plan":   strings.Replace(good, `"acceptEdits"`, `"plan"`, 1),
	} {
		if code, body := send(t, a, g, http.MethodPost, "/api/v1/schedules", "/api/v1/schedules", bad); code !=
			http.StatusBadRequest || !strings.Contains(string(body), word) {
			t.Errorf("a request naming %q answered %d %s, want 400 naming it", word, code, body)
		}
	}

	if len(f.created) != 1 {
		t.Errorf("a refused schedule reached the backend: %+v", f.created)
	}

	f.full = true

	code, body = send(t, a, g, http.MethodPost, "/api/v1/schedules", "/api/v1/schedules", good)

	var refused api.ErrorResponse
	if err := json.Unmarshal(body, &refused); err != nil || code != http.StatusTooManyRequests ||
		refused.Error.Quota != schedule.QuotaSchedules {
		t.Errorf("a schedule past its owner's quota answered %d %s, want 429 naming the schedules quota", code, body)
	}
}

// A SCHEDULE'S OWNER PAUSES IT, FIRES IT NOW AND READS ITS RUNS: each run with its session's
// title, where claude.ai/code lists it.
func TestAnOwnerPausesFiresAndReadsTheirSchedule(t *testing.T) {
	t.Parallel()

	f := newFakeSchedules()
	a := schedulesAPI(t, f)
	g := person(t, "")
	mine := "/api/v1/schedules/" + scheduleID(1)

	code, body := send(t, a, g, http.MethodPatch, "/api/v1/schedules/{id}", mine, `{"paused":true}`)

	var paused api.ScheduleResponse
	if err := json.Unmarshal(body, &paused); err != nil || code != http.StatusOK || !paused.Paused ||
		paused.NextRunAt != "" {
		t.Errorf("pausing answered %d %s, want paused with no next run", code, body)
	}

	if code, body := send(t, a, g, http.MethodPost, "/api/v1/schedules/{id}/run", mine+"/run", ""); code !=
		http.StatusAccepted {
		t.Errorf("firing it now answered %d %s", code, body)
	}

	code, body = send(t, a, g, http.MethodGet, "/api/v1/schedules/{id}/runs", mine+"/runs", "")

	var runs api.RunList
	if err := json.Unmarshal(body, &runs); err != nil || code != http.StatusOK || len(runs.Runs) != 1 ||
		runs.Runs[0].SessionTitle != "nightly-20261203-0900" || runs.Runs[0].SessionURL != "https://claude.ai/code" ||
		runs.Runs[0].PRNumber != 42 {
		t.Errorf("its runs answered %d %s", code, body)
	}

	if code, body := send(t, a, g, http.MethodGet, "/api/v1/schedules/{id}/runs/{run}",
		mine+"/runs/"+scheduleID(5), ""); code != http.StatusOK {
		t.Errorf("one of its runs answered %d %s", code, body)
	}
}

// AN EDGE THAT OFFERS NO SCHEDULES SAYS SO, to everyone alike.
func TestAnEdgeWithoutSchedulesSaysSo(t *testing.T) {
	t.Parallel()

	if code, body := send(t, workspacesAPI(t, backend()), person(t, ""), http.MethodGet, "/api/v1/schedules",
		"/api/v1/schedules", ""); code != http.StatusNotImplemented {
		t.Errorf("an edge without schedules answered %d %s, want 501", code, body)
	}
}

// A SCHEDULE'S CAP OF SUSPENDED WORKSPACES IS ITS OWNER'S TO SET (#1429): given, it reaches the backend
// as given; absent, it is two; an edit changes it, a cap below one refused.
func TestASchedulesSuspendedCapIsItsOwnersToSet(t *testing.T) {
	t.Parallel()

	f := newFakeSchedules()
	a := schedulesAPI(t, f)
	g := person(t, "")

	body := `{"name":"nightly-3","repository":"acme/api","prompt":"Fix it.","permission_mode":"acceptEdits",` +
		`"max_suspended":5,"rule":{"interval":1,"unit":"day","days":["monday"],"at":"09:00"}}`

	if code, out := send(t, a, g, http.MethodPost, "/api/v1/schedules", "/api/v1/schedules", body); code !=
		http.StatusCreated || len(f.created) != 1 || f.created[0].MaxSuspended != 5 {
		t.Fatalf("a schedule holding 5 suspended answered %d %s, asked %+v", code, out, f.created)
	}

	mine := "/api/v1/schedules/" + scheduleID(1)

	if code, out := send(t, a, g, http.MethodPatch, "/api/v1/schedules/{id}", mine, `{"max_suspended":4}`); code !=
		http.StatusOK || f.rows[scheduleID(1)].MaxSuspended != 4 {
		t.Errorf("an edit to 4 answered %d %s, the schedule holding %d", code, out, f.rows[scheduleID(1)].MaxSuspended)
	}

	if code, out := send(t, a, g, http.MethodPatch, "/api/v1/schedules/{id}", mine, `{"max_suspended":0}`); code !=
		http.StatusBadRequest || f.rows[scheduleID(1)].MaxSuspended != 4 {
		t.Errorf("an edit to 0 answered %d %s, the schedule holding %d; want refused, 4 kept", code, out,
			f.rows[scheduleID(1)].MaxSuspended)
	}
}

// A RUN WHOSE SUSPEND IS REFUSED SAYS THE DEPLOYMENT HOLDS NO SEALING KEY WHERE IT HOLDS NONE (#1459):
// in the list of runs and in one run alike, asked of the ledger once for the list, only for a refused
// suspend, and said nowhere where the ledger holds one or cannot tell.
func TestARefusedSuspendNamesAMissingSealingKey(t *testing.T) {
	t.Parallel()

	for _, missing := range []bool{true, false} {
		f := newFakeSchedules()
		f.noSealingKey = missing

		refused := func(n int) schedule.Run {
			return schedule.Run{ID: strings.Repeat("c", 31) + strconv.Itoa(n), ScheduleID: scheduleID(1),
				State: schedule.RunEnded, Outcome: schedule.OutcomeTimedOut, Suspension: schedule.SuspensionRefused,
				Slot: now, CreatedAt: now}
		}

		done := refused(3)
		done.Suspension = schedule.SuspensionDone

		f.mu.Lock()
		f.runs[refused(1).ID], f.runs[refused(2).ID], f.runs[done.ID] = refused(1), refused(2), done
		f.mu.Unlock()

		a := schedulesAPI(t, f)
		g := person(t, "")
		mine := "/api/v1/schedules/" + scheduleID(1)

		var want apiwire.SuspensionDetail
		if missing {
			want = api.SuspensionNoSealingKey
		}

		code, body := send(t, a, g, http.MethodGet, "/api/v1/schedules/{id}/runs", mine+"/runs", "")

		var list apiwire.RunList
		if code != http.StatusOK || json.Unmarshal(body, &list) != nil {
			t.Fatalf("missing %t: the runs answered %d %s", missing, code, body)
		}

		judged := 0

		for _, r := range list.Runs {
			if r.ID != refused(1).ID && r.ID != refused(2).ID && r.ID != done.ID {
				continue
			}

			judged++

			wantHere := want
			if string(r.Suspension) != string(schedule.SuspensionRefused) {
				wantHere = ""
			}

			if r.SuspensionDetail != wantHere {
				t.Errorf("missing %t: a run whose suspend is %q says %q, want %q", missing, r.Suspension,
					r.SuspensionDetail, wantHere)
			}
		}

		if judged != 3 {
			t.Fatalf("missing %t: the runs listed %d of the three made", missing, judged)
		}

		if f.sealingAsked != 1 {
			t.Errorf("missing %t: the list asked the ledger %d times, want once", missing, f.sealingAsked)
		}

		code, body = send(t, a, g, http.MethodGet, "/api/v1/schedules/{id}/runs/{run}",
			mine+"/runs/"+refused(1).ID, "")

		var one apiwire.RunResponse
		if code != http.StatusOK || json.Unmarshal(body, &one) != nil || one.SuspensionDetail != want {
			t.Errorf("missing %t: one run answered %d %s, want its detail %q", missing, code, body, want)
		}
	}
}
