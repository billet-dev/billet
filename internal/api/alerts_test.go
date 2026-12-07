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

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
)

// fakeAlerts is the deployment's alerts as the API reads them.
type fakeAlerts struct {
	rules   []api.AlertRuleSource
	notices []api.AlertNoticeSource
	err     error
	asked   int
}

func (f *fakeAlerts) Read(_ context.Context, notices int) ([]api.AlertRuleSource, []api.AlertNoticeSource, error) {
	f.asked = notices

	return f.rules, f.notices, f.err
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
		webauth.NewScope([]string{"widgets"}, []string{"acme/api"}), now.Add(time.Hour))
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
		{Rule: "r", Lease: lease(1), Condition: "failed", State: "pending", Repository: "acme/api", CreatedAt: at(1)},
		{Rule: "r", Lease: lease(1), Condition: "failed", State: "delivered", Repository: "acme/api", CreatedAt: at(1),
			SettledAt: at(0)},
		{Rule: "r", Lease: lease(2), Condition: "failed", State: "delivered", Repository: "acme/secret", CreatedAt: at(2)},
		{Rule: "r", Lease: lease(3), Condition: "failed", State: "delivered", Repository: "", CreatedAt: at(3)},
		{Rule: "r", Lease: lease(4), Condition: "waited", State: "delivered", Repository: "acme/api", CreatedAt: at(4),
			SettledAt: at(4)},
		{Rule: "r", Lease: lease(4), Condition: "waited", State: "failed", Repository: "acme/api", CreatedAt: at(5),
			SettledAt: at(3)},
		{Rule: "q", Lease: lease(5), Condition: "failed", State: "delivered", Repository: "ACME/api", CreatedAt: at(6),
			SettledAt: at(5)},
		{Rule: "q", Lease: lease(5), Condition: "failed", State: "delivered", Repository: "ACME/api", CreatedAt: at(6),
			SettledAt: at(2)},
	}
	al := &fakeAlerts{notices: notices}
	code, body := get(t, alertsAPI(t, al), grantFor(t, "acme/api"), "/api/v1/alerts", "/api/v1/alerts")
	got := alertsOf(t, code, body)

	want := []api.AlertNotice{
		{Rule: "r", Lease: lease(1), Condition: "failed", State: "pending", At: at(1).Format(time.RFC3339)},
		{Rule: "r", Lease: lease(4), Condition: "waited", State: "failed", At: at(5).Format(time.RFC3339),
			SettledAt: at(3).Format(time.RFC3339)},
		{Rule: "q", Lease: lease(5), Condition: "failed", State: "delivered", At: at(6).Format(time.RFC3339),
			SettledAt: at(2).Format(time.RFC3339)},
	}
	if fmt.Sprintf("%+v", got.Notices) != fmt.Sprintf("%+v", want) {
		t.Errorf("notices = %+v\nwant      %+v", got.Notices, want)
	}
	if al.asked != 500 {
		t.Errorf("asked for %d notices; want the 500 newest", al.asked)
	}
	if strings.Contains(string(body), `"read"`) {
		t.Errorf("the answer says how many notices were read, which is every repository's: %s", body)
	}
	for _, l := range []string{lease(2), lease(3), "oncall", "slack"} {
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

// A READ THE BOUND CUT LEAVES OUT ITS OLDEST NOTICE, whose destinations' rows share a time and
// may have been cut between them, rather than saying it in the state of only some.
func TestANoticeTheBoundCutIsLeftOut(t *testing.T) {
	t.Parallel()

	var notices []api.AlertNoticeSource
	for i := range 499 {
		notices = append(notices, api.AlertNoticeSource{Rule: "r", Lease: lease(1000 + i), Condition: "failed",
			State: "delivered", Repository: "acme/other", CreatedAt: now.Add(time.Duration(-i) * time.Second)})
	}
	oldest := now.Add(-time.Hour)
	notices[498] = api.AlertNoticeSource{Rule: "r", Lease: lease(1), Condition: "failed", State: "pending",
		Repository: "acme/api", CreatedAt: oldest}
	notices = append(notices, api.AlertNoticeSource{Rule: "r", Lease: lease(1), Condition: "failed",
		State: "delivered", Repository: "acme/api", CreatedAt: oldest})

	code, body := get(t, alertsAPI(t, &fakeAlerts{notices: notices}), grantFor(t, "acme/api"), "/api/v1/alerts",
		"/api/v1/alerts")
	if got := alertsOf(t, code, body); len(got.Notices) != 0 {
		t.Errorf("notices = %+v; want the cut one left out", got.Notices)
	}

	notices = notices[1:]
	code, body = get(t, alertsAPI(t, &fakeAlerts{notices: notices}), grantFor(t, "acme/api"), "/api/v1/alerts",
		"/api/v1/alerts")
	if got := alertsOf(t, code, body); len(got.Notices) != 1 || got.Notices[0].State != "pending" {
		t.Errorf("notices under the bound = %+v; want the one, pending", got.Notices)
	}
}

// A PERSON READS THE ALERTS AT MOST SIXTY TIMES A MINUTE.
func TestTheAlertsAreReadSixtyTimesAMinute(t *testing.T) {
	t.Parallel()

	a := alertsAPI(t, &fakeAlerts{})
	g := grantFor(t, "acme/api")
	for i := range 60 {
		if code, body := get(t, a, g, "/api/v1/alerts", "/api/v1/alerts"); code != http.StatusOK {
			t.Fatalf("read %d: %d %s", i+1, code, body)
		}
	}
	if code, body := get(t, a, g, "/api/v1/alerts", "/api/v1/alerts"); code != http.StatusTooManyRequests {
		t.Errorf("the 61st read: %d %s; want 429", code, body)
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
