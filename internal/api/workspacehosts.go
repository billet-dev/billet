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

// HostChoices is a backend that says which hosts a create of a repository may name (#519): every
// host by the judgement a create naming it makes, a host such a create would find unavailable left
// out. task says the create gives its agent a task, which raises the wire a host must speak. Each
// error is a *Refusal it worded, ErrNoGoldenToChoose, or anything else, which is could-not-tell. A
// backend without it offers no choices.
type HostChoices interface {
	// HostChoicesOffered says this deployment runs workspaces at all, decided before any
	// repository is looked at.
	HostChoicesOffered() bool
	HostChoices(ctx context.Context, owner WorkspaceOwner, repository, golden, size string, task bool) (
		alloc.HostChoiceSet, error)
}

// ErrNoGoldenToChoose is a backend's answer for a repository with no golden a create could start
// from, which the route answers in the same words as a repository the caller does not see.
var ErrNoGoldenToChoose = errors.New("api: no golden a create could start from")

// HostChoicesResponse is the hosts a create of a repository may name.
type HostChoicesResponse = apiwire.HostChoicesResponse

// HostChoice is one host a create may name.
type HostChoice = apiwire.HostChoice

// GoldenSizeChoice is one size of a repository's goldens a create may ask for.
type GoldenSizeChoice = apiwire.GoldenSizeChoice

var (
	refuseHostsTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"too many requests for host choices just now; try again in a minute"}
	// refuseNoGoldenToChoose is a repository with no golden a create could start from, or one the
	// caller does not see, in one answer.
	refuseNoGoldenToChoose = &Refusal{http.StatusConflict, CodeConflict,
		"no published golden of this repository, and no base golden, is one a create could start from"}
	// refuseHostsToToken is a token's request: it carries no repository a person sees, so nothing
	// says which repositories' choices it may learn.
	refuseHostsToToken = &Refusal{http.StatusForbidden, CodeForbidden,
		"the host choices are shown to a signed-in session; a create from a token may still name a host"}
)

// workspaceHosts answers the hosts a create of the repository asked for may name: each host's name
// and state, and, for a person who sees the deployment's fleet, its free vCPU and memory, which
// nobody else is shown. A repository the caller's session does not see is answered as one with no
// golden, asking the backend nothing; whether the deployment offers choices is decided first, of
// no repository; and every outcome is settled against the grant before it is said.
func (a *API) workspaceHosts(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	o := a.workspaces

	// ONLY A SESSION IS SHOWN THE CHOICES, refused first whatever the deployment offers: a token,
	// billet's own or an issuer's, carries no repository it sees.
	if g.Principal.SessionID == "" {
		a.writeRefusal(w, refuseHostsToToken)

		return
	}

	owner, refused := o.owner(g)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}
	hc, ok := o.ws.(HostChoices)
	if !ok || !hc.HostChoicesOffered() {
		a.writeRefusal(w, refuseNotOffered)

		return
	}

	query := r.URL.Query()
	for k := range query {
		if k != "repository" && k != "golden" && k != "size" && k != "task" {
			WriteError(w, http.StatusBadRequest, CodeBadRequest,
				"the host choices take repository, golden, size and task")

			return
		}
	}
	repository, golden, size, task := query.Get("repository"), query.Get("golden"), query.Get("size"),
		query.Get("task")
	if org, name, ok := strings.Cut(repository, "/"); !ok || org == "" || name == "" || strings.Contains(name, "/") ||
		len(repository) > 140 {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "repository is owner/name")

		return
	}
	if golden != "" && workspace.CheckID(golden) != nil {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "golden is a golden's id, 32 lowercase hexadecimal digits")

		return
	}
	if !printableWord(size, 32) {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "size is a size's name, at most 32 printable characters")

		return
	}
	if size != "" && golden != "" {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "the host choices name a golden or a size, not both")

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
	var (
		choices alloc.HostChoiceSet
		err     error
	)
	if g.Scope().Sees(repository) {
		choices, err = hc.HostChoices(r.Context(), owner, repository, golden, size, task == "true")
	} else {
		err = ErrNoGoldenToChoose
	}

	switch {
	case errors.Is(err, ErrNoGoldenToChoose):
		refused = refuseNoGoldenToChoose
	case err != nil:
		refused = asRefusal(err)
	}

	// THE FREE FIGURES ARE THE FLEET'S, shown only to the people who see it (#519).
	out := HostChoicesResponse{Hosts: make([]HostChoice, 0, len(choices.Hosts))}
	if refused == nil {
		figures := a.seesFleet(g)
		out.Size = choices.Size
		for _, z := range choices.Sizes {
			out.Sizes = append(out.Sizes, GoldenSizeChoice{Name: z.Name, VCPU: z.VCPU, MemoryBytes: int64(z.Memory)})
		}
		for _, c := range choices.Hosts {
			h := HostChoice{Name: c.Name, State: hostState(c.Refusal)}
			if figures {
				vcpu, memory := c.FreeVCPU, int64(c.FreeMemory)
				h.FreeVCPU, h.FreeMemoryBytes = &vcpu, &memory
			}
			out.Hosts = append(out.Hosts, h)
		}
	}

	// SETTLED AGAINST THE GRANT WHATEVER CAME BACK, once the answer is made and before it is
	// written: a sign-in that ended meanwhile hears that, never what the read found.
	if refusal := settle(r.Context(), g, refused, a.now()); refusal != nil {
		a.writeRefusal(w, refusal)

		return
	}

	WriteJSON(w, http.StatusOK, out)
}

// hostState is a choice's state in the API's words.
func hostState(r alloc.HostRefusal) apiwire.HostState {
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
