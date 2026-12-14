package api_test

import (
	"context"
	"encoding/json"
	"net/http"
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

// A PERSON'S PREFLIGHTS ARE BOUNDED, since the decision behind them asks GitHub: past the bound a
// minute, refused before anything is asked.
func TestAWorkspacesTerminalPreflightIsBoundedPerPerson(t *testing.T) {
	t.Parallel()

	terminals := &fakeWorkspaceTerminals{}
	a := workspaceTerminalsAPI(t, terminals)
	g := personGrant(t, session7, "acme/api")

	for i := range 30 {
		if code, body := get(t, a, g, workspaceTerminalPattern, workspaceTerminalTarget); code != http.StatusOK {
			t.Fatalf("ask %d: %d %s", i+1, code, body)
		}
	}
	code, body := get(t, a, g, workspaceTerminalPattern, workspaceTerminalTarget)
	if code != http.StatusTooManyRequests || len(terminals.asked()) != 30 {
		t.Errorf("the 31st ask in a minute: %d %s, asked %d times; want 429 and 30 asks", code, body,
			len(terminals.asked()))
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
