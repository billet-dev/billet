package api_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/webauth"
)

// AN APPLICATION READS ITS RE-LOGIN REPORT WITH browser:contexts (#1565): its own, over the days it
// asks (7 when none), each class with its rate absent where nothing was answered, and its
// changed-address re-logins; a window outside 1 to 30 days, and a key without the scope, refused
// before anything is asked; keep-alives that ran more often than one report reads, and a ledger that
// did not answer, are could-not-tell; and an application gone is one that does not stand.
func TestAnApplicationReadsItsReloginReport(t *testing.T) {
	t.Parallel()

	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserContexts)
	at := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)

	c := twoApplicationsContexts()
	c.report = browser.ReloginReport{Since: at.Add(-7 * 24 * time.Hour), Until: at,
		Counts: []browser.ReloginCount{
			{Class: browser.ReloginSameAddress, Answered: 4, SignedOut: 1},
			{Class: browser.ReloginChangedAddress, Answered: 2, SignedOut: 2, Unknown: 1},
			{Class: browser.ReloginNotComparable, Unknown: 3},
		},
		Relogins: []browser.Relogin{{ContextID: wsID(30), ExternalID: "user-1", SessionID: wsID(40), At: at,
			From: "1.1.1.1", To: "2.2.2.2"}}}
	a := contextsAPI(t, c)

	code, body := send(t, a, g, http.MethodGet, "/api/v1/browser/contexts/relogins", "/api/v1/browser/contexts/relogins",
		"")
	if code != http.StatusOK {
		t.Fatalf("answered %d %s", code, body)
	}

	var got api.ReloginReportResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}

	if c.window != 7*24*time.Hour || len(c.asked) != 1 || c.asked[0] != wsID(7) {
		t.Errorf("the report was asked of %v over %s; want the key's application over 7 days", c.asked, c.window)
	}

	if len(got.Classes) != 3 || got.Classes[0].Rate == nil || *got.Classes[0].Rate != 0.25 ||
		got.Classes[1].Rate == nil || *got.Classes[1].Rate != 1 || got.Classes[1].Unknown != 1 ||
		got.Classes[2].Rate != nil || got.Classes[2].Unknown != 3 {
		t.Errorf("the classes are %s", body)
	}

	if len(got.Relogins) != 1 || got.Relogins[0].FromAddress != "1.1.1.1" || got.Relogins[0].ToAddress != "2.2.2.2" ||
		got.Relogins[0].ExternalID != "user-1" || got.Since != "2026-12-07T09:00:00Z" {
		t.Errorf("the report is %s", body)
	}

	if code, _ := send(t, a, g, http.MethodGet, "/api/v1/browser/contexts/relogins",
		"/api/v1/browser/contexts/relogins?days=30", ""); code != http.StatusOK || c.window != 30*24*time.Hour {
		t.Errorf("days=30 answered %d over %s", code, c.window)
	}

	for name, tc := range map[string]struct {
		grant  *webauth.Grant
		err    error
		target string
		code   int
		reply  api.ErrorCode
		says   string
	}{
		"no days":     {g, nil, "?days=0", http.StatusBadRequest, api.CodeBadRequest, "1 to 30"},
		"past 30":     {g, nil, "?days=31", http.StatusBadRequest, api.CodeBadRequest, "1 to 30"},
		"not a count": {g, nil, "?days=7d", http.StatusBadRequest, api.CodeBadRequest, "1 to 30"},
		"no scope": {keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions), nil, "", http.StatusForbidden,
			api.CodeForbidden, "browser:contexts"},
		"too many runs": {g, api.ErrReloginTooManyRuns, "", http.StatusServiceUnavailable, api.CodeUnavailable,
			"could not tell"},
		"its application gone": {g, api.ErrNoApplication, "", http.StatusUnauthorized, api.CodeUnauthenticated, ""},
		"could not tell": {g, errors.New("the ledger did not answer"), "", http.StatusServiceUnavailable,
			api.CodeUnavailable, ""},
	} {
		c := twoApplicationsContexts()
		c.err = tc.err

		code, body := send(t, contextsAPI(t, c), tc.grant, http.MethodGet, "/api/v1/browser/contexts/relogins",
			"/api/v1/browser/contexts/relogins"+tc.target, "")
		if code != tc.code || codeOf(t, body) != tc.reply || !strings.Contains(string(body), tc.says) {
			t.Errorf("%s: answered %d %s; want %d %s saying %q", name, code, body, tc.code, tc.reply, tc.says)
		}

		if tc.code == http.StatusBadRequest && tc.err == nil && len(c.asked) != 0 {
			t.Errorf("%s: a refused window was asked of the ledger", name)
		}
	}
}
