package node

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/deadline"
	"github.com/billet-dev/billet/internal/provider"
)

const (
	// unlistedAskTimeout is how long one compute is asked about (#2574), and a round of them takes at most
	// three of it. A question not answered by then is could-not-tell, which keeps its compute reported.
	unlistedAskTimeout = 10 * time.Second
	// unlistedSaidEvery is how often what a drain waits for is named, whatever its sweeps say.
	unlistedSaidEvery = 15 * time.Minute
	// heldAskTimeout is how long one compute held here is asked about (findHeld): longer, for a backend slow to
	// answer must still be able to prove it gone.
	heldAskTimeout = 2 * time.Minute
	// maxHung is how many questions of one name may be out past their time before no other is asked, a round's and a
	// hold's counted apart: each is a goroutine and whatever it waits on.
	maxHung = 4
)

// recordState is what this node last learnt of a job it lost sight of (#2655).
type recordState int

const (
	// recordMissing is a compute nothing shows and nothing proves gone.
	recordMissing recordState = iota + 1
	// recordHere is a job something shows again and that this process does not hold.
	recordHere
	// recordGone is a compute its backend proved gone.
	recordGone
)

// record is one lease this node lost sight of. IT OUTLIVES A "GONE": a list read before that answer may show
// the job, and only the record says the job had been missing, so the sweep takes it up and not for granted.
type record struct {
	state recordState
	// number goes up with everything learnt, so an answer to a question asked before is known to be old.
	number uint64
	// why is what kept it from being proved gone, while it is missing.
	why error
	// since is when it was first lost sight of.
	since time.Time
}

// unlistedComputes is what this node knows of computes the ledger charges it and its backend's list
// leaves out (#2574): a microVM whose jail was taken from under it is in no list and still runs.
//
// UNDER r.mu, THE LOCK OF WHAT THIS PROCESS HOLDS (#2655), so a job is at any moment in one of the two, and what
// reads both reads one state.
type unlistedComputes struct {
	// charged is what the ledger last said it charges this node, true for a workspace's; nil until it has said.
	charged map[string]bool
	// records is what this node lost sight of, by lease. One goes only when a look shows the job and this process
	// holds it, another process of this node holds it, or the ledger, read since, no longer charges it here.
	records map[string]*record
	// number is the last one given to a record.
	number uint64
	// replaced says another process has this node's name: nothing is recorded from then on.
	replaced bool
	// asking is each name's questions.
	asking map[string]*questions
	// heldOut is how many questions about each compute held here have not returned (findHeld).
	heldOut map[string]int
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
	r.mu.Lock()
	defer r.mu.Unlock()

	state := InventoryState{Known: r.unlisted.known, Unreported: r.unlisted.unreported}

	for _, rec := range r.unlisted.records {
		if rec.state == recordMissing {
			state.Untold++
		}
	}

	return state
}

// noteReported counts a round whose inventory the control plane did not take, and forgets them once one is.
func (r *Runner) noteReported(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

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
func (r *Runner) accounted(
	ctx context.Context, listed []*provider.Instance, unproved map[string]error,
) (account, error) {
	if !r.provider.Kind().RunsOnHost() {
		return account{instances: listed}, nil
	}

	// WHAT THE LIST SHOWS IS RECORDED BEFORE ANYTHING ELSE IS ASKED (#2655), and whether or not the charges can be
	// read: only they say that a lease is over.
	named := make(map[string]bool, len(listed))
	for _, inst := range listed {
		named[inst.Name] = true

		if id, ours := provider.LeaseOf(inst.Name); ours {
			r.seen(id)
		}
	}

	// WHAT IS LEARNT AFTER THIS IS NEWER THAN THE CHARGES: a job launched and lost since is not in them.
	r.mu.Lock()
	asOf := r.unlisted.number
	r.mu.Unlock()

	charged, readErr := r.chargedHere(ctx)

	r.mu.Lock()
	if readErr == nil {
		r.unlisted.charged = charged

		for id, rec := range r.unlisted.records {
			workspace, still := charged[id]
			_, may := unproved[provider.InstanceName(id)]

			// A WORKSPACE THE LIST SHOWS IS LOST SIGHT OF NO MORE: no custody ever holds one.
			back := workspace && named[provider.InstanceName(id)]

			if back || !still && !may && rec.number <= asOf {
				delete(r.unlisted.records, id)
			}
		}
	} else {
		charged = r.unlisted.charged
	}
	r.mu.Unlock()

	acct := account{instances: listed[:len(listed):len(listed)]}

	keep := func(id, name string, why error, since time.Time) {
		acct.unseen = append(acct.unseen, stillHere(name))
		acct.instances = append(acct.instances, stillHere(name))

		r.log.Warn("a compute this host's list does not show could not be proved gone; it is reported as still here, "+
			"so its capacity stays held, and it is not adopted; asked again at the next sweep",
			"name", name, "lease", id, "missing_since", since, "error", why)
	}

	for name, why := range unproved {
		if id, ours := provider.LeaseOf(name); ours && !named[name] {
			named[name] = true
			keep(id, name, why, r.missed(id, why))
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
			acct.instances = append(acct.instances, stillHere(name))
			continue
		}

		// RECORDED BEFORE IT IS ASKED ABOUT, so its first "gone" is kept too: a create an earlier process sent may
		// still be on its way. What it answers is recorded as it comes, and only there (settle).
		since := r.lose(id)

		inst, found, err := r.askUnlisted(round, name)

		switch {
		case err != nil:
			keep(id, name, err, since)
		case found:
			acct.instances = append(acct.instances, inst)
		}
	}

	r.mu.Lock()
	r.unlisted.known = true

	// A SUPERSEDED PROCESS WAITS FOR NONE OF THEM: it held none, and the one that replaced it asks.
	if supersededByPlane(readErr) {
		r.unlisted.records = nil
	}
	r.mu.Unlock()

	return acct, readErr
}

// account is what accounted answers.
type account struct {
	// instances is what runs or may still run here.
	instances []*provider.Instance
	// unseen is which of them the backend does not show, and could not prove gone.
	unseen []*provider.Instance
}

// learntLocked records state of id, and answers since when it is lost sight of.
func (r *Runner) learntLocked(id string, state recordState, why error) time.Time {
	if r.unlisted.replaced {
		return time.Time{}
	}

	if r.unlisted.records == nil {
		r.unlisted.records = make(map[string]*record)
	}

	rec := r.unlisted.records[id]
	if rec == nil {
		rec = &record{since: r.now()}
		r.unlisted.records[id] = rec
	}

	r.unlisted.number++
	rec.state, rec.why, rec.number = state, why, r.unlisted.number

	return rec.since
}

// missed is id neither shown nor proved gone.
func (r *Runner) missed(id string, why error) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.learntLocked(id, recordMissing, why)
}

// errNotAsked is a job the list left out, until its backend has answered for it.
var errNotAsked = errors.New("its backend has not said yet whether it still runs")

// newRound is each job said gone, missing until it is proved gone again. EVERY RECORD IS NUMBERED ANEW, so no answer
// to a question asked before this round changes one: it may be of before a start that landed since.
//
// SO A QUESTION MUST BE ABLE TO END BEFORE THE NEXT ROUND, or a job that ended would be held for ever. The node's loop
// sees to it: it begins no sweep while a tend waits (nodeclient's TestNoSweepBeginsWhileATendWaits).
func (r *Runner) newRound() {
	r.mu.Lock()
	defer r.mu.Unlock()

	for id, rec := range r.unlisted.records {
		if rec.state == recordGone {
			rec.state, rec.why = recordMissing, errNotAsked
		}

		r.learntLocked(id, rec.state, rec.why)
	}
}

// lose is id left out of a list, recorded as missing if nothing is known of it, and since when it is recorded.
func (r *Runner) lose(id string) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()

	if rec := r.unlisted.records[id]; rec != nil {
		return rec.since
	}

	return r.learntLocked(id, recordMissing, errNotAsked)
}

// seen is id in the backend's list. ONLY A LEASE THAT WAS LOST SIGHT OF is recorded as here: one that never was is
// its launch's or its recovery's. One whose lease is over goes once the charges say so (accounted).
func (r *Runner) seen(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.unlisted.records[id] == nil {
		return
	}

	if r.holdsLocked(id) {
		delete(r.unlisted.records, id)

		return
	}

	r.learntLocked(id, recordHere, nil)
}

// errUnheld is a job no list showed, which is here again and which this process does not hold yet.
var errUnheld = errors.New("it is here again and this process does not hold it yet")

// holds says whether this process answers for lease id: running, launching or in custody here.
func (r *Runner) holds(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.holdsLocked(id)
}

func (r *Runner) holdsLocked(id string) bool {
	if r.custody[id] != nil || r.launching[id] != nil {
		return true
	}

	for _, lease := range r.runningLease {
		if lease.ID == id {
			return true
		}
	}

	return false
}

// unheld says whether id is a job that came back and that the sweep is to take up.
func (r *Runner) unheld(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	rec := r.unlisted.records[id]

	return rec != nil && rec.state == recordHere
}

// forgetUntold is id answered for by what its lease says: over, held by this process, or another's.
func (r *Runner) forgetUntold(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.unlisted.records, id)
}

// list is the backend's list, with the instances it could not prove ended apart from it (#2574).
func (r *Runner) list(ctx context.Context) ([]*provider.Instance, map[string]error, error) {
	// WHAT A ROUND BEFORE THIS ONE PROVED GONE IS PROVED AGAIN, or is missing: a start an earlier process sent may have
	// landed since. A round that fails or runs out of time so leaves nothing said gone.
	r.newRound()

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

// holdsUntoldLocked says whether a job this node lost sight of may still run here. A stop that asked for a drain would otherwise be told there is nothing left, and take the host apart
// under it.
//
// NOR WHILE WHAT IS CHARGED HAS NEVER BEEN READ, when it could be a workspace's: no recovery has succeeded
// then, so the stop is not called a drain, and one that waited could wait for a workspace. CHARGES THAT CANNOT
// BE READ NOW HOLD NOTHING BY THEMSELVES: each job they named is held or recorded, and a node whose control
// plane is away could not be stopped.
//
// NOT A WORKSPACE'S, which outlives this process whether its list shows it or not (ADR-017): a drain
// that waited for one would wait until its owner ended it.
func (r *Runner) holdsUntoldLocked() bool {
	return r.unlisted.charged != nil && r.lostLocked()
}

// lostLocked says whether a job this node lost sight of may still run here.
func (r *Runner) lostLocked() bool {
	for id, rec := range r.unlisted.records {
		if rec.state != recordGone && !r.unlisted.charged[id] {
			return true
		}
	}

	return false
}

// tendUntold asks again about each, so a drain waiting for one ends once it has, before the next sweep.
// One that is here again is the sweep's to take up (takeUp), which a drain goes on running.
func (r *Runner) tendUntold(ctx context.Context) {
	r.mu.Lock()
	lost := make(map[string]record)
	for id, rec := range r.unlisted.records {
		if rec.state != recordGone && !r.unlisted.charged[id] {
			lost[id] = *rec
		}
	}

	say := len(lost) > 0 && (r.unlisted.said.IsZero() || r.now().Sub(r.unlisted.said) >= unlistedSaidEvery)
	if say {
		r.unlisted.said = r.now()
	}
	r.mu.Unlock()

	round, cancel := context.WithTimeout(ctx, r.unlistedRound())
	defer cancel()

	for id, rec := range lost {
		// HELD NOW, SO CUSTODY'S TO END. One this process holds whose jail is still gone stays counted.
		if rec.state == recordHere && r.holds(id) {
			r.forgetUntold(id)

			continue
		}

		name := provider.InstanceName(id)

		// WHAT IT ANSWERS IS RECORDED as it comes (settle).
		_, found, err := r.askUnlisted(round, name)
		if err == nil && !found {
			continue
		}

		why := err
		if why == nil {
			why = errUnheld
		}

		// SAID HERE TOO, for a drain an upgrade began may wait on it with nobody watching.
		if say {
			r.log.Warn("a compute this host's list does not show may still run here, and a stop or an upgrade of "+
				"this node that drains waits until it ends", "name", name, "lease", id, "missing_since", rec.since,
				"missing_for", r.now().Sub(rec.since).Round(time.Second), "error", why)
		}
	}
}

// letUntoldGo forgets them, for a process another has replaced, which records no other.
func (r *Runner) letUntoldGo() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.unlisted.records, r.unlisted.replaced = nil, true
}

// present is what this host runs or may still run.
type present struct {
	account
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
	acct, readErr := r.accounted(ctx, listed, unproved)

	err := readErr
	if err == nil {
		err = r.reportInventory(ctx, acct.instances, mark)
	}

	r.noteReported(err)

	return present{account: acct, read: readErr == nil}, err
}

// errUnlistedNoAnswer is a backend that did not say in time whether it has a compute.
var errUnlistedNoAnswer = errors.New("the backend did not answer in time whether it still runs")

// errMoved is an answer to a question asked before something else was learnt of the same lease.
var errMoved = errors.New("something else was learnt of it while its backend was asked, so this answer is of before")

// questions is what is asked of the backend about one name.
type questions struct {
	// now is the one under way, and next the one begun once it ends, or its time does.
	now, next *question
	// hung is how many are out past their time.
	hung int
}

// question is one asked of the backend. done closes once it has its answer, or its time has passed without one.
type question struct {
	done chan struct{}
	// over says its answer is in it, under r.mu, and done closed: what comes after changes nothing.
	over bool
	// number is that of the lease's record as it was asked, zero for none.
	number uint64
	// waiting is how many askers still wait for it.
	waiting int

	inst  *provider.Instance
	found bool
	err   error
}

// askUnlisted asks the backend for name, within the bound of the question it is answered by. OUTSIDE THE
// CALLER, since a read of a file does not end with its context: one that hangs costs its own compute's
// capacity and no other's.
//
// NEVER ANSWERED BY A QUESTION BEGUN BEFORE IT ASKED (#2655), whose answer may be of before what it asks about:
// it waits for the next, which everyone who asked meanwhile shares. ONE UNDER WAY AT A TIME FOR EACH NAME,
// apart from any whose time is up, which may never return and which the next does not wait for.
func (r *Runner) askUnlisted(ctx context.Context, name string) (*provider.Instance, bool, error) {
	if ctx.Err() != nil {
		return nil, false, errUnlistedNoAnswer
	}

	r.mu.Lock()

	if r.unlisted.asking == nil {
		r.unlisted.asking = make(map[string]*questions)
	}

	qs := r.unlisted.asking[name]
	if qs == nil {
		qs = &questions{}
		r.unlisted.asking[name] = qs
	}

	if qs.next == nil {
		qs.next = &question{done: make(chan struct{})}
	}
	q := qs.next
	q.waiting++

	// ITS OWN BOUND AND NOT ITS FIRST ASKER'S CONTEXT, whose end is no answer for another that waits.
	r.askNextLocked(context.WithoutCancel(ctx), name, qs)
	r.mu.Unlock()

	select {
	case <-q.done:
	case <-ctx.Done():
		r.mu.Lock()
		over := q.over
		q.waiting--
		r.mu.Unlock()

		// AN ANSWER THAT IS HERE IS TAKEN, whichever of them was seen first.
		if !over {
			return nil, false, errUnlistedNoAnswer
		}
	}

	return q.inst, q.found, q.err
}

// askNextLocked begins name's next question, if there is one, somebody waits for it, and none is under way.
func (r *Runner) askNextLocked(ctx context.Context, name string, qs *questions) {
	if qs.now == nil && qs.next != nil && qs.next.waiting == 0 {
		qs.next = nil
	}

	if qs.now != nil || qs.next == nil {
		if qs.now == nil && qs.hung == 0 {
			delete(r.unlisted.asking, name)
		}

		return
	}

	q := qs.next
	qs.next = nil

	if qs.hung >= maxHung {
		q.over, q.err = true, fmt.Errorf("%w, and %d earlier questions have not returned", errUnlistedNoAnswer, qs.hung)
		close(q.done)

		return
	}

	qs.now = q
	if id, ours := provider.LeaseOf(name); ours {
		q.number = r.numberLocked(id)
	}

	go r.find(ctx, name, qs, q)
}

func (r *Runner) numberLocked(id string) uint64 {
	if rec := r.unlisted.records[id]; rec != nil {
		return rec.number
	}

	return 0
}

// find asks q of the backend and settles it with what comes first, its answer or the end of its time.
func (r *Runner) find(ctx context.Context, name string, qs *questions, q *question) {
	bounded, cancel := context.WithTimeout(ctx, r.unlistedAsk())
	defer cancel()

	stop := context.AfterFunc(bounded, func() {
		r.settle(ctx, name, qs, q, nil, false, errUnlistedNoAnswer, true)
	})

	inst, found, err := r.provider.Find(bounded, name)
	stop()

	// AT ITS BOUND IT IS LATE, though the context has not been told yet (#2342).
	if deadline.Passed(bounded, time.Now()) != nil {
		inst, found, err = nil, false, errUnlistedNoAnswer
	}

	if err == nil && found && inst == nil {
		found, err = false, fmt.Errorf("node: the backend found %s and described nothing", name)
	}

	r.settle(ctx, name, qs, q, inst, found, err, false)
}

// settle is q answered, or late, by which time it has failed. The first of the two decides, and what it says
// is recorded once, whoever waits.
func (r *Runner) settle(ctx context.Context, name string, qs *questions, q *question,
	inst *provider.Instance, found bool, err error, late bool,
) {
	id, ours := provider.LeaseOf(name)

	r.mu.Lock()
	defer r.mu.Unlock()

	if q.over {
		// THE HUNG ONE RETURNED. One whose answer came first was never counted.
		if !late {
			qs.hung--
			r.askNextLocked(ctx, name, qs)
		}

		return
	}

	q.over, q.inst, q.found, q.err = true, inst, found, err

	switch {
	case !ours:
	case r.numberLocked(id) != q.number:
		q.inst, q.found, q.err = nil, false, errMoved
	case q.number == 0:
		// NEVER LOST SIGHT OF, so whoever asked says what that makes of it.
	case err != nil:
		r.learntLocked(id, recordMissing, err)
	case !found && q.waiting == 0:
		// NOBODY WAITS FOR IT, so what asked has gone on as if it were not told; the next asks for itself.
	case !found:
		r.learntLocked(id, recordGone, nil)
	case r.holdsLocked(id):
		delete(r.unlisted.records, id)
	default:
		r.learntLocked(id, recordHere, nil)
	}

	if late {
		qs.hung++
	}

	qs.now = nil
	close(q.done)
	r.askNextLocked(ctx, name, qs)
}

func (r *Runner) unlistedAsk() time.Duration {
	if r.unlistedAskBound > 0 {
		return r.unlistedAskBound
	}

	return unlistedAskTimeout
}

func (r *Runner) heldAsk() time.Duration {
	if r.heldAskBound > 0 {
		return r.heldAskBound
	}

	return heldAskTimeout
}

func (r *Runner) unlistedRound() time.Duration { return 3 * r.unlistedAsk() }

// findHeld asks after compute this process holds, OUTSIDE THE CALLER on a host, as askUnlisted does and for the same
// reason: custody is tended under a lock every destroy takes, and a read that hung would hold them all.
//
// A QUESTION OF ITS OWN, whose answer is its caller's alone: it neither waits for a round's questions nor records
// what they do, so a round beside it takes nothing from it. Its callers hold r.tending, so one is under way at a time
// for each name, apart from any whose time is up.
func (r *Runner) findHeld(ctx context.Context, name string) (*provider.Instance, bool, error) {
	if !r.provider.Kind().RunsOnHost() {
		return r.provider.Find(ctx, name)
	}

	r.mu.Lock()
	out := r.unlisted.heldOut[name]
	if out < maxHung {
		if r.unlisted.heldOut == nil {
			r.unlisted.heldOut = make(map[string]int)
		}
		r.unlisted.heldOut[name]++
	}
	r.mu.Unlock()

	if out >= maxHung {
		return nil, false, fmt.Errorf("%w, and %d earlier questions have not returned", errUnlistedNoAnswer, out)
	}

	type answer struct {
		inst  *provider.Instance
		found bool
		err   error
	}

	bounded, cancel := context.WithTimeout(ctx, r.heldAsk())
	defer cancel()

	answered := make(chan answer, 1)

	go func() {
		inst, found, err := r.provider.Find(bounded, name)

		r.mu.Lock()
		r.unlisted.heldOut[name]--
		if r.unlisted.heldOut[name] == 0 {
			delete(r.unlisted.heldOut, name)
		}
		r.mu.Unlock()

		answered <- answer{inst, found, err}
	}()

	select {
	case a := <-answered:
		// AT ITS BOUND IT IS LATE, though the context has not been told yet (#2342).
		if deadline.Passed(bounded, time.Now()) == nil {
			return a.inst, a.found, a.err
		}
	case <-bounded.Done():
	}

	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}

	return nil, false, errUnlistedNoAnswer
}

func (r *Runner) launchingHere(leaseID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	_, ok := r.launching[leaseID]

	return ok
}

// unlistedRequest is an error while a compute this process does not hold, and could not prove gone, is
// requestID's (#2574). Its lease is reported as this node's, so "nothing here" would be the plane's
// evidence to release it with its guest still running. Asked again here, one said gone before too, so the first
// destroy after the guest ended is answered.
func (r *Runner) unlistedRequest(ctx context.Context, requestID int64) error {
	r.mu.Lock()
	lost := slices.Collect(maps.Keys(r.unlisted.records))
	// NO WORKSPACE IS A REQUEST'S, so one that cannot be read refuses no destroy.
	lost = slices.DeleteFunc(lost, func(id string) bool { return r.unlisted.charged[id] })
	r.mu.Unlock()

	for _, id := range lost {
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

	acct, err := r.accounted(ctx, instances, unproved)
	if err != nil {
		return nil, err
	}

	return leaseIDsOf(acct.instances), nil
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
