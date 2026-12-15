package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/webauth"
)

// fleetPerMinute is how many times one person reads the fleet a minute; a page that shows it
// reads it every five seconds.
const fleetPerMinute = 30

// FleetHost is one host the fleet still expects to answer (#519 phase 5): what it contributes
// and what is charged to it now, as the ledger holds them, never a reading of its load.
type FleetHost struct {
	Name     string `json:"name"`
	Provider string `json:"provider"`
	Site     string `json:"site"`
	// State is serving (in contact and taking work), draining (in contact, cordoned by an
	// operator, finishing what it holds) or offline (not in contact, so what it holds is what
	// the ledger last charged it, not what it is running).
	State FleetHostState `json:"state"`
	// CordonedAt is when an operator cordoned it, RFC 3339, empty when none did.
	CordonedAt         string `json:"cordoned_at"`
	VCPU               int    `json:"vcpu"`
	MemoryBytes        int64  `json:"memory_bytes"`
	ChargedVCPU        int    `json:"charged_vcpu"`
	ChargedMemoryBytes int64  `json:"charged_memory_bytes"`
	// JobLeases is how many of a tier's leases it holds, and Computes how many workspace
	// computes (a workspace's VM, a golden's build, a browser session).
	JobLeases int `json:"job_leases"`
	Computes  int `json:"computes"`
}

// FleetStoreReason is a node's word for the last failure that opened its store's breaker, empty while it is
// closed (internal/lease's CacheStoreReasons, which a test holds this set to).
type FleetStoreReason string

// The reasons a breaker opened.
const (
	StoreClosed  FleetStoreReason = ""
	StoreTimeout FleetStoreReason = "timeout"
	StoreError   FleetStoreReason = "error"
)

// FleetHostState is where a host of the fleet is: in contact and taking work, in contact and cordoned, or out
// of contact.
type FleetHostState string

// The states a host is in.
const (
	HostServing  FleetHostState = "serving"
	HostDraining FleetHostState = "draining"
	HostOffline  FleetHostState = "offline"
)

// FleetTier is one tier's queue as its listener last published it: work GitHub assigned that
// could not be bought room for.
type FleetTier struct {
	Tier string `json:"tier"`
	// Waiting is how many of its jobs wait for room, and WaitingSince when the first began to,
	// RFC 3339, empty when none waits.
	Waiting      int    `json:"waiting"`
	WaitingSince string `json:"waiting_since"`
	// HostShortage says what it waits for is a host, not a limit an operator set.
	HostShortage bool `json:"host_shortage"`
	// Refusal is the allocator's reason for its last refused purchase, empty when it named none.
	Refusal string `json:"refusal"`
	// ObservedAt is when its listener last published its queue, RFC 3339, empty when it never
	// has; Unread says the last it published could not be read. Either is could-not-tell, and
	// Waiting is zero for that reason, never because nothing waits.
	ObservedAt string `json:"observed_at"`
	Unread     bool   `json:"unread"`
}

// FleetStore is one host's word about the cache store it serves its jobs from, as it last
// reported it, in a breaker's words: closed (jobs use the store's caches), open (the store
// stopped answering, so new jobs start cold) or probation (it answered a probe and jobs ask it
// again). A host that never reported one, and one no longer in the fleet, is not listed.
type FleetStore struct {
	Node  string                `json:"node"`
	Store string                `json:"store"`
	State alloc.CacheStoreState `json:"state"`
	// Since is when it entered that state, and ReportedAt when the report arrived, RFC 3339.
	Since      string `json:"since"`
	ReportedAt string `json:"reported_at"`
	// Failures is how many failures opened the breaker, kept through its probation, and Reason the
	// node's word for the last of them, empty while it is closed.
	Failures int              `json:"failures"`
	Reason   FleetStoreReason `json:"reason"`
	// Live is whether the host is in contact; an offline host's word is its last.
	Live bool `json:"live"`
}

// Fleet is the deployment's fleet as its viewers see it.
type Fleet struct {
	Hosts  []FleetHost  `json:"hosts"`
	Tiers  []FleetTier  `json:"tiers"`
	Stores []FleetStore `json:"stores"`
	// MaxVCPU and MaxMemoryBytes are the deployment's ceiling, which caps what every host
	// together may be charged.
	MaxVCPU        int   `json:"max_vcpu"`
	MaxMemoryBytes int64 `json:"max_memory_bytes"`
	// ReadAt is when the ledger was read, RFC 3339.
	ReadAt string `json:"read_at"`
}

// FleetReader reads the deployment's fleet; any error is could-not-tell.
type FleetReader interface {
	Fleet(ctx context.Context) (Fleet, error)
}

// fleetAccess is the fleet's reader and who sees it.
type fleetAccess struct {
	read      FleetReader
	viewer    func(githubID int64) bool
	orgAdmins bool
	people    perPerson
}

// WithFleet serves the fleet to the people viewer says see it (server.edge.fleet.viewers), and,
// where orgAdmins, to an owner of an organisation the deployment serves whole as GitHub said at
// the person's sign-in or last recheck (server.edge.fleet.org_admins), and to nobody else.
func WithFleet(read FleetReader, viewer func(githubID int64) bool, orgAdmins bool) Option {
	return func(a *API) {
		a.fleet = &fleetAccess{read: read, viewer: viewer, orgAdmins: orgAdmins,
			people: perPerson{now: a.now, span: time.Minute, limit: fleetPerMinute}}
	}
}

// fleetSight is whether a grant sees the fleet: yes, no, or could-not-tell.
type fleetSight int

const (
	fleetNo fleetSight = iota
	fleetYes
	fleetUnknown
)

// fleetSightOf is whether g is a person who sees the deployment's fleet: one GitHub knows by an id
// the deployment names, or, where it opts in, one GitHub said owns an organisation it serves
// whole. Owning one is enough whatever the others answered; asked and unanswered with none owned
// is could-not-tell, never not an owner. An application, a token billet minted (approved for
// workspaces, which the fleet route refuses), and a person with no GitHub id never see it.
func (a *API) fleetSightOf(g *webauth.Grant) fleetSight {
	if a.fleet == nil || g.IsApplication() || g.IsToken() {
		return fleetNo
	}
	if id, ok := g.Principal.GitHubID(); ok && a.fleet.viewer(id) {
		return fleetYes
	}
	if !a.fleet.orgAdmins {
		return fleetNo
	}
	admin := g.OrgAdmin()
	switch {
	case !admin.Asked:
		return fleetNo
	case len(admin.Of) > 0:
		return fleetYes
	case !admin.Known:
		return fleetUnknown
	default:
		return fleetNo
	}
}

// seesFleet says the grant sees the fleet, which the session's flag says: could-not-tell is
// not yes.
func (a *API) seesFleet(g *webauth.Grant) bool { return a.fleetSightOf(g) == fleetYes }

var (
	refuseFleetNotShown = &Refusal{http.StatusForbidden, CodeForbidden,
		"the fleet is shown only to the people this deployment names as its fleet viewers"}
	refuseFleetUntold = &Refusal{http.StatusServiceUnavailable, CodeAccessUntold,
		"whether you own an organisation this deployment serves could not be read from GitHub; try again later"}
	refuseFleetTooMany = &Refusal{http.StatusTooManyRequests, CodeTooManyRequests,
		"too many requests for the fleet just now; try again in a minute"}
)

// fleetRead answers the deployment's fleet to one of its viewers. It changes nothing.
func (a *API) fleetRead(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	switch a.fleetSightOf(g) {
	case fleetYes:
	case fleetUnknown:
		a.writeRefusal(w, refuseFleetUntold)

		return
	default:
		a.writeRefusal(w, refuseFleetNotShown)

		return
	}
	if len(r.URL.Query()) != 0 {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "the fleet takes no parameter")

		return
	}
	if !a.fleet.people.take(personKey(g)) {
		a.writeRefusal(w, refuseFleetTooMany)

		return
	}

	f, err := a.fleet.read.Fleet(r.Context())
	// A READ ENDED WITH ITS GRANT is the grant's end, never a failed read, which a client would
	// answer by keeping what it showed.
	if refusal := afterRead(r.Context(), g, a.now()); err != nil && refusal != nil {
		a.writeRefusal(w, refusal)

		return
	}
	if err != nil {
		WriteError(w, http.StatusServiceUnavailable, CodeUnavailable, "the fleet could not be read; try again")

		return
	}
	if f.Hosts == nil {
		f.Hosts = []FleetHost{}
	}
	if f.Tiers == nil {
		f.Tiers = []FleetTier{}
	}
	if f.Stores == nil {
		f.Stores = []FleetStore{}
	}

	body, err := json.Marshal(f)
	if err != nil {
		WriteError(w, http.StatusInternalServerError, apiwire.CodeInternal, "the fleet could not be encoded")

		return
	}

	// THE GRANT AGAIN, once the answer is encoded and before it is written: one ended while the
	// fleet was read or encoded (its ownership lost at a recheck) is told so, never shown it.
	if refusal := afterRead(r.Context(), g, a.now()); refusal != nil {
		a.writeRefusal(w, refusal)

		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	WriteBody(w, append(body, '\n'))
}
