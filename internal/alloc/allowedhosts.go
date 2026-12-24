package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// ErrAllowedHosts is a list of allowed hosts application.ParseAllowedHosts refuses, or
// one wider than a list it must stay within (application.ErrHostsWiden); the error wraps
// which.
var ErrAllowedHosts = errors.New("alloc: the allowed hosts are not a list the request may name")

// ErrPastBackendLife is a golden whose every host that could run a session of it, room aside,
// lets no session live as long as the request's lifetime with its start and save bounds: no room
// for that golden alone, wrapped beside ErrNoCapacity, so its caller tries an older golden.
var ErrPastBackendLife = errors.New("alloc: no host that could run this golden lets a session live that long")

// ErrSessionTooLong is a session every golden of which answered ErrPastBackendLife: the request's
// to mend, by a shorter lifetime, and no retry changes it.
var ErrSessionTooLong = errors.New("alloc: no host that could run this session lets one live that long")

// ErrAllowedHostsNotEnforced is a session that would run under a list of allowed hosts where no
// host that runs browser sessions enforces one (BrowserHostsWireVersion, #1031): refused, never
// placed where it would reach every public destination, and never worth asking again until a host
// is upgraded. A host that enforces one and has no room is ErrNoCapacity, as any session's.
var ErrAllowedHostsNotEnforced = errors.New("alloc: no host that runs browser sessions enforces a list of " +
	"allowed hosts")

// ErrBrowserHostStarting is a listed session where no host that takes sessions now enforces a list but
// one will: a host whose compute is browser sessions alone (lambda-microvm, dev-docker) is live,
// enforces a list and has not yet said it can start one, as it does once its gateway and its backend
// answer (#2279), or a host of any kind that ran them until it registered again, a moment ago (#2556), or
// one that said it runs them is not in contact, as none is until it registers
// with a control plane that has just started (#2256), or is held out of placement: a wait, which it wraps with ErrNoCapacity, never ErrAllowedHostsNotEnforced, since that
// host's next registration changes the answer.
var ErrBrowserHostStarting = errors.New("alloc: the host that would run this session has not yet said it runs " +
	"browser sessions")

// ErrNoEnforcingHost is a listed session's golden that no host enforcing a list could run (#1031):
// no room for that golden, which it wraps with ErrNoCapacity so a caller trying goldens goes on to
// the next, and never ErrAllowedHostsNotEnforced, which is the session's answer only once every
// golden answered this (browserctl).
var ErrNoEnforcingHost = errors.New("alloc: no host that could run the golden enforces a list of allowed hosts")

// ErrAllowedHostsRequired is a session with no list where server.browsers.require_allowed_hosts
// asks for one: neither its application, its context nor the request names one, and a request
// that names one mends it.
var ErrAllowedHostsRequired = errors.New("alloc: this deployment requires a list of allowed hosts")

// ErrAllowedHostsUnreadable is a stored list of allowed hosts billet did not write: what it
// would admit cannot be told, so it admits nothing until its operator sets it again. It wraps
// application.ErrStoredAllowedHosts, and is the ledger's could-not-tell, never the request's
// fault.
var ErrAllowedHostsUnreadable = fmt.Errorf("alloc: %w", application.ErrStoredAllowedHosts)

// ErrAllowedHostsConflict is a session whose application's and context's lists name no host
// in common (application.ErrHostsDisjoint): the state of the lists it is held to, which no
// change to the request mends.
var ErrAllowedHostsConflict = fmt.Errorf("alloc: %w", application.ErrHostsDisjoint)

// SetApplicationAllowedHosts is an operator's replacement of a standing application's
// allowed hosts (#1031, `billet applications allowed-hosts`): held to
// application.ParseAllowedHosts, recorded in the same transaction, and answered as they
// now are. Nil hosts is no list: its sessions reach every public destination. A list
// equal to the one kept writes and records nothing.
//
// A narrower list holds every session created after it, its contexts' too (each session's
// list is decided where it is recorded); a session already made keeps the list it was
// made with until it ends.
func (a *Allocator) SetApplicationAllowedHosts(ctx context.Context, id string, hosts []string, by string,
) ([]string, error) {
	switch {
	case !edgeSessionID.MatchString(id):
		return nil, ErrApplicationNotFound
	case checkActor(by) != nil:
		return nil, checkActor(by)
	}

	var parsed []string

	if hosts != nil {
		var err error
		if parsed, err = application.ParseAllowedHosts(hosts); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrAllowedHosts, err)
		}
	}

	stored := strings.Join(parsed, " ")

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		r, err := q.ReadApplication(ctx, id)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrApplicationNotFound
		case err != nil:
			return fmt.Errorf("alloc: read application %s: %w", id, err)
		case r.RemovedAt != "":
			return fmt.Errorf("%w: %s", ErrApplicationRemoved, id)
		case r.AllowedHosts == stored:
			// NOTHING CHANGES, and nothing is recorded: a retry is not a change.
			return nil
		}

		n, err := q.SetApplicationAllowedHosts(ctx, ledgerdb.SetApplicationAllowedHostsParams{
			AllowedHosts: stored, ApplicationID: id,
		})
		if err != nil {
			return fmt.Errorf("alloc: set application %s's allowed hosts: %w", id, err)
		}
		if n == 0 {
			return standingOrWhy(ctx, q, id)
		}

		detail := stored
		if detail == "" {
			detail = "none"
		}

		return a.recordApplicationEventTx(ctx, q, id, application.EventAllowedHosts, "", by, detail)
	})
	if err != nil {
		return nil, err
	}

	return parsed, nil
}

// parseAskedAllowedHosts reads a list a request named, nil for none.
func parseAskedAllowedHosts(hosts []string) ([]string, error) {
	if hosts == nil {
		return nil, nil
	}

	parsed, err := application.ParseAllowedHosts(hosts)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAllowedHosts, err)
	}

	return parsed, nil
}

// sessionHostsTx is the one list a session runs under (application.SessionAllowedHosts),
// read in the transaction that records it: its application's list and its context's as
// they are now, and what it asked. A list billet did not write refuses the session, and so
// does no list at all where server.browsers.require_allowed_hosts asks for one. It is read
// before the session's admission, so it answers for itself what admission would: an
// application that does not stand, and a context that is not its application's or is gone,
// as one that does not exist.
func (a *Allocator) sessionHostsTx(ctx context.Context, q state.ReadOps, req BrowserSessionRequest,
) ([]string, error) {
	asked, err := parseAskedAllowedHosts(req.AllowedHosts)
	if err != nil {
		return nil, err
	}

	row, err := q.ReadApplication(ctx, req.ApplicationID)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, ErrApplicationNotFound
	case err != nil:
		return nil, fmt.Errorf("alloc: read application %s: %w", req.ApplicationID, err)
	case row.RemovedAt != "":
		return nil, fmt.Errorf("%w: application %s", ErrApplicationRemoved, req.ApplicationID)
	}

	appHosts, err := storedHostsOf("application "+req.ApplicationID+"'s list, which its operator sets again",
		row.AllowedHosts)
	if err != nil {
		return nil, err
	}

	var contextHosts []string

	if req.ContextID != "" {
		c, err := q.ReadBrowserContext(ctx, req.ContextID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil, ErrBrowserContextNotFound
		case err != nil:
			return nil, fmt.Errorf("alloc: read browser context %s: %w", req.ContextID, err)
		case c.DeletedAt != "" || c.ApplicationID != req.ApplicationID:
			// ANOTHER APPLICATION'S CONTEXT IS ONE THAT DOES NOT EXIST, its list never read out.
			return nil, ErrBrowserContextNotFound
		}

		if contextHosts, err = storedHostsOf("context "+req.ContextID+"'s list, which is written once, so the "+
			"context is deleted and made again", c.AllowedHosts); err != nil {
			return nil, err
		}
	}

	hosts, err := application.SessionAllowedHosts(appHosts, contextHosts, asked)

	switch {
	case errors.Is(err, application.ErrHostsDisjoint):
		return nil, ErrAllowedHostsConflict
	case err != nil:
		return nil, fmt.Errorf("%w: %w", ErrAllowedHosts, err)
	}

	// A DEPLOYMENT THAT REQUIRES A LIST OFFERS NO SESSION WITHOUT ONE.
	if hosts == nil && a.requireAllowedHosts {
		return nil, fmt.Errorf("%w: neither the application, its context nor the request names one",
			ErrAllowedHostsRequired)
	}

	return hosts, nil
}

// storedHostsOf reads a list a row keeps as the list it names, nil for none; a row billet
// did not write is ErrAllowedHostsUnreadable, naming what (whose list, and what mends it),
// which refuses what would run under it.
func storedHostsOf(what, stored string) ([]string, error) {
	hosts, err := application.StoredAllowedHosts(stored)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrAllowedHostsUnreadable, what)
	}

	return hosts, nil
}

// JudgeSessionAllowedHosts answers, from a read, what the transaction that would record req
// answers of its list (#1031): its refusal, or ErrAllowedHostsNotEnforced for a list no host
// that runs browser sessions enforces, or nil. A caller asks it before anything that would tell
// a request to wait (a context's writer, a golden to come), so a session whose list decides it
// is told that first; the transaction judges again, and its answer is the one that holds.
func (a *Allocator) JudgeSessionAllowedHosts(ctx context.Context, req BrowserSessionRequest) error {
	if _, err := parseAskedAllowedHosts(req.AllowedHosts); err != nil {
		return err
	}

	return a.db.View(ctx, func(db querier) error {
		hosts, err := a.sessionHostsTx(ctx, state.ReadQueries(db), req)
		if err != nil || hosts == nil {
			return err
		}

		enforced, err := a.allowedHostsEnforcedTx(ctx, db)
		if err == nil && !enforced.perhaps() {
			err = enforced.refusal()
		}

		return err
	})
}

// listEnforced is whether a host enforces a session's list: yes, or, when none does, whether one
// that will once it has started is live (#2279), or one that said it does takes no session now, whose
// golden's own placement says whether it is one to wait for.
type listEnforced struct {
	yes, starting, away bool
}

// perhaps says whether the answer is a golden's to give: a host enforces the list, or one that is
// away does.
func (e listEnforced) perhaps() bool { return e.yes || (e.away && !e.starting) }

// refusal is the answer of a list no host enforces now: a wait while a host that will is starting,
// else ErrAllowedHostsNotEnforced.
func (e listEnforced) refusal() error {
	if e.starting {
		return fmt.Errorf("%w: %w", ErrNoCapacity, ErrBrowserHostStarting)
	}

	return ErrAllowedHostsNotEnforced
}

// enforcesHosts says whether a node of provider enforces a browser session's list of allowed
// hosts at its wire's step: a host that runs its guests itself does, on its own network rules
// (#1031), and a lambda-microvm node does through the deployment's gateway (ADR-057), at which
// it registers each session with its list before the session answers, the gateway refusing
// every name the list does not hold. No lambda-microvm node ran a session before it did: the
// kind was refused in a configuration until then. A dev-docker node does through its own gateway,
// its sessions' containers on a network that reaches nothing else (#1031).
func enforcesHosts(provider config.ProviderKind) bool {
	return provider.RunsOnHost() || provider == config.ProviderLambdaMicroVM
}

// enforces is enforcesHosts, less the kinds this allocator was told enforce none.
func (a *Allocator) enforces(provider config.ProviderKind) bool {
	return enforcesHosts(provider) && !slices.Contains(a.hostsUnenforced, provider)
}

// lambdaMicroVMStopMargin is what a session on a Lambda MicroVM keeps of its MicroVM's life
// past its lifetime, start and save: the controller's pass that asks its release once its
// deadline has passed, and the stop of its MicroVM, which its save does not count.
const lambdaMicroVMStopMargin = 5 * time.Minute

// LambdaMicroVMSessionLife is the longest a session on a lambda-microvm node lives, with its
// start bound and, when it persists, its save bound: a MicroVM's eight hours, its suspended time
// counted (ADR-057), less its stop margin.
const LambdaMicroVMSessionLife = config.LambdaMicroVMMaxLifetime - lambdaMicroVMStopMargin

// fitsBackendLife says whether req's session fits in what a node of provider lets one live.
func fitsBackendLife(provider config.ProviderKind, req BrowserSessionRequest) bool {
	if provider != config.ProviderLambdaMicroVM {
		return true
	}

	life := req.Lifetime + req.StartWithin
	if req.Persist {
		life += req.SaveTimeout
	}

	return life <= LambdaMicroVMSessionLife
}

// allowedHostsEnforcedTx says whether any live host that runs browser sessions, at a site that
// offers them, enforces a list of allowed hosts (BrowserHostsWireVersion), whatever room it has;
// and, where none does, whether a live one that enforces lists has not yet said it runs them and
// will once it has started (browsersStarting), or one
// that said so takes none now (enforcingHostAwayTx).
func (a *Allocator) allowedHostsEnforcedTx(ctx context.Context, tx querier) (listEnforced, error) {
	var out listEnforced

	nodes, _, err := a.liveNodesGuarded(ctx, tx)
	if err != nil {
		return out, err
	}

	caps, err := readWorkspaceCaps(ctx, tx)
	if err != nil {
		return out, err
	}

	for _, n := range nodes {
		if n.wire < BrowserHostsWireVersion || !a.enforces(n.provider) || !a.browserSiteOffered(n.site) {
			continue
		}

		if c, ok := caps[n.name]; ok && c.browsers {
			return listEnforced{yes: true}, nil
		}

		if _, starting := a.browsersStarting(n, caps[n.name].store); starting {
			out.starting = true
		}
	}

	if !out.starting {
		out.away, err = a.enforcingHostAwayTx(ctx, tx, func(ledgerdb.ListGuestHostsNotPlaceableRow) bool { return true })
	}

	return out, err
}

// restartWithin is how long a host that ran browser sessions is read as starting after a registration
// that says it runs none: past the second of a node's sweeps, five minutes apart and each begun once the
// last is done, after which it reads again what the host can run (#2556).
const restartWithin = 15 * time.Minute

// ranBrowsers is what a host's registration said of running browser sessions, and its golden store.
type ranBrowsers struct {
	said  bool
	store string
}

// restartedHosts is each host that ran browser sessions and registered again saying it runs none, and
// when it first did. IN MEMORY: a control plane that restarts meanwhile forgets it, and answers as it did
// before #2556 until the host says more.
type restartedHosts struct {
	mu    sync.Mutex
	hosts map[string]restartedHost
}

type restartedHost struct {
	at    time.Time
	store string
}

// registered records what name's registration changed: ran is what its last one said, and runs whether
// this one says it runs browser sessions. ONE THAT SAYS NONE AGAIN MOVES NOTHING, so the wait is bounded
// from the first.
func (r *restartedHosts) registered(name string, ran ranBrowsers, runs bool, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()

	maps.DeleteFunc(r.hosts, func(_ string, h restartedHost) bool { return now.Sub(h.at) >= restartWithin })

	switch {
	case runs:
		delete(r.hosts, name)
	case ran.said:
		if r.hosts == nil {
			r.hosts = map[string]restartedHost{}
		}

		r.hosts[name] = restartedHost{at: now, store: ran.store}
	}
}

// before is the golden store name's sessions ran from, where it ran them until a registration less than
// restartWithin ago.
func (r *restartedHosts) before(name string, now time.Time) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	h, ok := r.hosts[name]
	if !ok || now.Sub(h.at) >= restartWithin {
		return "", false
	}

	return h.store, true
}

// browsersStarting says whether n, a live host that says it runs no browser session, is one to wait for,
// and the golden store it will run them from, "" where it has not said. A HOST THAT RUNS NOTHING ELSE says
// it runs them once its gateway and its backend answer, at a registration soon after its first: until then
// it is starting. ONE THAT RUNS OTHER WORK may never say so, and is waited for only where it did before it
// registered again, for restartWithin: it reads what it can run as it starts, and what it needs may not
// answer yet (#2556).
func (a *Allocator) browsersStarting(n nodeRow, said string) (string, bool) {
	store, before := a.restarted.before(n.name, a.now())
	if said != "" {
		store = said
	}

	return store, before || !n.provider.RunsJobs()
}

// guestHostsNotPlaceable is every host that runs guests and takes none now, on what it last said. ONE THAT
// RAN BROWSER SESSIONS UNTIL A MOMENT AGO is judged on what it said then (browsersStarting): cordoned or out
// of contact as it starts, it is waited for as one that never registered again would be.
func (a *Allocator) guestHostsNotPlaceable(ctx context.Context, tx querier) ([]ledgerdb.ListGuestHostsNotPlaceableRow, error) {
	rows, err := state.ReadQueries(tx).ListGuestHostsNotPlaceable(ctx)
	if err != nil {
		return nil, fmt.Errorf("alloc: list the hosts that run guests and take none now: %w", err)
	}

	for i := range rows {
		store, before := a.restarted.before(rows[i].Name, a.now())
		if rows[i].RunsBrowsers == 1 || !before {
			continue
		}

		rows[i].RunsBrowsers = 1
		if rows[i].GoldenStore == "" {
			rows[i].GoldenStore = store
		}
	}

	return slices.DeleteFunc(rows, func(n ledgerdb.ListGuestHostsNotPlaceableRow) bool {
		return n.RunsWorkspaces != 1 && n.RunsBrowsers != 1
	}), nil
}

// enforcingHostAwayTx says whether a host that last said it runs browser sessions, enforces a list,
// is at a site that offers them and is one could admits takes no session now: not in contact, draining
// or cordoned. NOT IN CONTACT IS NOT NOT ENFORCED: only its return can say it no longer does.
func (a *Allocator) enforcingHostAwayTx(ctx context.Context, tx querier,
	could func(ledgerdb.ListGuestHostsNotPlaceableRow) bool,
) (bool, error) {
	away, err := a.guestHostsNotPlaceable(ctx, tx)
	if err != nil {
		return false, err
	}

	return slices.ContainsFunc(away, func(n ledgerdb.ListGuestHostsNotPlaceableRow) bool {
		return n.RunsBrowsers == 1 && n.WireVersion >= BrowserHostsWireVersion && a.enforces(config.ProviderKind(n.Provider)) &&
			a.browserSiteOffered(n.Site) && could(n)
	}), nil
}
