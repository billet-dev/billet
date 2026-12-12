package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/webauth"
	"github.com/billet-dev/billet/internal/workspace"
)

// hostChoicesPerMinute bounds how often one person asks for a repository's host choices, each a
// measurement of the fleet.
const hostChoicesPerMinute = 30

// HostChoices is a backend that says which hosts a create of a repository may name (#519): the
// golden the create would start from, by its id, and every host by the judgement a create naming it
// makes, a host such a create would find unavailable left out. task says the create gives its
// agent a task, which raises the wire a host must speak. Each error is a *Refusal it worded, or
// anything else, which is could-not-tell. A backend without it offers no choices.
type HostChoices interface {
	HostChoices(ctx context.Context, owner WorkspaceOwner, repository, golden string, task bool) (string,
		[]alloc.HostChoice, error)
}

// ErrNoGoldenToChoose is a backend's answer for a repository with no golden a create could start
// from, which the route answers in the same words as a repository the caller does not see.
var ErrNoGoldenToChoose = errors.New("api: no golden a create could start from")

// HostChoicesResponse is the hosts a create of a repository may name.
type HostChoicesResponse = apiwire.HostChoicesResponse

// HostChoice is one host a create may name.
type HostChoice = apiwire.HostChoice

var refuseHostsTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
	"too many requests for host choices just now; try again in a minute"}

// workspaceHosts answers the hosts a create of the repository asked for may name: each host's name
// and state, and, for a person who sees the deployment's fleet, its free vCPU and memory, which
// nobody else is shown. A repository the caller does not see is answered as one with no golden.
func (a *API) workspaceHosts(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	o := a.workspaces

	owner, refused := o.owner(g)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}
	hc, ok := o.ws.(HostChoices)
	if !ok {
		a.writeRefusal(w, refuseNotOffered)

		return
	}

	query := r.URL.Query()
	for k := range query {
		if k != "repository" && k != "golden" && k != "task" {
			WriteError(w, http.StatusBadRequest, CodeBadRequest, "the host choices take repository, golden and task")

			return
		}
	}
	repository, golden, task := query.Get("repository"), query.Get("golden"), query.Get("task")
	if org, name, ok := strings.Cut(repository, "/"); !ok || org == "" || name == "" || strings.Contains(name, "/") ||
		len(repository) > 140 {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "repository is owner/name")

		return
	}
	if golden != "" && workspace.CheckID(golden) != nil {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "golden is a golden's id, 32 lowercase hexadecimal digits")

		return
	}
	if task != "" && task != "true" && task != "false" {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "task is true or false")

		return
	}

	if !a.hostAsks.take(personKey(g)) {
		a.writeRefusal(w, refuseHostsTooMany)

		return
	}

	// ANOTHER'S REPOSITORY IS ONE WITH NO GOLDEN, in the words a create gives one: its goldens, and
	// whether it has any, are not the caller's to learn.
	if !g.Scope().Sees(repository) {
		a.writeRefusal(w, refuseNoGoldenToChoose)

		return
	}

	id, choices, err := hc.HostChoices(r.Context(), owner, repository, golden, task == "true")
	switch {
	case errors.Is(err, ErrNoGoldenToChoose):
		a.writeRefusal(w, refuseNoGoldenToChoose)

		return
	case err != nil:
		a.writeRefusal(w, asRefusal(err))

		return
	}

	// THE FREE FIGURES ARE THE FLEET'S, shown only to the people who see it (#519).
	figures := a.seesFleet(g)
	out := HostChoicesResponse{Golden: id, Hosts: make([]HostChoice, 0, len(choices))}
	for _, c := range choices {
		h := HostChoice{Name: c.Name, State: hostState(c.Refusal)}
		if figures {
			vcpu, memory := c.FreeVCPU, int64(c.FreeMemory)
			h.FreeVCPU, h.FreeMemoryBytes = &vcpu, &memory
		}
		out.Hosts = append(out.Hosts, h)
	}

	if refusal := afterRead(r.Context(), g, a.now()); refusal != nil {
		a.writeRefusal(w, refusal)

		return
	}

	WriteJSON(w, http.StatusOK, out)
}

// refuseNoGoldenToChoose is a repository with no golden a create could start from, or one the
// caller does not see, in one answer.
var refuseNoGoldenToChoose = &Refusal{http.StatusConflict, CodeConflict,
	"no published golden of this repository, and no base golden, is one a create could start from"}

// hostState is a choice's state in the API's words.
func hostState(r alloc.HostRefusal) string {
	switch r {
	case "":
		return apiwire.HostRoom
	case alloc.HostFull:
		return apiwire.HostFull
	default:
		return apiwire.HostNoGolden
	}
}

// newHostAsks is the per-person bound on host choices.
func newHostAsks(now func() time.Time) perPerson {
	return perPerson{now: now, span: time.Minute, limit: hostChoicesPerMinute}
}
