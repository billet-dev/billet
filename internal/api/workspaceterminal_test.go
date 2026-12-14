package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/webauth"
)

// fakeWorkspaceTerminals answers Check with refused, recording what it was asked.
type fakeWorkspaceTerminals struct {
	mu      sync.Mutex
	refused *api.Refusal
	asks    []string
}

func (f *fakeWorkspaceTerminals) Check(_ context.Context, g *webauth.Grant, id string) *api.Refusal {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.asks = append(f.asks, g.Principal.SubjectID+"/"+id)

	return f.refused
}

func (f *fakeWorkspaceTerminals) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.asks...)
}

func workspaceTerminalsAPI(t *testing.T, terminals api.WorkspaceTerminals) *api.API {
	t.Helper()

	var opts []api.Option
	if terminals != nil {
		opts = append(opts, api.WithWorkspaceTerminals(terminals))
	}

	a, err := api.New(&fakeJobs{records: map[string]jobrecord.Record{}}, nil, nil, nil, func() time.Time { return now },
		opts...)
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}

	return a
}

const workspaceTerminalPattern = "/api/v1/workspaces/{id}/terminal"

// terminalWorkspace is the workspace the preflight is asked of, and workspaceTerminalTarget its path.
const (
	terminalWorkspace       = "0123456789abcdef0123456789abcdef"
	workspaceTerminalTarget = "/api/v1/workspaces/" + terminalWorkspace + "/terminal"
)

// A WORKSPACE'S TERMINAL'S PREFLIGHT ANSWERS THE ATTACH'S OWN DECISION, for the person asking: where
// the terminal opens on a yes, the decision's refusal in its own words on a no, not offered where
// nothing decides, and a query refused before anything is asked.
func TestAWorkspacesTerminalPreflightAnswersTheAttachsDecision(t *testing.T) {
	t.Parallel()

	id := terminalWorkspace
	g := personGrant(t, session7, "acme/api")

	// NOTHING DECIDES: not offered.
	if code, body := get(t, workspaceTerminalsAPI(t, nil), g, workspaceTerminalPattern,
		workspaceTerminalTarget); code != http.StatusNotImplemented || codeOf(t, body) != api.CodeNotOffered {
		t.Errorf("no decision: %d %s; want 501 not offered", code, body)
	}

	// A YES: where the terminal opens, asked for this person and this workspace.
	terminals := &fakeWorkspaceTerminals{}
	a := workspaceTerminalsAPI(t, terminals)
	code, body := get(t, a, g, workspaceTerminalPattern, workspaceTerminalTarget)
	var got api.WorkspaceTerminal
	if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil ||
		got.Attach != "/api/v1/workspaces/"+id+"/attach" {
		t.Errorf("a yes: %d %s; want 200 with its attach path", code, body)
	}
	if asks := terminals.asked(); len(asks) != 1 || asks[0] != "7/"+id {
		t.Errorf("the decision was asked %v; want once, for GitHub user 7 of the workspace", asks)
	}

	// A NO: the decision's refusal, as it said it.
	terminals.mu.Lock()
	terminals.refused = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict, Message: "the workspace is not running"}
	terminals.mu.Unlock()
	code, body = get(t, a, g, workspaceTerminalPattern, workspaceTerminalTarget)
	if code != http.StatusConflict || codeOf(t, body) != api.CodeConflict || messageOf(t, body) != "the workspace is not running" {
		t.Errorf("a no: %d %s; want the decision's 409 in its words", code, body)
	}

	// A QUERY IS REFUSED, and nothing more is asked.
	if code, body := get(t, a, g, workspaceTerminalPattern, workspaceTerminalTarget+"?x=1"); code !=
		http.StatusBadRequest || len(terminals.asked()) != 2 {
		t.Errorf("a query: %d %s, asked %v; want 400 and nothing more asked", code, body, terminals.asked())
	}
}

// A PERSON'S PREFLIGHTS ARE BOUNDED, and the deployment's, since each yes asks GitHub: a person past
// six a minute is refused whichever of their sessions asks, another person is not, the next minute
// they are asked again, and past sixty a minute everyone is refused.
func TestAWorkspacesTerminalPreflightIsBoundedPerPersonAndDeployment(t *testing.T) {
	t.Parallel()

	clock := now
	var mu sync.Mutex
	terminals := &fakeWorkspaceTerminals{}
	a, err := api.New(&fakeJobs{records: map[string]jobrecord.Record{}}, nil, nil, nil, func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		return clock
	}, api.WithWorkspaceTerminals(terminals))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	person := func(id, session string) *webauth.Grant {
		return personGrant(t, webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "p" + id,
			SubjectID: id, SessionID: session}, "acme/api")
	}
	ask := func(g *webauth.Grant) int {
		code, _ := get(t, a, g, workspaceTerminalPattern, workspaceTerminalTarget)

		return code
	}

	seven := person("7", "s1")
	for i := range 6 {
		if code := ask(seven); code != http.StatusOK {
			t.Fatalf("ask %d: %d", i+1, code)
		}
	}
	if code := ask(seven); code != http.StatusTooManyRequests {
		t.Errorf("the 7th ask in a minute: %d; want 429", code)
	}
	if code := ask(person("7", "s2")); code != http.StatusTooManyRequests {
		t.Errorf("the same person's other session: %d; want 429", code)
	}
	if code := ask(person("8", "s3")); code != http.StatusOK {
		t.Errorf("another person: %d; want 200", code)
	}

	mu.Lock()
	clock = clock.Add(time.Minute)
	mu.Unlock()
	if code := ask(seven); code != http.StatusOK {
		t.Errorf("the next minute: %d; want 200", code)
	}
}

// THE DEPLOYMENT'S PREFLIGHTS ARE BOUNDED A MINUTE AND AN HOUR, across people and workspaces, and a
// refused one asks nothing: exactly sixty in a fresh minute, and a hundred in an hour.
func TestAWorkspacesTerminalPreflightIsBoundedForTheDeployment(t *testing.T) {
	t.Parallel()

	clock := now
	var mu sync.Mutex
	terminals := &fakeWorkspaceTerminals{}
	a, err := api.New(&fakeJobs{records: map[string]jobrecord.Record{}}, nil, nil, nil, func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		return clock
	}, api.WithWorkspaceTerminals(terminals))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	asks := 0
	minute := func(people int) []int {
		var codes []int
		for p := range people {
			g := personGrant(t, webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "p",
				SubjectID: fmt.Sprint(1000 + asks + p), SessionID: "s"}, "acme/api")
			for w := range 6 {
				target := fmt.Sprintf("/api/v1/workspaces/%032x/terminal", p*6+w)
				code, _ := get(t, a, g, workspaceTerminalPattern, target)
				codes = append(codes, code)
			}
		}
		asks += people

		return codes
	}
	ok := func(codes []int) int {
		n := 0
		for _, c := range codes {
			if c == http.StatusOK {
				n++
			}
		}

		return n
	}

	// A FRESH MINUTE: sixty yeses across ten people and sixty workspaces, then the sixty-first refused,
	// asking nothing.
	if got := ok(minute(10)); got != 60 {
		t.Fatalf("the first minute's sixty: %d answered yes", got)
	}
	decided := len(terminals.asked())
	if codes := minute(1); codes[0] != http.StatusTooManyRequests || len(terminals.asked()) != decided {
		t.Errorf("the sixty-first in a minute: %d, the decision asked %d times; want 429 and %d", codes[0],
			len(terminals.asked()), decided)
	}

	// AN HOUR'S HUNDRED: forty more the next minute, then the next minute refused, and said for the hour.
	mu.Lock()
	clock = clock.Add(time.Minute)
	mu.Unlock()
	codes := minute(7)
	if got := ok(codes); got != 40 {
		t.Fatalf("the second minute: %d answered yes; want the hour's last 40", got)
	}
	mu.Lock()
	clock = clock.Add(time.Minute)
	mu.Unlock()
	g := personGrant(t, webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "p", SubjectID: "4242",
		SessionID: "s"}, "acme/api")
	if code, body := get(t, a, g, workspaceTerminalPattern, workspaceTerminalTarget); code != http.StatusTooManyRequests ||
		!strings.Contains(messageOf(t, body), "this hour") {
		t.Errorf("past a hundred in an hour: %d %s; want 429 said for the hour", code, body)
	}
}

// endingTerminals ends the grant it decides for while it decides, then answers refused.
type endingTerminals struct{ refused *api.Refusal }

func (e endingTerminals) Check(_ context.Context, g *webauth.Grant, _ string) *api.Refusal {
	g.End()

	return e.refused
}

// AN AUTHORISATION THAT ENDED WHILE THE PREFLIGHT DECIDED is why, whatever the decision answered: never
// a yes, and never a refusal that says something of the workspace.
func TestAWorkspacesTerminalPreflightAnswersAnEndedAuthorisation(t *testing.T) {
	t.Parallel()

	for name, refused := range map[string]*api.Refusal{
		"a yes": nil,
		"a no":  {Status: http.StatusConflict, Code: api.CodeConflict, Message: "the workspace is not running"},
	} {
		a := workspaceTerminalsAPI(t, endingTerminals{refused: refused})
		g := webauth.NewGrant(t.Context(), session7, webauth.NewScope(nil, []string{"acme/api"}), now.Add(time.Hour))
		code, body := get(t, a, g, workspaceTerminalPattern, workspaceTerminalTarget)
		if code != http.StatusUnauthorized || codeOf(t, body) != api.CodeUnauthenticated {
			t.Errorf("%s decided as the authorisation ended: %d %s; want 401", name, code, body)
		}
	}
}

func messageOf(t *testing.T, body []byte) string {
	t.Helper()

	var e api.ErrorResponse
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("not an error body: %s", body)
	}

	return e.Error.Message
}

// lateTerminals moves the clock past the grant's deadline while it decides, as a proof that took long.
type lateTerminals struct {
	mu    *sync.Mutex
	clock *time.Time
}

func (l lateTerminals) Check(context.Context, *webauth.Grant, string) *api.Refusal {
	l.mu.Lock()
	defer l.mu.Unlock()

	*l.clock = l.clock.Add(2 * time.Hour)

	return nil
}

// A GRANT WHOSE DEADLINE PASSED WHILE THE PREFLIGHT DECIDED is ended, by the clock, before its timer fires.
func TestAWorkspacesTerminalPreflightReadsTheGrantsDeadline(t *testing.T) {
	t.Parallel()

	clock := now
	var mu sync.Mutex
	a, err := api.New(&fakeJobs{records: map[string]jobrecord.Record{}}, nil, nil, nil, func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		return clock
	}, api.WithWorkspaceTerminals(lateTerminals{mu: &mu, clock: &clock}))
	if err != nil {
		t.Fatalf("api.New: %v", err)
	}
	g := webauth.NewGrant(t.Context(), session7, webauth.NewScope(nil, []string{"acme/api"}), now.Add(time.Hour))
	t.Cleanup(g.End)
	if code, body := get(t, a, g, workspaceTerminalPattern, workspaceTerminalTarget); code != http.StatusUnauthorized {
		t.Errorf("a grant past its deadline: %d %s; want 401", code, body)
	}
}

// A GRANT ALREADY PAST ITS DEADLINE is answered 401 before anything else: no query refusal, no bound
// counted, nothing decided.
func TestAWorkspacesTerminalPreflightAnswersAnEndedGrantFirst(t *testing.T) {
	t.Parallel()

	terminals := &fakeWorkspaceTerminals{}
	a := workspaceTerminalsAPI(t, terminals)
	g := webauth.NewGrant(t.Context(), session7, webauth.NewScope(nil, []string{"acme/api"}), now.Add(-time.Second))
	t.Cleanup(g.End)
	if code, body := get(t, a, g, workspaceTerminalPattern, workspaceTerminalTarget+"?x=1"); code !=
		http.StatusUnauthorized || len(terminals.asked()) != 0 {
		t.Errorf("an ended grant with a query: %d %s, asked %v; want 401 and nothing asked", code, body,
			terminals.asked())
	}
}
