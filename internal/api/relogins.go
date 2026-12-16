package api

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/webauth"
)

// THE RE-LOGIN REPORT (#1565, ADR-062): how often a site signed an application's contexts out,
// against whether each context's address had changed since its last answered keep-alive run. It
// correlates an address's change with a sign-out and proves no cause.

// reloginDays is the window a report covers when none is asked for, in days.
const reloginDays = 7

// ErrReloginTooManyRuns is a report whose application's keep-alives ran more often, within what is
// kept, than one report reads: could-not-tell.
var ErrReloginTooManyRuns = errors.New("api: the application's keep-alives ran more often than a re-login report " +
	"reads")

// ReloginCountResponse is one class's keep-alive runs answered in the report's window.
type ReloginCountResponse struct {
	// Class is what the runs are against their context's previous answered run (signed in, signed
	// out or unknown): same_address, changed_address, or not_comparable (either run's address was not
	// measured, or the context had no answered run before it within the time an address is kept).
	Class browser.ReloginClass `json:"class"`
	// Answered is how many were answered signed_in or signed_out, SignedOut how many signed_out,
	// and Rate SignedOut over Answered, absent where none was answered.
	Answered  int      `json:"answered"`
	SignedOut int      `json:"signed_out"`
	Rate      *float64 `json:"rate,omitempty"`
	// Unknown is how many were answered unknown, counted apart and never as signed in or out.
	Unknown int `json:"unknown"`
}

// ReloginResponse is one keep-alive run answered signed_out at another address than its context's
// previous measured answered run.
type ReloginResponse struct {
	ContextID  string `json:"context_id"`
	ExternalID string `json:"external_id"`
	SessionID  string `json:"session_id"`
	At         string `json:"at"`
	// FromAddress is the previous run's measured address, and ToAddress this run's.
	FromAddress string `json:"from_address"`
	ToAddress   string `json:"to_address"`
}

// ReloginReportResponse is an application's re-login report over [since, until).
type ReloginReportResponse struct {
	Since string `json:"since"`
	Until string `json:"until"`
	// Classes are the window's runs by class: same_address, changed_address, not_comparable.
	Classes []ReloginCountResponse `json:"classes"`
	// Relogins are the changed-address runs answered signed_out, newest first, at most 50; More
	// says older ones were left out.
	Relogins []ReloginResponse `json:"relogins"`
	More     bool              `json:"more,omitempty"`
}

// reloginRoutes are the routes of the re-login report.
func reloginRoutes() []Route {
	return []Route{
		{Method: http.MethodGet, Pattern: "/api/v1/browser/contexts/relogins", OperationID: "browserContextRelogins",
			Summary: "How often the application's contexts' keep-alives found them signed out, against whether " +
				"each context's address had changed; a correlation, never a cause",
			Response: ReloginReportResponse{},
			Parameters: []Parameter{{Name: "days", Description: "the days before now the report covers, 1 to " +
				strconv.Itoa(int(alloc.MaxReloginWindow/(24*time.Hour))) + "; absent, " + strconv.Itoa(reloginDays)}},
			Refusals:       []int{http.StatusBadRequest, http.StatusNotImplemented, http.StatusServiceUnavailable},
			ApplicationKey: true},
	}
}

func (a *API) browserContextRelogins(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	days := reloginDays
	most := int(alloc.MaxReloginWindow / (24 * time.Hour))

	if raw := r.URL.Query().Get("days"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > most {
			a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest,
				"days is a whole number from 1 to " + strconv.Itoa(most)})

			return
		}

		days = n
	}

	report, err := a.contexts.Relogins(r.Context(), g.Principal.ApplicationID, time.Duration(days)*24*time.Hour)

	switch {
	case errors.Is(err, ErrReloginTooManyRuns):
		a.writeRefusal(w, &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
			"the application's keep-alives ran more often in the last 30 days than one report reads, so it " +
				"could not tell"})

		return
	case err != nil:
		a.writeRefusal(w, contextRefusal(err))

		return
	}

	WriteJSON(w, http.StatusOK, reloginResponse(&report))
}

// reloginResponse is report as the API answers it.
func reloginResponse(report *browser.ReloginReport) ReloginReportResponse {
	out := ReloginReportResponse{Since: timeStamp(report.Since), Until: timeStamp(report.Until),
		Classes:  make([]ReloginCountResponse, 0, len(report.Counts)),
		Relogins: make([]ReloginResponse, 0, len(report.Relogins)), More: report.More}

	for _, c := range report.Counts {
		count := ReloginCountResponse{Class: c.Class, Answered: c.Answered, SignedOut: c.SignedOut,
			Unknown: c.Unknown}
		if rate, ok := c.Rate(); ok {
			count.Rate = &rate
		}

		out.Classes = append(out.Classes, count)
	}

	for _, r := range report.Relogins {
		out.Relogins = append(out.Relogins, ReloginResponse{ContextID: r.ContextID, ExternalID: r.ExternalID,
			SessionID: r.SessionID, At: timeStamp(r.At), FromAddress: r.From, ToAddress: r.To})
	}

	return out
}
