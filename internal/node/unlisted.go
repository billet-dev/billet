package node

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/provider"
)

const (
	// unlistedAskTimeout is how long one compute is asked about (#2574), and a round of them takes at most
	// three of it. A question not answered by then is could-not-tell, which keeps its compute reported.
	unlistedAskTimeout = 10 * time.Second
	// unlistedSaidEvery is how often what a drain waits for is named, whatever its sweeps say.
	unlistedSaidEvery = 15 * time.Minute
)

// unlistedComputes is what this node knows of computes the ledger charges it and its backend's list
// leaves out (#2574): a microVM whose jail was taken from under it is in no list and still runs.
type unlistedComputes struct {
	mu sync.Mutex
	// charged is what the ledger last said it charges this node, true for a workspace's; nil until it has said.
	charged map[string]bool
	// untold is why each compute the list left out could not be proved gone, as of the last round, and
	// errUnheld for a job of theirs that is here again and that this process has not taken up.
	untold map[string]error
	// asking is each question that has not returned: never asked again beside it.
	asking map[string]*question
	// unreported counts the sweeps and recoveries in a row whose inventory the control plane did not take.
	unreported int
	// said is when tendUntold last named what is waited for.
	said time.Time
	// known says a round has been judged, so what untold holds is an answer and not the lack of one.
	known bool
}

// InventoryState is what this node cannot account for, for its metrics.
type InventoryState struct {
	// Untold is how many computes that its backend does not list could not be proved gone; Known says a round has been judged.
	Untold int
	Known  bool
	// Unreported is how many sweeps in a row reported nothing the control plane took.
	Unreported int
}

// InventoryState answers InventoryState.
func (r *Runner) InventoryState() InventoryState {
	r.unlisted.mu.Lock()
	defer r.unlisted.mu.Unlock()

	state := InventoryState{Known: r.unlisted.known, Unreported: r.unlisted.unreported}

	for _, why := range r.unlisted.untold {
		if !errors.Is(why, errUnheld) {
			state.Untold++
		}
	}

	return state
}

// noteReported counts a round whose inventory the control plane did not take, and forgets them once one is.
func (r *Runner) noteReported(err error) {
	r.unlisted.mu.Lock()
	defer r.unlisted.mu.Unlock()

	if err == nil {
		r.unlisted.unreported = 0
	} else {
		r.unlisted.unreported++
	}
}

// chargedHere is every compute the ledger charges this node, launched, quarantined and workspaces', true
// for a workspace's.
//
// LAUNCHED BEFORE QUARANTINED, and that order must not move: a lease whose holder stops heartbeating
// goes from the first to the second, so read this way it is in one of them whenever it moves.
func (r *Runner) chargedHere(ctx context.Context) (map[string]bool, error) {
	// EACH IS ASKED WHATEVER ANOTHER ANSWERED, so a superseded process hears its verdict from any of them
	// (#1169), where the one that failed for another reason would have hidden it.
	launched, err := r.alloc.LaunchedLeaseIDs(ctx, r.node)
	if err != nil {
		err = fmt.Errorf("node: list leases still open on %s: %w", r.node, err)
	}

	quarantined, qErr := r.alloc.QuarantinedLeaseIDs(ctx, r.node)
	if qErr != nil {
		qErr = fmt.Errorf("node: list quarantined leases on %s: %w", r.node, qErr)
	}

	workspaces, wErr := r.workspaceComputes(ctx)

	if err := errors.Join(err, qErr, wErr); err != nil {
		return nil, err
	}

	charged := make(map[string]bool, len(launched)+len(quarantined)+len(workspaces))

	for _, jobs := range []map[string]bool{launched, quarantined} {
		for id := range jobs {
			charged[id] = false
		}
	}

	for id := range workspaces {
		charged[id] = true
	}

	return charged, nil
}

// accounted is listed and every compute the ledger charges this node that listed leaves out and that is
// not proved gone (#2574). What reads an instance's absence as its end is given this and never the list
// alone; what adopts, destroys or renews is given the list, since such a compute is none of its to hold.
//
// A LIST IS FILES. A backend whose record of a guest is gone lists nothing for it while the guest runs,
// and a lease its host does not report is freed under it. So the backend is asked for each by its exact
// name: "not there" leaves it out, and found, an error or no answer in time keep it.
//
// ONLY WHERE THE COMPUTE IS ON THIS HOST: a cloud's list is that account's own record of what runs, not
// files beside it, and a question for every open lease at every sweep would spend its API's allowance.
//
// AN ERROR SAYS WHAT IS CHARGED COULD NOT BE READ. The answer then covers what was charged when it last
// could be, which keeps what it names and is no report of what it does not.
//
// WHAT THE LIST ITSELF COULD NOT PROVE ENDED (unproved) IS HERE WHETHER OR NOT IT IS CHARGED.
//
// A JOB THAT IS IN THE LIST AGAIN, as once its chroot base is mounted again, is untold until this process
// holds it (errUnheld), since nothing else here says it runs: a drain would end without it and a destroy
// of it would answer that there is nothing here. The sweep takes it up.
//
// Second, it answers which of them the backend does not show.
func (r *Runner) accounted(
	ctx context.Context, listed []*provider.Instance, unproved map[string]error,
) ([]*provider.Instance, []*provider.Instance, error) {
	if !r.provider.Kind().RunsOnHost() {
		return listed, nil, nil
	}

	charged, readErr := r.chargedHere(ctx)

	r.unlisted.mu.Lock()
	if readErr == nil {
		r.unlisted.charged = charged
	} else {
		charged = r.unlisted.charged
	}

	// A COPY, since it is read after the unlock: a drain asks again beside its sweep and forgets one
	// proved gone (tendUntold), and a map written while it is read ends the process.
	before := maps.Clone(r.unlisted.untold)
	r.unlisted.mu.Unlock()

	named := make(map[string]bool, len(listed))
	for _, inst := range listed {
		named[inst.Name] = true
	}

	out := listed[:len(listed):len(listed)]
	untold := make(map[string]error)

	var unseen []*provider.Instance

	keep := func(id, name string, why error) {
		untold[id] = why
		unseen = append(unseen, stillHere(name))
		out = append(out, stillHere(name))

		r.log.Warn("a compute this host's list does not show could not be proved gone; it is reported as still here, "+
			"so its capacity stays held, and it is not adopted; asked again at the next sweep",
			"name", name, "lease", id, "error", why)
	}

	for name, why := range unproved {
		if id, ours := provider.LeaseOf(name); ours && !named[name] {
			named[name] = true
			keep(id, name, why)
		}
	}

	round, cancel := context.WithTimeout(ctx, r.unlistedRound())
	defer cancel()

	// IN NO ORDER, which is a map's, so computes whose questions hang do not use up every round ahead of
	// the same others.
	for id := range charged {
		name := provider.InstanceName(id)
		if named[name] {
			continue
		}

		// ITS LAUNCH IS UNDER WAY IN THIS PROCESS, whatever the backend has made of it so far.
		if r.launchingHere(id) {
			out = append(out, stillHere(name))
			continue
		}

		inst, found, err := r.askUnlisted(round, name)

		switch {
		case err != nil:
			keep(id, name, err)
		case found:
			out = append(out, inst)

			if !charged[id] && !r.holds(id) {
				untold[id] = errUnheld
			}
		}
	}

	for id := range before {
		workspace, still := charged[id]
		if _, again := untold[id]; !again && still && !workspace && named[provider.InstanceName(id)] && !r.holds(id) {
			untold[id] = errUnheld
		}
	}

	r.unlisted.mu.Lock()
	r.unlisted.untold, r.unlisted.known = untold, true

	// A SUPERSEDED PROCESS WAITS FOR NONE OF THEM: it held none, and the one that replaced it asks.
	if supersededByPlane(readErr) {
		r.unlisted.untold = nil
	}
	r.unlisted.mu.Unlock()

	return out, unseen, readErr
}

// errUnheld is a job no list showed, which is here again and which this process does not hold yet.
var errUnheld = errors.New("it is here again and this process does not hold it yet")

// holds says whether this process answers for lease id: running, launching or in custody here.
func (r *Runner) holds(id string) bool {
	return slices.Contains(r.CustodyLeases(), id)
}

// unheld says whether id is a job that came back and that the sweep is to take up.
func (r *Runner) unheld(id string) bool {
	r.unlisted.mu.Lock()
	defer r.unlisted.mu.Unlock()

	return errors.Is(r.unlisted.untold[id], errUnheld)
}

// forgetUntold is id answered for: gone, held by this process, or another's.
func (r *Runner) forgetUntold(id string) {
	r.unlisted.mu.Lock()
	defer r.unlisted.mu.Unlock()

	delete(r.unlisted.untold, id)
}

// list is the backend's list, with the instances it could not prove ended apart from it (#2574).
func (r *Runner) list(ctx context.Context) ([]*provider.Instance, map[string]error, error) {
	instances, err := r.provider.List(ctx)

	unproved, err := provider.SplitUnproved(err)
	if err != nil {
		return nil, nil, err
	}

	return instances, unproved, nil
}

// stillHere is an instance reported because it may still run, of which its name is all that is known.
func stillHere(name string) *provider.Instance {
	return &provider.Instance{ID: name, Name: name, Running: true}
}

// holdsUntold says whether a compute that could not be proved gone may still run here. A stop that asked
// for a drain would otherwise be told there is nothing left, and take the host apart under it.
//
// NOR WHILE WHAT IS CHARGED HAS NEVER BEEN READ, when it could be a workspace's: no recovery has succeeded
// then, so the stop is not called a drain, and one that waited could wait for a workspace.
//
// NOT A WORKSPACE'S, which outlives this process whether its list shows it or not (ADR-017): a drain
// that waited for one would wait until its owner ended it.
func (r *Runner) holdsUntold() bool {
	r.unlisted.mu.Lock()
	defer r.unlisted.mu.Unlock()

	if r.unlisted.charged == nil {
		return false
	}

	for id := range r.unlisted.untold {
		if !r.unlisted.charged[id] {
			return true
		}
	}

	return false
}

// tendUntold asks again about each, so a drain waiting for one ends once it has, before the next sweep.
// One that is here again is the sweep's to take up (takeUp), which a drain goes on running.
func (r *Runner) tendUntold(ctx context.Context) {
	r.unlisted.mu.Lock()
	untold := maps.Clone(r.unlisted.untold)
	maps.DeleteFunc(untold, func(id string, _ error) bool { return r.unlisted.charged[id] })
	say := len(untold) > 0 && (r.unlisted.said.IsZero() || r.now().Sub(r.unlisted.said) >= unlistedSaidEvery)
	if say {
		r.unlisted.said = r.now()
	}
	r.unlisted.mu.Unlock()

	round, cancel := context.WithTimeout(ctx, r.unlistedRound())
	defer cancel()

	for id, why := range untold {
		// HELD NOW, SO CUSTODY'S TO END. One this process holds whose jail is still gone stays counted.
		if errors.Is(why, errUnheld) && r.holds(id) {
			r.forgetUntold(id)

			continue
		}

		name := provider.InstanceName(id)

		if _, found, err := r.askUnlisted(round, name); err != nil || found {
			// SAID HERE TOO, for a drain an upgrade began may wait on it with nobody watching.
			if say {
				r.log.Warn("a compute this host's list does not show may still run here, and a stop or an upgrade of "+
					"this node that drains waits until it ends", "name", name, "lease", id, "error", cmp.Or(err, why))
			}

			continue
		}

		r.forgetUntold(id)
	}
}

// letUntoldGo forgets them, for a process another has replaced.
func (r *Runner) letUntoldGo() {
	r.unlisted.mu.Lock()
	defer r.unlisted.mu.Unlock()

	r.unlisted.untold = nil
}

// present is what this host runs or may still run.
type present struct {
	instances []*provider.Instance
	// unseen is which of them the backend does not show, and could not prove gone.
	unseen []*provider.Instance
	// read says what the ledger charges this node was read for this answer, so an absence here is one.
	read bool
}

// reportHere tells the control plane what this host runs or may still run, and answers it.
//
// NOTHING IS REPORTED WHILE WHAT IS CHARGED CANNOT BE READ (#2574): a list sent alone would free the
// capacity of a guest it leaves out. It is counted, for a node that goes on failing to report holds
// capacity nobody is using.
func (r *Runner) reportHere(
	ctx context.Context, listed []*provider.Instance, unproved map[string]error, mark time.Time,
) (present, error) {
	instances, unseen, readErr := r.accounted(ctx, listed, unproved)

	err := readErr
	if err == nil {
		err = r.reportInventory(ctx, instances, mark)
	}

	r.noteReported(err)

	return present{instances: instances, unseen: unseen, read: readErr == nil}, err
}

// errUnlistedNoAnswer is a backend that did not say in time whether it has a compute.
var errUnlistedNoAnswer = errors.New("the backend did not answer in time whether it still runs")

// question is one asked of the backend. done closes once it has answered, and late once its bound has passed.
type question struct {
	done, late chan struct{}

	inst  *provider.Instance
	found bool
	err   error
}

// askUnlisted asks the backend for name within its bound. OUTSIDE THE CALLER, since a read of a file
// does not end with its context: one that hangs costs its own compute's capacity and no other's.
//
// ONE QUESTION AT A TIME FOR EACH NAME: another asker waits for the same answer, and for none once the
// question's own bound has passed, so one that hangs is waited for once. An asker whose time runs out
// before that leaves it to the others.
func (r *Runner) askUnlisted(ctx context.Context, name string) (*provider.Instance, bool, error) {
	if ctx.Err() != nil {
		return nil, false, errUnlistedNoAnswer
	}

	r.unlisted.mu.Lock()

	q := r.unlisted.asking[name]
	if q == nil {
		q = &question{done: make(chan struct{}), late: make(chan struct{})}

		if r.unlisted.asking == nil {
			r.unlisted.asking = make(map[string]*question)
		}
		r.unlisted.asking[name] = q

		// ITS OWN BOUND AND NOT ITS FIRST ASKER'S CONTEXT, whose end is no answer for another that waits.
		go r.find(context.WithoutCancel(ctx), name, q)
	}
	r.unlisted.mu.Unlock()

	select {
	case <-q.done:
	case <-q.late:
	case <-ctx.Done():
	}

	// AN ANSWER THAT IS HERE IS TAKEN, whichever of them was seen first.
	select {
	case <-q.done:
	default:
		return nil, false, errUnlistedNoAnswer
	}

	if q.err == nil && q.found && q.inst == nil {
		return nil, false, fmt.Errorf("node: the backend found %s and described nothing", name)
	}

	return q.inst, q.found, q.err
}

// find answers q, and lets name be asked about again.
func (r *Runner) find(ctx context.Context, name string, q *question) {
	ctx, cancel := context.WithTimeout(ctx, r.unlistedAsk())
	defer cancel()

	stop := context.AfterFunc(ctx, func() { close(q.late) })
	defer stop()

	q.inst, q.found, q.err = r.provider.Find(ctx, name)

	r.unlisted.mu.Lock()
	delete(r.unlisted.asking, name)
	r.unlisted.mu.Unlock()

	close(q.done)
}

func (r *Runner) unlistedAsk() time.Duration {
	if r.unlistedAskBound > 0 {
		return r.unlistedAskBound
	}

	return unlistedAskTimeout
}

func (r *Runner) unlistedRound() time.Duration { return 3 * r.unlistedAsk() }

func (r *Runner) launchingHere(leaseID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	_, ok := r.launching[leaseID]

	return ok
}

// unlistedRequest is an error while a compute this process does not hold, and could not prove gone, is
// requestID's (#2574). Its lease is reported as this node's, so "nothing here" would be the plane's
// evidence to release it with its guest still running. Asked again here, so the first destroy after the
// guest ended is answered.
func (r *Runner) unlistedRequest(ctx context.Context, requestID int64) error {
	r.unlisted.mu.Lock()
	untold := maps.Clone(r.unlisted.untold)
	r.unlisted.mu.Unlock()

	for id := range untold {
		lease, err := r.alloc.Lease(ctx, id)
		if errors.Is(err, alloc.ErrLeaseNotFound) {
			continue
		}

		if err != nil {
			return fmt.Errorf("node: request %d is unknown to this process, and whether it is that of lease %s, whose "+
				"compute could not be proved gone, could not be read: %w", requestID, id, err)
		}

		if lease.RequestID != requestID {
			continue
		}

		name := provider.InstanceName(id)

		_, found, err := r.askUnlisted(ctx, name)
		if err == nil && found {
			err = errUnheld
		}

		if err != nil {
			return fmt.Errorf("node: request %d's compute %s is not proved gone, so its lease is kept: %w",
				requestID, name, err)
		}
	}

	return nil
}

// Inventory is every lease and workspace compute this host runs or may still run: Instances, and what
// the ledger charges this node that its backend does not list and that is not proved gone (#2574).
//
// WHAT A DRAIN, A DECOMMISSION AND A HOST'S RELEASE READ, so an account that could not be made whole is
// an error, never the list alone.
func (r *Runner) Inventory(ctx context.Context) ([]string, error) {
	instances, unproved, err := r.list(ctx)
	if err != nil {
		return nil, fmt.Errorf("node: list what is running here: %w", err)
	}

	instances, _, err = r.accounted(ctx, instances, unproved)
	if err != nil {
		return nil, err
	}

	return leaseIDsOf(instances), nil
}

// leaseIDsOf is the ids billet's instances are named for, any other name left out.
func leaseIDsOf(instances []*provider.Instance) []string {
	ids := make([]string, 0, len(instances))

	for _, inst := range instances {
		if leaseID, ours := provider.LeaseOf(inst.Name); ours {
			ids = append(ids, leaseID)
		}
	}

	return ids
}
