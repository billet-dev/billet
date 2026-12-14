package api

import (
	"context"
	"net/http"
	"time"

	"github.com/billet-dev/billet/internal/webauth"
)

// A TERMINAL IN A WORKSPACE FROM A BROWSER (ADR-040, #519): the edge opens it as a WebSocket and
// refuses before the upgrade, which a browser cannot read, so GET /api/v1/workspaces/{id}/terminal
// asks the same decision first, the very one the attach makes before it opens its stream, and
// answers it in words.

// WorkspaceTerminals decides whether a grant may open a terminal in a workspace now, as the
// edge's attach decides before it opens a stream: nil, or the refusal in billet's words.
type WorkspaceTerminals interface {
	Check(ctx context.Context, g *webauth.Grant, id string) *Refusal
}

// WorkspaceTerminal is what the preflight answers: where the terminal is opened.
type WorkspaceTerminal struct {
	// Attach is the path of the WebSocket the terminal is opened on, at the edge's own origin,
	// upgraded with the billet.attach.v1 subprotocol.
	Attach string `json:"attach"`
}

// The preflight's bounds: each yes proves the workspace's owner through GitHub, on the workspaces App's
// allowance every standing terminal's recheck shares, so a person asks it at most a few times a minute
// and the deployment at most a minute's worth of terminals opened by hand.
const (
	workspaceTerminalsPerPerson = 6
	workspaceTerminalsAll       = 60
	// workspaceTerminalsAllKey is the deployment's own count in the bound's window.
	workspaceTerminalsAllKey = "\x00all"
)

var (
	refuseWorkspaceTerminalsNotOffered = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this deployment offers no terminal in a workspace"}
	refuseWorkspaceTerminalsTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"you asked about terminals too often; try again in a minute"}
	refuseWorkspaceTerminalsBusy = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"the control plane was asked about terminals too often; try again in a minute"}
)

// WithWorkspaceTerminals decides workspaces' terminals with t.
func WithWorkspaceTerminals(t WorkspaceTerminals) Option {
	return func(a *API) {
		a.wsTerminals = t
		a.wsTerminalAsks = perPerson{now: a.now, span: time.Minute, limit: workspaceTerminalsPerPerson}
		a.wsTerminalsAll = perPerson{now: a.now, span: time.Minute, limit: workspaceTerminalsAll}
	}
}

// workspaceTerminal serves GET /api/v1/workspaces/{id}/terminal.
func (a *API) workspaceTerminal(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	if len(r.URL.Query()) != 0 {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "a workspace's terminal takes no parameter")

		return
	}

	if a.wsTerminals == nil {
		a.writeRefusal(w, refuseWorkspaceTerminalsNotOffered)

		return
	}

	if !a.wsTerminalAsks.take(personKey(g)) {
		a.writeRefusal(w, refuseWorkspaceTerminalsTooMany)

		return
	}
	if !a.wsTerminalsAll.take(workspaceTerminalsAllKey) {
		a.writeRefusal(w, refuseWorkspaceTerminalsBusy)

		return
	}

	id := r.PathValue("id")
	refused := a.wsTerminals.Check(r.Context(), g, id)

	// AN AUTHORISATION THAT ENDED WHILE IT WAS DECIDED is why, whatever the decision answered.
	if !g.Holds() {
		WriteError(w, http.StatusUnauthorized, CodeUnauthenticated, "the authorisation ended; sign in again")

		return
	}
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusOK, WorkspaceTerminal{Attach: "/api/v1/workspaces/" + id + "/attach"})
}
