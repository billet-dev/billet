package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/webauth"
)

// fakeTerminals answers Triggered with err, counting the asks and recording who was asked for.
type fakeTerminals struct {
	mu   sync.Mutex
	err  error
	asks []string
}

func (f *fakeTerminals) Triggered(_ context.Context, lease string, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.asks = append(f.asks, fmt.Sprint(lease, "/", id))

	return f.err
}

func (f *fakeTerminals) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.asks...)
}

func terminalsAPI(t *testing.T, terminals api.JobTerminals) (*api.API, *fakeJobs) {
	t.Helper()

	jobs := &fakeJobs{records: map[string]jobrecord.Record{lease(1): {Repository: "acme/api"},
		lease(2): {Repository: "acme/secret"}}}

	var opts []api.Option
	if terminals != nil {
		opts = append(opts, api.WithJobTerminals(terminals))
	}

	a, err := api.New(jobs, nil, nil, nil, func() time.Time { return now }, opts...)
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}

	return a, jobs
}

// personGrant is a browser's session of GitHub user 7, who may see repos.
func personGrant(t *testing.T, p webauth.Principal, repos ...string) *webauth.Grant {
	t.Helper()

	g := webauth.NewGrant(t.Context(), p, testScope(nil, repos), now.Add(time.Hour))
	t.Cleanup(g.End)

	return g
}

var session7 = webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "octocat", SubjectID: "7",
	SessionID: "s1"}

const terminalPattern = "/api/v1/jobs/{lease}/terminal"

func terminalTarget(l string) string { return "/api/v1/jobs/" + l + "/terminal" }

// A JOB'S TERMINAL IS DECIDED IN ORDER: a browser's session with a GitHub account, a job the
// person may see (another's answering as one that does not exist, and never asked of the
// authority), and then the authority, by the person's GitHub id; each no in billet's words.
func TestAJobsTerminalIsDecidedInOrder(t *testing.T) {
	t.Parallel()

	terminals := &fakeTerminals{}
	a, _ := terminalsAPI(t, terminals)
	g := personGrant(t, session7, "acme/api")

	// ANOTHER'S JOB, AN UNKNOWN LEASE, AND NO LEASE AT ALL: as one that does not exist.
	for _, l := range []string{lease(2), lease(3), "not-a-lease"} {
		code, body := get(t, a, g, terminalPattern, terminalTarget(l))
		if code != http.StatusNotFound || codeOf(t, body) != api.CodeNotFound {
			t.Errorf("%s: %d %s; want 404", l, code, body)
		}
	}
	if asks := terminals.asked(); len(asks) != 0 {
		t.Errorf("the authority was asked %v of jobs the person may not see; want nothing", asks)
	}

	// THE PERSON'S OWN JOB, by their GitHub id: where the terminal is opened.
	code, body := get(t, a, g, terminalPattern, terminalTarget(lease(1)))
	var got api.JobTerminal
	if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil ||
		got.Attach != "/api/v1/jobs/"+lease(1)+"/attach" {
		t.Errorf("the person's own job: %d %s; want 200 with its attach path", code, body)
	}
	if asks := terminals.asked(); len(asks) != 1 || asks[0] != lease(1)+"/7" {
		t.Errorf("the authority was asked %v; want once, of lease 1 for GitHub user 7", asks)
	}

	// A QUERY IS REFUSED, and nothing is asked.
	if code, body := get(t, a, g, terminalPattern, terminalTarget(lease(1))+"?x=1"); code != http.StatusBadRequest ||
		len(terminals.asked()) != 1 {
		t.Errorf("a query: %d %s, asked %v; want 400 and nothing more asked", code, body, terminals.asked())
	}
}

// ONLY A BROWSER'S SESSION BY A GITHUB ACCOUNT: an issuer's bearer token, an unlinked issuer's
// subject and a session from before ids were kept are refused before anything is read, at the
// route and at the decision the edge asks; a token and an application's key never reach it.
func TestAJobsTerminalIsABrowserSessionsByAGitHubAccount(t *testing.T) {
	t.Parallel()

	terminals := &fakeTerminals{}
	a, jobs := terminalsAPI(t, terminals)

	for name, tc := range map[string]struct {
		p    webauth.Principal
		code int
	}{
		"an issuer's bearer token": {webauth.Principal{Kind: webauth.KindOIDC, Issuer: "https://idp", Subject: "s",
			LinkedID: "7", LinkedLogin: "octocat"}, http.StatusForbidden},
		"an unlinked issuer's session": {webauth.Principal{Kind: webauth.KindOIDC, Issuer: "https://idp", Subject: "s",
			SessionID: "s2"}, http.StatusForbidden},
		"a session without its id": {webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "octocat",
			SessionID: "s3"}, http.StatusForbidden},
		"a billet token": {webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "octocat",
			SubjectID: "7", TokenID: "t1", TokenClient: webauth.CLIClientID}, http.StatusForbidden},
		"a token on a session": {webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "octocat",
			SubjectID: "7", SessionID: "s5", TokenID: "t2", TokenClient: webauth.CLIClientID}, http.StatusForbidden},
		"an application's key": {webauth.Principal{Kind: webauth.KindApplication, Issuer: webauth.IssuerApplication,
			Subject: "app", ApplicationID: "a1", KeyID: "k1"}, http.StatusForbidden},
	} {
		g := personGrant(t, tc.p, "acme/api")
		if code, body := get(t, a, g, terminalPattern, terminalTarget(lease(1))); code != tc.code {
			t.Errorf("%s at the route: %d %s; want %d", name, code, body, tc.code)
		}
		if refused := a.JobTerminal(t.Context(), g, lease(1)); refused == nil || refused.Status != http.StatusForbidden {
			t.Errorf("%s at the decision: %v; want 403", name, refused)
		}
	}

	if asks, read := terminals.asked(), jobs.reads(); len(asks) != 0 || read != 0 {
		t.Errorf("asked %v and read %d records for credentials that are no browser's; want nothing", asks, read)
	}

	// A LINKED ISSUER'S SESSION is its linked GitHub account's.
	linked := personGrant(t, webauth.Principal{Kind: webauth.KindOIDC, Issuer: "https://idp", Subject: "s",
		SessionID: "s4", LinkedID: "7", LinkedLogin: "octocat"}, "acme/api")
	if refused := a.JobTerminal(t.Context(), linked, lease(1)); refused != nil {
		t.Errorf("a linked issuer's session: %v; want it decided by its GitHub account", refused)
	}
}

// THE AUTHORITY'S NOES ARE BILLET'S WORDS, and anything else could-not-tell, quoting nothing of
// what it said.
func TestAJobsTerminalAnswersTheAuthoritysNoesInBilletsWords(t *testing.T) {
	t.Parallel()

	secret := errors.New("octocat has read access to acme/api, not write")

	for _, tc := range []struct {
		err  error
		code int
		word apiwire.ErrorCode
	}{
		{fmt.Errorf("%w: %w", api.ErrTerminalNotOffered, secret), http.StatusNotImplemented, api.CodeNotOffered},
		{fmt.Errorf("%w: %w", api.ErrTerminalNotRunning, secret), http.StatusConflict, api.CodeConflict},
		{fmt.Errorf("%w: %w", api.ErrTerminalRefused, secret), http.StatusForbidden, api.CodeForbidden},
		{secret, http.StatusServiceUnavailable, api.CodeUnavailable},
	} {
		a, _ := terminalsAPI(t, &fakeTerminals{err: tc.err})
		g := personGrant(t, session7, "acme/api")

		code, body := get(t, a, g, terminalPattern, terminalTarget(lease(1)))
		if code != tc.code || codeOf(t, body) != tc.word || strings.Contains(string(body), "octocat") {
			t.Errorf("%v: %d %s; want %d %s, quoting nothing", tc.err, code, body, tc.code, tc.word)
		}
	}

	// A RECORD THAT COULD NOT BE READ is could-not-tell, and the authority is not asked.
	terminals := &fakeTerminals{}
	a, jobs := terminalsAPI(t, terminals)
	jobs.err = errors.New("the ledger is away")
	g := personGrant(t, session7, "acme/api")
	if code, _ := get(t, a, g, terminalPattern, terminalTarget(lease(1))); code != http.StatusServiceUnavailable ||
		len(terminals.asked()) != 0 {
		t.Errorf("an unreadable record: %d, asked %v; want 503 and nothing asked", code, terminals.asked())
	}
}

// WHERE NO TIER OFFERS A TERMINAL, the route answers not offered; and a person asks at most
// thirty times a minute.
func TestJobsTerminalsAreOfferedAndBounded(t *testing.T) {
	t.Parallel()

	a, _ := terminalsAPI(t, nil)
	g := personGrant(t, session7, "acme/api")
	if code, body := get(t, a, g, terminalPattern, terminalTarget(lease(1))); code != http.StatusNotImplemented ||
		codeOf(t, body) != api.CodeNotOffered {
		t.Errorf("no terminals: %d %s; want 501", code, body)
	}

	terminals := &fakeTerminals{}
	a, _ = terminalsAPI(t, terminals)
	for i := range 30 {
		if code, body := get(t, a, g, terminalPattern, terminalTarget(lease(1))); code != http.StatusOK {
			t.Fatalf("ask %d: %d %s", i, code, body)
		}
	}
	if code, body := get(t, a, g, terminalPattern, terminalTarget(lease(1))); code != http.StatusTooManyRequests {
		t.Errorf("the 31st ask in a minute: %d %s; want 429", code, body)
	}
	if n := len(terminals.asked()); n != 30 {
		t.Errorf("the authority was asked %d times; want 30, none past the bound", n)
	}

	// THE EDGE'S RECHECKS ARE NOT COUNTED: the decision itself takes no place.
	if refused := a.JobTerminal(t.Context(), g, lease(1)); refused != nil {
		t.Errorf("the decision past the preflight's bound: %v; want it decided", refused)
	}
}

// A TERMINAL IS OPENED ONLY ON A JOB PROVED BY GITHUB'S IDS (#519): a job a fleet viewer is admitted to by
// its name alone is could-not-tell until it is proved, and the authority, which reads the row again, is
// never asked of it.
func TestATerminalIsOpenedOnlyOnAJobProvedByGitHubsIDs(t *testing.T) {
	t.Parallel()

	rec := jobrecord.Build(jobrecord.Parts{Job: alloc.JobRecord{LeaseID: lease(1), Tier: "small", Repo: "acme/api"}})
	rec.Admission = unproved("acme/api")
	jobs := &fakeJobs{records: map[string]jobrecord.Record{lease(1): rec}}
	terminals := &fakeTerminals{}
	a, err := api.New(jobs, nil, nil, nil, func() time.Time { return now }, api.WithJobTerminals(terminals),
		api.WithFleet(&fakeFleet{}, func(id int64) bool { return id == 7 }, false))
	if err != nil {
		t.Fatal(err)
	}
	g := personGrant(t, session7, "acme/api")

	if code, body := get(t, a, g, terminalPattern, terminalTarget(lease(1))); code != http.StatusServiceUnavailable {
		t.Errorf("a job admitted by its name alone = %d %s; want 503", code, body)
	}
	if asks := terminals.asked(); len(asks) != 0 {
		t.Errorf("the authority was asked %v of a job not proved; want nothing", asks)
	}
}
