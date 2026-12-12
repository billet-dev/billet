package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/webauth"
)

// fakeAlerts is the deployment's alerts as the API reads them. It answers its notices as
// they are, whatever admit says, so the API's own scope is what a test sees hold; and it says
// what it was asked: the bounds, and what admit answered of the repositories it was asked.
type fakeAlerts struct {
	rules    []api.AlertRuleSource
	notices  []api.AlertNoticeSource
	err      error
	asked    int
	admitted map[string]bool
}

func (f *fakeAlerts) Read(_ context.Context, admit func(alloc.JobRepository) bool, notices int) ([]api.AlertRuleSource,
	[]api.AlertNoticeSource, error,
) {
	f.asked = notices
	f.admitted = map[string]bool{}
	for _, repo := range []string{"acme/api", "acme/secret", ""} {
		f.admitted[repo] = admit(provedJob(repo))
	}

	// THE FAKE'S NOTICES ARE OF JOBS PROVED BY idsOf THEIR REPOSITORY, unless a test set their own.
	notes := make([]api.AlertNoticeSource, len(f.notices))
	copy(notes, f.notices)
	for i := range notes {
		if notes[i].Admission == (alloc.JobRepository{}) {
			notes[i].Admission = provedJob(notes[i].Repository)
		}
	}

	return f.rules, notes, f.err
}

func alertsAPI(t *testing.T, al api.Alerts) *api.API {
	t.Helper()

	opts := []api.Option{}
	if al != nil {
		opts = append(opts, api.WithAlerts(al))
	}
	a, err := api.New(&fakeJobs{}, nil, nil, nil, func() time.Time { return now }, opts...)
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}

	return a
}

func alertsOf(t *testing.T, code int, body []byte) api.AlertsResponse {
	t.Helper()

	var out api.AlertsResponse
	if err := json.Unmarshal(body, &out); err != nil || code != http.StatusOK {
		t.Fatalf("%d %v %s", code, err, body)
	}

	return out
}

// A RULE'S MATCH IS SHOWN ONLY WHERE EVERY REPOSITORY IT COULD NAME IS ONE THE CALLER MAY SEE:
// any pattern under an owner they see whole, or the one repository they see that it names
// exactly; never an empty pattern, which names every repository, nor any other pattern. Every rule is
// shown by its name and what it fires on, and a mute past its end is none.
func TestARulesMatchIsShownOnlyWithinTheCallersScope(t *testing.T) {
	t.Parallel()

	var rules []api.AlertRuleSource
	for _, pattern := range []string{"", "acme/api", "ACME/Api", "acme/secret", "acme/*", "widgets/*", "acme/a*",
		"*/api", "acme/ap?", "acme", "acme/api/x", "Widgets/a?", "widget?/x", "/api",
		"widgets", "widgets/a/b"} {
		rules = append(rules, api.AlertRuleSource{Name: "r " + pattern, Match: api.AlertMatch{Repository: pattern,
			Workflow: "ci.yml"}, Conditions: api.AlertConditions{Failed: true, RunningLongerThan: "30m"}})
	}
	rules[1].MutedUntil = now.Add(time.Hour)
	rules[2].MutedUntil = now.Add(-time.Hour)

	g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "octocat"},
		testScope([]string{"widgets"}, []string{"acme/api"}), now.Add(time.Hour))
	t.Cleanup(g.End)

	code, body := get(t, alertsAPI(t, &fakeAlerts{rules: rules}), g, "/api/v1/alerts", "/api/v1/alerts")
	got := alertsOf(t, code, body)

	shown := map[string]bool{}
	for _, r := range got.Rules {
		shown[strings.TrimPrefix(r.Name, "r ")] = r.Match != nil
		if !r.Conditions.Failed || r.Conditions.RunningLongerThan != "30m" {
			t.Errorf("%s fires on %+v; want failed and running past 30m", r.Name, r.Conditions)
		}
	}
	want := map[string]bool{"": false, "acme/api": true, "ACME/Api": true, "acme/secret": false, "acme/*": false,
		"widgets/*": true, "acme/a*": false, "*/api": false, "acme/ap?": false, "acme": false, "acme/api/x": false,
		"Widgets/a?": true, "widget?/x": false, "/api": false, "widgets": false, "widgets/a/b": false}
	if len(got.Rules) != len(want) || fmt.Sprint(shown) != fmt.Sprint(want) {
		t.Errorf("matches shown = %v\nwant           %v", shown, want)
	}
	if got.Rules[1].MutedUntil != now.Add(time.Hour).Format(time.RFC3339) || got.Rules[2].MutedUntil != "" ||
		got.Rules[0].MutedUntil != "" {
		t.Errorf("mutes = %q %q %q; want the one ahead alone", got.Rules[0].MutedUntil, got.Rules[1].MutedUntil,
			got.Rules[2].MutedUntil)
	}
}

// A NOTICE IS SHOWN ONLY ABOUT A JOB THE CALLER MAY SEE, once for every destination it was owed
// to, in the worst state of them, newest first, nothing of where it went or why it failed.
func TestNoticesAreOnlyOfJobsTheCallerMaySee(t *testing.T) {
	t.Parallel()

	at := func(m int) time.Time { return now.Add(time.Duration(-m) * time.Minute) }
	notices := []api.AlertNoticeSource{
		{Rule: "r", Lease: lease(1), Condition: "failed", State: "pending", Repository: "acme/api", CreatedAt: at(1),
			HeldUntil: at(-20)},
		{Rule: "r", Lease: lease(1), Condition: "failed", State: "delivered", Repository: "acme/api", CreatedAt: at(1),
			SettledAt: at(0), HeldUntil: at(-20)},
		{Rule: "r", Lease: lease(2), Condition: "failed", State: "delivered", Repository: "acme/secret", CreatedAt: at(2),
			HeldUntil: at(-30)},
		{Rule: "r", Lease: lease(3), Condition: "failed", State: "delivered", Repository: "", CreatedAt: at(3)},
		{Rule: "r", Lease: lease(4), Condition: "waited", State: "delivered", Repository: "acme/api", CreatedAt: at(4),
			SettledAt: at(4)},
		// THE HOLD ON A LATER ROW of a notice is its job's all the same.
		{Rule: "r", Lease: lease(4), Condition: "waited", State: "failed", Repository: "acme/api", CreatedAt: at(5),
			SettledAt: at(3), HeldUntil: at(-25)},
		{Rule: "q", Lease: lease(5), Condition: "failed", State: "delivered", Repository: "ACME/api", CreatedAt: at(6),
			SettledAt: at(5)},
		{Rule: "q", Lease: lease(5), Condition: "failed", State: "delivered", Repository: "ACME/api", CreatedAt: at(6),
			SettledAt: at(2)},
	}
	al := &fakeAlerts{notices: notices}
	code, body := get(t, alertsAPI(t, al), grantFor(t, "acme/api"), "/api/v1/alerts", "/api/v1/alerts")
	got := alertsOf(t, code, body)

	want := []api.AlertNotice{
		{Rule: "r", Lease: lease(1), Condition: "failed", State: "pending", At: at(1).Format(time.RFC3339),
			HeldUntil: at(-20).Format(time.RFC3339)},
		{Rule: "r", Lease: lease(4), Condition: "waited", State: "failed", At: at(5).Format(time.RFC3339),
			SettledAt: at(3).Format(time.RFC3339), HeldUntil: at(-25).Format(time.RFC3339)},
		{Rule: "q", Lease: lease(5), Condition: "failed", State: "delivered", At: at(6).Format(time.RFC3339),
			SettledAt: at(2).Format(time.RFC3339)},
	}
	if fmt.Sprintf("%+v", got.Notices) != fmt.Sprintf("%+v", want) {
		t.Errorf("notices = %+v\nwant      %+v", got.Notices, want)
	}
	if al.asked != 100 {
		t.Errorf("asked for %d notices; want 100", al.asked)
	}
	if !al.admitted["acme/api"] || al.admitted["acme/secret"] || al.admitted[""] {
		t.Errorf("the read admitted %v; want acme/api alone, the caller's scope", al.admitted)
	}
	if strings.Contains(string(body), `"read"`) {
		t.Errorf("the answer says how many notices were read, which is every repository's: %s", body)
	}
	for _, l := range []string{lease(2), lease(3), "oncall", "slack", at(-30).Format(time.RFC3339)} {
		if strings.Contains(string(body), l) {
			t.Errorf("the answer names %s", l)
		}
	}
}

// AT MOST A HUNDRED NOTICES ARE NAMED, the newest, each counted once whatever its destinations.
func TestAtMostAHundredNoticesAreNamed(t *testing.T) {
	t.Parallel()

	var notices []api.AlertNoticeSource
	for i := range 150 {
		for range 2 {
			notices = append(notices, api.AlertNoticeSource{Rule: "r", Lease: lease(i), Condition: "failed",
				State: "delivered", Repository: "acme/api", CreatedAt: now.Add(time.Duration(-i) * time.Minute)})
		}
	}
	code, body := get(t, alertsAPI(t, &fakeAlerts{notices: notices}), grantFor(t, "acme/api"), "/api/v1/alerts",
		"/api/v1/alerts")
	got := alertsOf(t, code, body)
	if len(got.Notices) != 100 || got.Notices[0].Lease != lease(0) || got.Notices[99].Lease != lease(99) {
		t.Errorf("%d notices, the first %s and the last %s; want the newest hundred", len(got.Notices),
			got.Notices[0].Lease, got.Notices[len(got.Notices)-1].Lease)
	}
}

// A PERSON READS THE ALERTS AT MOST SIXTY TIMES A MINUTE, every session of theirs together;
// another person reads their own sixty, and the next minute is a new one.
func TestTheAlertsAreReadSixtyTimesAMinute(t *testing.T) {
	t.Parallel()

	at := now
	a, err := api.New(&fakeJobs{}, nil, nil, nil, func() time.Time { return at }, api.WithAlerts(&fakeAlerts{}))
	if err != nil {
		t.Fatal(err)
	}
	person := func(id, session string) *webauth.Grant {
		g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
			Subject: "p" + id, SubjectID: id, SessionID: session}, testScope(nil, []string{"acme/api"}),
			now.Add(time.Hour))
		t.Cleanup(g.End)

		return g
	}

	mona := person("1", lease(901))
	for i := range 60 {
		if code, body := get(t, a, mona, "/api/v1/alerts", "/api/v1/alerts"); code != http.StatusOK {
			t.Fatalf("read %d: %d %s", i+1, code, body)
		}
	}
	if code, body := get(t, a, person("1", lease(902)), "/api/v1/alerts", "/api/v1/alerts"); code !=
		http.StatusTooManyRequests {
		t.Errorf("the 61st read, from another session of the same person: %d %s; want 429", code, body)
	}
	if code, body := get(t, a, person("2", lease(903)), "/api/v1/alerts", "/api/v1/alerts"); code != http.StatusOK {
		t.Errorf("another person's first read: %d %s; want 200", code, body)
	}

	at = at.Add(time.Minute)
	if code, body := get(t, a, mona, "/api/v1/alerts", "/api/v1/alerts"); code != http.StatusOK {
		t.Errorf("a read a minute on: %d %s; want 200", code, body)
	}
}

// THE ALERTS ARE OFFERED WHERE THE DEPLOYMENT NAMES RULES, TAKE NO PARAMETER, AND A READ THAT
// FAILED IS COULD-NOT-TELL, quoting nothing of why.
func TestTheAlertsRefuseWhatTheyCannotAnswer(t *testing.T) {
	t.Parallel()

	g := grantFor(t, "acme/api")
	if code, body := get(t, alertsAPI(t, nil), g, "/api/v1/alerts", "/api/v1/alerts"); code != http.StatusNotImplemented ||
		codeOf(t, body) != api.CodeNotOffered {
		t.Errorf("no rules: %d %s; want 501", code, body)
	}
	if code, body := get(t, alertsAPI(t, &fakeAlerts{}), g, "/api/v1/alerts", "/api/v1/alerts?mute=r"); code !=
		http.StatusBadRequest {
		t.Errorf("a parameter: %d %s; want 400", code, body)
	}
	code, body := get(t, alertsAPI(t, &fakeAlerts{err: errors.New("disk on fire")}), g, "/api/v1/alerts", "/api/v1/alerts")
	if code != http.StatusServiceUnavailable || strings.Contains(string(body), "disk") {
		t.Errorf("a failed read: %d %s; want 503 quoting nothing", code, body)
	}
}
