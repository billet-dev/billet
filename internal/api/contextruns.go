package api

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/webauth"
)

// A CONTEXT'S RUNS (#1565, ADR-062): the sessions started from one of an application's contexts,
// each with the address billet measured it leave from and the sign-in its keep-alive probe found,
// each unknown said by a word of its own. An application's own sessions, to a key carrying
// browser:contexts: the address a session left from is billet's measurement, never a guest's word.

// contextRunsListed is a page of runs when none is asked for.
const contextRunsListed = 50

// BrowserContextRunResponse is one run of a context.
type BrowserContextRunResponse struct {
	// SessionID is the session the run was.
	SessionID string `json:"session_id"`
	// State is the session's state.
	State browser.State `json:"state"`
	// KeepAlive is whether the context's keep-alive started it.
	KeepAlive bool `json:"keep_alive"`
	// ReleaseReason is why its release was asked, once it was.
	ReleaseReason browser.ReleaseReason `json:"release_reason,omitempty"`
	CreatedAt     string                `json:"created_at"`
	StartedAt     string                `json:"started_at,omitempty"`
	EndedAt       string                `json:"ended_at,omitempty"`
	// Egress is what is known of the address it left from: measured (EgressAddress and
	// EgressMeasuredAt say it), unmeasured (a probe was made and recorded nothing: in flight,
	// failed, refused or too late), not_probed (none was made: the deployment measures none, its
	// node was too old to, its start was not asked yet, or its probe could not be made), not_kept
	// (it ended longer ago than an address is kept: it may have been measured, and nothing of it is
	// kept) or unreadable (the ledger holds an address billet did not write).
	Egress           browser.EgressState `json:"egress"`
	EgressAddress    string              `json:"egress_address,omitempty"`
	EgressMeasuredAt string              `json:"egress_measured_at,omitempty"`
	// SignIn is what is known of its sign-in: what its keep-alive's probe found (signed_in,
	// signed_out or unknown, SignInReason saying why an answer was unknown), pending while it
	// has not answered, not_probed for a run no keep-alive started, or not_kept for a keep-alive's
	// run older than its answer is kept, or unreadable (the ledger holds an answer billet did not
	// write).
	SignIn       browser.RunSignIn `json:"sign_in"`
	SignInReason browser.RunReason `json:"sign_in_reason,omitempty"`
	// EgressPreference is what became of its context's last address where it was placed:
	// at_last_address (on a host last measured at it, a prediction its own egress may contradict),
	// last_address_unavailable (standing hosts were last measured at it, and none could take it),
	// no_host_at_last_address (none was), not_recorded (placed before billet recorded one) or
	// unreadable; absent for a run that had none to prefer.
	// Placement prefers the last address and never refuses for it.
	EgressPreference browser.EgressPreference `json:"egress_preference,omitempty"`
}

// BrowserContextRunList is a page of a context's runs, newest first.
type BrowserContextRunList struct {
	Runs []BrowserContextRunResponse `json:"runs"`
	// NextCursor asks for the page after this one, absent at the last.
	NextCursor string `json:"next_cursor,omitempty"`
}

// BrowserContextEgressResponse is a context's last address: the address measured of the session
// that wrote its READY version, whose profile was saved from it, never another run's.
type BrowserContextEgressResponse struct {
	// SessionID is the session that wrote the context's READY version.
	SessionID string `json:"session_id"`
	// State is what is known of its address, a run's Egress words: measured with Address and
	// MeasuredAt, or unmeasured, not_probed or unreadable, when the context's last address is
	// unknown.
	State      browser.EgressState `json:"state"`
	Address    string              `json:"address,omitempty"`
	MeasuredAt string              `json:"measured_at,omitempty"`
}

// contextRunRoutes are the routes of a context's runs.
func contextRunRoutes() []Route {
	return []Route{
		{Method: http.MethodGet, Pattern: "/api/v1/browser/contexts/{id}/runs", OperationID: "listBrowserContextRuns",
			Summary: "The sessions started from one of the application's browser contexts, newest first, each with " +
				"the address it left from and the sign-in its keep-alive found",
			Response: BrowserContextRunList{}, PathParameter: "id",
			Parameters: []Parameter{
				{Name: "limit", Description: "the most runs a page answers, 1 to " + strconv.Itoa(alloc.MaxContextRuns) +
					"; absent, " + strconv.Itoa(contextRunsListed)},
				{Name: "cursor", Description: "the next_cursor of the page before, for this context's runs alone"},
			},
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusNotImplemented}, ApplicationKey: true},
	}
}

var refuseContextRunsCursor = &Refusal{http.StatusBadRequest, CodeBadRequest,
	"cursor is not one this control plane gave for this context's runs; begin again without it"}

func (a *API) listBrowserContextRuns(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	v, refused := a.ownContext(r.Context(), g, r.PathValue("id"))
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	applicationID, contextID := g.Principal.ApplicationID, v.Context.ID
	q := r.URL.Query()
	limit := contextRunsListed

	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > alloc.MaxContextRuns {
			a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest,
				"limit is a whole number from 1 to " + strconv.Itoa(alloc.MaxContextRuns)})

			return
		}

		limit = n
	}

	var after alloc.ContextRunPlace

	if raw := q.Get("cursor"); raw != "" {
		place, ok := a.decodeContextRunsCursor(applicationID, contextID, raw)
		if !ok {
			a.writeRefusal(w, refuseContextRunsCursor)

			return
		}

		after = place
	}

	runs, next, err := a.contexts.Runs(r.Context(), applicationID, contextID, after, limit)
	if err != nil {
		a.writeRefusal(w, contextRefusal(err))

		return
	}

	out := BrowserContextRunList{Runs: make([]BrowserContextRunResponse, 0, len(runs))}
	for i := range runs {
		out.Runs = append(out.Runs, contextRunResponse(&runs[i]))
	}

	if next != nil {
		out.NextCursor = a.encodeContextRunsCursor(applicationID, contextID, *next)
		if out.NextCursor == "" {
			a.writeRefusal(w, refuseContextUnread)

			return
		}
	}

	WriteJSON(w, http.StatusOK, out)
}

// contextRunResponse is run as the API answers it.
func contextRunResponse(run *browser.ContextRun) BrowserContextRunResponse {
	out := BrowserContextRunResponse{SessionID: run.SessionID, State: run.State, KeepAlive: run.KeepAlive,
		ReleaseReason: run.Reason, CreatedAt: timeStamp(run.CreatedAt), StartedAt: timeStamp(run.StartedAt),
		EndedAt: timeStamp(run.EndedAt), Egress: run.Egress, SignIn: run.SignIn, SignInReason: run.SignInReason,
		EgressPreference: run.Preference}

	if run.Egress == browser.EgressMeasured {
		out.EgressAddress, out.EgressMeasuredAt = run.Address, timeStamp(run.MeasuredAt)
	}

	return out
}

// contextEgressResponse is a context's last address as the API answers it, nil for none.
func contextEgressResponse(e *browser.ContextEgress) *BrowserContextEgressResponse {
	if e == nil {
		return nil
	}

	out := &BrowserContextEgressResponse{SessionID: e.Session, State: e.Egress}
	if e.Egress == browser.EgressMeasured {
		out.Address, out.MeasuredAt = e.Address, timeStamp(e.MeasuredAt)
	}

	return out
}

// contextRunsCursorJSON is a page's place, sealed with the context it is of.
type contextRunsCursorJSON struct {
	At string `json:"at"`
	ID string `json:"id"`
}

// contextRunsCursorBinding is what a runs cursor is sealed with beside its body: what it is a
// cursor of, and whose, so no other list's cursor, and no other context's or application's, opens
// as one.
func contextRunsCursorBinding(applicationID, contextID string) []byte {
	return []byte("context-runs\x00" + applicationID + "\x00" + contextID)
}

// encodeContextRunsCursor is place sealed under this process's key, empty if it could not be: a
// cursor from before a restart is refused, and the runs begun again.
func (a *API) encodeContextRunsCursor(applicationID, contextID string, place alloc.ContextRunPlace) string {
	body, err := json.Marshal(contextRunsCursorJSON{At: place.At.UTC().Format(time.RFC3339Nano), ID: place.ID})
	if err != nil {
		return ""
	}

	nonce := make([]byte, a.cursors.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return ""
	}

	return base64.RawURLEncoding.EncodeToString(a.cursors.Seal(nonce, nonce, body,
		contextRunsCursorBinding(applicationID, contextID)))
}

func (a *API) decodeContextRunsCursor(applicationID, contextID, s string) (alloc.ContextRunPlace, bool) {
	sealed, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(sealed) > 512 || len(sealed) < a.cursors.NonceSize() {
		return alloc.ContextRunPlace{}, false
	}

	n := a.cursors.NonceSize()

	body, err := a.cursors.Open(nil, sealed[:n], sealed[n:], contextRunsCursorBinding(applicationID, contextID))
	if err != nil {
		return alloc.ContextRunPlace{}, false
	}

	var c contextRunsCursorJSON
	if err := json.Unmarshal(body, &c); err != nil || c.At == "" || c.ID == "" {
		return alloc.ContextRunPlace{}, false
	}

	at, err := time.Parse(time.RFC3339Nano, c.At)
	if err != nil {
		return alloc.ContextRunPlace{}, false
	}

	return alloc.ContextRunPlace{At: at, ID: c.ID}, true
}
