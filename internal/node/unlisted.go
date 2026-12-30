package node

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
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
	// listTimeout is how long the backend has to list what runs here before the reading has failed (#2655), but for the
	// node loop's own sweep, which gives it longer (#2762), and how long a list runs before it is said to be slow.
	listTimeout = 2 * time.Minute
	// maxLists is how many lists may be out at once, whoever asked and whether their time is past or not.
	maxLists = 8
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
	// mayRun is that its host said that the machine may still run, until a list shows it or its host says it is gone.
	mayRun bool
	// elsewhere is that another process of this node holds it, as the ledger said, for a drain to name.
	elsewhere bool
	// since is when it was first lost sight of.
	since time.Time
	// workspace says it is a workspace's, which no drain waits for, though the ledger charges it no more.
	workspace bool
	// ending is that the sweep ends its machine, which it is recorded for until its stop is confirmed: this process may
	// hold it as running, and no list may ever show it.
	ending bool
}

// unlistedComputes is what this node knows of computes the ledger charges it and its backend's list
// leaves out (#2574): a microVM whose jail was taken from under it is in no list and still runs.
//
// UNDER r.mu, THE LOCK OF WHAT THIS PROCESS HOLDS (#2655), so a job is at any moment in one of the two, and what
// reads both reads one state.
type unlistedComputes struct {
	// charged is what the ledger last said it charges this node, true for a workspace's; nil until it has said.
	charged map[string]bool
	// records is what this node lost sight of, by lease, and what another process of it holds. One goes only when a
	// look shows the job and this process holds it, or the ledger, read since, no longer charges it here.
	records map[string]*record
	// stopped is every lease whose machine is proved over for good, by a confirmed stop or by its absence once it had
	// been seen here, until the ledger charges it here no more and custody has let it go.
	stopped map[string]bool
	// number is the last one given to a record.
	number uint64
	// replaced says another process has this node's name: nothing is recorded from then on.
	replaced bool
	// asking is each name's questions.
	asking map[string]*questions
	// freed is told whenever a question returns, for a round that waits for a place.
	freed chan struct{}
	// heldOut is how many questions about each compute held here have not returned (findHeld).
	heldOut map[string]int
	// watches are those who note each sign from when they began to ask (watchSigns).
	watches map[*signWatch]struct{}
	// unreported counts the sweeps and recoveries in a row whose inventory the control plane did not take.
	unreported int
	// said is when tendUntold last named what is waited for.
	said time.Time
	// unplaced is what the backend showed here that the control plane has not accepted as this node's, until the first
	// recovery.
	unplaced []string
	// listing is how many lists have not returned. listsFailed is how many failed in a row, listsFailedAt since when, and
	// listsWhy why the last one did.
	listing       int
	listsFailed   int
	listsFailedAt time.Time
	listsWhy      error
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

	// AND WHAT IT NAMES AS UNPROVED, so no answer to a question asked before is taken over it.
	since := make(map[string]time.Time, len(unproved))
	for name, why := range unproved {
		if id, ours := provider.LeaseOf(name); ours && !named[name] {
			since[id] = r.missed(id, why)
		}
	}

	// WHAT IS LEARNT AFTER THIS IS NEWER THAN THE CHARGES: a job launched and lost since is not in them.
	r.mu.Lock()
	asOf := r.unlisted.number
	ran := make(map[string]bool, len(r.runningLease))
	for _, lease := range r.runningLease {
		ran[lease.ID] = true
	}
	r.mu.Unlock()

	charged, readErr := r.chargedHere(ctx)

	// over is each job to ask about whose lease is over, or may be, and whose machine may be here.
	var over []string

	r.mu.Lock()
	if readErr == nil {
		before := r.unlisted.charged
		r.unlisted.charged = charged

		for id, rec := range r.unlisted.records {
			workspace, still := charged[id]
			_, may := unproved[provider.InstanceName(id)]
			shown := named[provider.InstanceName(id)]

			rec.workspace = rec.workspace || workspace || before[id]

			// A MACHINE THAT IS HERE, OR MAY BE, IS NOT OVER WITH ITS LEASE, though this list leaves it out: only its
			// host's saying that it is not there ends that. One the list shows is the sweep's to end.
			if !still && !shown && !rec.workspace && (may || rec.mayRun || rec.state == recordHere) {
				if !may {
					over = append(over, id)
				}

				continue
			}

			// A WORKSPACE THE LIST SHOWS IS LOST SIGHT OF NO MORE: no custody ever holds one.
			if workspace && shown || !still && !may && rec.number <= asOf {
				delete(r.unlisted.records, id)
			}
		}

		// AND EACH THAT RUNS HERE AND IS NOT LISTED, though its lease is over, since nobody may ever send a completion
		// for it. NOT ONE THAT STARTED SINCE, which the charges say nothing of.
		for _, lease := range r.runningLease {
			name := provider.InstanceName(lease.ID)
			if _, may := unproved[name]; ran[lease.ID] && !may && !named[name] && !r.unlisted.stopped[lease.ID] {
				over = append(over, lease.ID)
			}
		}

		maps.DeleteFunc(r.unlisted.stopped, func(id string, _ bool) bool {
			_, still := charged[id]
			_, may := unproved[provider.InstanceName(id)]

			// CUSTODY SETTLES ON IT and a job that ran here holds no drain by it, whatever became of the lease, and a list
			// of before the stop is not believed over it.
			return !still && !may && r.custody[id] == nil && !r.runsLocked(id)
		})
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
			keep(id, name, why, since[id])
		}
	}

	// asked is since when each this round asks about is lost sight of.
	asked := make(map[string]time.Time)

	// ONE WHOSE LEASE IS OVER IS ASKED FOR TOO: found, it is the sweep's to end, which no list may ever show it to.
	for _, id := range over {
		asked[id] = r.lose(id)
	}

	for id := range charged {
		name := provider.InstanceName(id)
		if named[name] {
			continue
		}

		if r.stoppedHere(id) {
			continue
		}

		// ITS LAUNCH IS UNDER WAY IN THIS PROCESS, whatever the backend has made of it so far.
		if r.launchingHere(id) {
			acct.instances = append(acct.instances, stillHere(name))
			continue
		}

		// RECORDED BEFORE IT IS ASKED ABOUT, so its first "gone" is kept too: a create an earlier process sent may
		// still be on its way. What it answers is recorded as it comes, and only there (settle).
		asked[id] = r.lose(id)
	}

	for id, said := range r.askRound(ctx, slices.Collect(maps.Keys(asked))) {
		switch {
		case said.err != nil:
			keep(id, provider.InstanceName(id), said.err, asked[id])
		case said.found:
			acct.instances = append(acct.instances, said.inst)
			acct.found = append(acct.found, said.inst)
		default:
			acct.gone = append(acct.gone, id)
		}
	}

	r.mu.Lock()
	r.unlisted.known = true

	// A SUPERSEDED PROCESS WAITS FOR NONE OF THEM: it held none, and the one that replaced it asks.
	if supersededByPlane(readErr) {
		r.unlisted.records = nil
	}
	r.mu.Unlock()

	r.lookAgain(&acct)

	return acct, readErr
}

// lookAgain puts back into acct each it leaves out that a sign came of since. ALL OF THEM AT ONCE, AND BY WHOEVER ACTS ON
// WHAT IT LEAVES OUT, right before: what came first takes time.
func (r *Runner) lookAgain(acct *account) {
	for _, id := range r.notGone(acct.gone) {
		name := provider.InstanceName(id)
		acct.unseen = append(acct.unseen, stillHere(name))
		acct.instances = append(acct.instances, stillHere(name))
		acct.gone = slices.DeleteFunc(acct.gone, func(g string) bool { return g == id })

		r.log.Info("a compute that its host said is not there was seen since, so it is kept", "name", name, "lease", id)
	}
}

// account is what accounted answers.
type account struct {
	// instances is what runs or may still run here.
	instances []*provider.Instance
	// unseen is which of them the backend does not show, and could not prove gone.
	unseen []*provider.Instance
	// found is which of them the list left out and the backend has when it is asked by name, held here or not.
	found []*provider.Instance
	// gone is each lease left out because its host said that its machine is not there (lookAgain).
	gone []string
}

// learntLocked records state of id, and answers since when it is lost sight of.
func (r *Runner) learntLocked(id string, state recordState, why error) time.Time {
	// ONE WHOSE STOP WAS CONFIRMED IS NEVER LOST SIGHT OF AGAIN, by a sweep or a recovery that began before it (#2655).
	if r.unlisted.replaced || r.unlisted.stopped[id] {
		return time.Time{}
	}

	if r.unlisted.records == nil {
		r.unlisted.records = make(map[string]*record)
	}

	rec := r.unlisted.records[id]
	if rec == nil {
		rec = &record{since: r.now(), workspace: r.unlisted.charged[id]}
		r.unlisted.records[id] = rec
	}

	// THAT IT IS HERE OR MAY RUN STANDS UNTIL IT IS SAID GONE: a lookup that failed since says nothing of it. NOT OF ONE
	// ANOTHER PROCESS HOLDS, whose lease is over only once that process ended it.
	switch {
	case errors.Is(why, provider.ErrMayRun):
		rec.mayRun = true
	case state == recordGone:
		rec.mayRun = false
	case state == recordHere:
		rec.mayRun = !rec.elsewhere
	case state == recordMissing && rec.mayRun:
		why = errStillMayRun
	}

	r.unlisted.number++
	rec.state, rec.why, rec.number = state, why, r.unlisted.number

	return rec.since
}

// errStillMayRun is a job whose host has not been heard of it since it said that the machine may still run.
var errStillMayRun = fmt.Errorf("its host has said nothing of it since: %w", provider.ErrMayRun)

// workspaceLocked says whether id is a workspace's, as far as the ledger ever said here.
func (r *Runner) workspaceLocked(id string) bool {
	rec := r.unlisted.records[id]

	return r.unlisted.charged[id] || rec != nil && rec.workspace
}

// missed is id neither shown nor proved gone.
func (r *Runner) missed(id string, why error) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()

	if isSign(false, why) {
		r.signLocked(id)
	}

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

	r.seenLocked(id)
}

func (r *Runner) seenLocked(id string) {
	r.signLocked(id)

	if r.unlisted.records[id] == nil {
		return
	}

	if r.holdsLocked(id) {
		delete(r.unlisted.records, id)

		return
	}

	r.learntLocked(id, recordHere, nil)
}

// isSign says whether an answer says that a machine is here, or may be.
func isSign(found bool, err error) bool {
	return err == nil && found || errors.Is(err, provider.ErrMayRun)
}

// signLocked is a sign that id's machine is here, or may be: shown, found, started, said to run perhaps or held by
// another process. THE ONE RULE FOR ANY TWO ANSWERS (#2655): "not there" counts only where it was asked after the last
// sign, however late either of them comes. So the question that is out has been overtaken, and custody counts anew.
//
// NOT OF ONE PROVED OVER FOR GOOD, whose lease gets no other: that look is older than its end.
func (r *Runner) signLocked(id string) {
	if !r.provider.Kind().RunsOnHost() || r.unlisted.stopped[id] {
		return
	}

	if qs := r.unlisted.asking[provider.InstanceName(id)]; qs != nil && qs.now != nil {
		qs.now.overtaken = true
	}

	for watch := range r.unlisted.watches {
		watch.of[id] = true
	}

	// ITS LAUNCH'S CLEANUP IS NO CUSTODY YET, and hands it what it was told.
	if l := r.launching[id]; l != nil {
		l.signs++
	}

	if c := r.custody[id]; c != nil {
		c.signs++
		// ITS ABSENCE MAY HAVE BEEN BELIEVED ALREADY, and only its release have failed.
		c.unconfirmed.Store(true)
	}
}

// signWatch is which leases a sign came of since it was begun.
type signWatch struct {
	of map[string]bool
	// launched is each lease whose launch was under way as it was begun, or began since.
	launched map[string]bool
}

// watchSigns notes each lease a sign comes of until the watch is dropped, for one who asks about many and acts on all of
// the answers at once.
func (r *Runner) watchSigns() *signWatch {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.unlisted.watches == nil {
		r.unlisted.watches = make(map[*signWatch]struct{})
	}

	watch := &signWatch{of: make(map[string]bool), launched: make(map[string]bool)}
	for id := range r.launching {
		watch.launched[id] = true
	}

	r.unlisted.watches[watch] = struct{}{}

	return watch
}

// launchedSince says whether this process was launching id at some time since the watch was begun.
func (r *Runner) launchedSince(watch *signWatch, id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return watch.launched[id]
}

// signed drops the watch, and answers which leases a sign came of.
func (r *Runner) signed(watch *signWatch) map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.unlisted.watches, watch)

	return watch.of
}

// lateLocked is hereLocked for an answer that may come when whatever asked is over: a job nothing here knows of any more
// is recorded, so that a drain waits for it and the sweep takes it up or ends it.
func (r *Runner) lateLocked(id string, err error) {
	if r.unlisted.records[id] != nil || r.holdsLocked(id) {
		r.hereLocked(id, err)

		return
	}

	r.signLocked(id)

	state := recordHere
	if err != nil {
		state = recordMissing
	}

	r.learntLocked(id, state, err)
}

// hereLocked is a sign of id in an answer: found, or for provider.ErrMayRun that it may run. ONE WITH NO RECORD GETS
// NONE: it is held, or was never lost sight of, or its lease is over.
func (r *Runner) hereLocked(id string, err error) {
	r.signLocked(id)

	switch {
	case r.unlisted.records[id] == nil:
	case err != nil:
		r.learntLocked(id, recordMissing, err)
	case r.holdsLocked(id) && !r.unlisted.records[id].ending:
		delete(r.unlisted.records, id)
	default:
		r.learntLocked(id, recordHere, nil)
	}
}

// shownLocked is each sign in what a list answered.
func (r *Runner) shownLocked(listed []*provider.Instance, err error) {
	unproved, err := provider.SplitUnproved(err)
	if err != nil {
		return
	}

	for _, inst := range listed {
		if id, ours := provider.LeaseOf(inst.Name); ours {
			r.hereLocked(id, nil)
		}
	}

	for name, why := range unproved {
		if id, ours := provider.LeaseOf(name); ours && isSign(false, why) {
			r.hereLocked(id, why)
		}
	}
}

// notGone is which of ids, each said not to be there in this round, may be here after all: a sign may have come while the
// round asked about the others.
func (r *Runner) notGone(ids []string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
		rec := r.unlisted.records[id]

		return r.unlisted.replaced || r.unlisted.stopped[id] || rec != nil && rec.state == recordGone
	})
}

// errUnheld is a job that is here and that this process does not hold.
var errUnheld = errors.New("it is here, and this process does not hold it")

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

	return r.runsLocked(id)
}

// runsMachine says whether this process starts or runs the machine of name, and has no proof that it is over.
func (r *Runner) runsMachine(name string) bool {
	id, ours := provider.LeaseOf(name)

	r.mu.Lock()
	defer r.mu.Unlock()

	return ours && (r.launching[id] != nil || r.runsLocked(id) && !r.unlisted.stopped[id])
}

// runsLocked says whether lease id's job was started here and not completed yet. The caller holds r.mu.
func (r *Runner) runsLocked(id string) bool {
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

// errHeldByAnother is a job another process of this node holds, which nothing here ends or answers for.
var errHeldByAnother = errors.New("another process of this node holds it")

// leaveToHolderLocked records id as here where another process of this node holds its lease and this one does not: that
// process ends it, but a destroy or a drain that asks this one is not told there is nothing (#2655). ONLY ON A HOST,
// whose backend's word that it is gone can be believed. The caller holds r.mu.
func (r *Runner) leaveToHolderLocked(id string) {
	if !r.provider.Kind().RunsOnHost() || r.holdsLocked(id) {
		return
	}

	// WHATEVER WAS LEARNT BEFORE, one said gone too: that another process holds it is newer.
	r.signLocked(id)
	r.learntLocked(id, recordHere, errHeldByAnother)

	if rec := r.unlisted.records[id]; rec != nil {
		rec.mayRun, rec.elsewhere = false, true
	}
}

// toldElsewhere is the ledger's word that another process of this node holds id, whoever asked: a sign that it may run,
// over a "not there" that was settled already too.
func (r *Runner) toldElsewhere(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.signLocked(id)

	if rec := r.unlisted.records[id]; rec != nil && rec.state == recordGone {
		r.learntLocked(id, recordMissing, errHeldByAnother)
	}

	r.leaveToHolderLocked(id)
}

// forgetUntold is id held by this process, whose custody says what becomes of it.
func (r *Runner) forgetUntold(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.unlisted.records, id)
}

// list is the backend's list, with the instances it could not prove ended apart from it (#2574).
func (r *Runner) list(ctx context.Context) ([]*provider.Instance, map[string]error, error) {
	return r.listWithin(ctx, 0, nil)
}

// listWithin is list with limit to answer, zero for listTimeout, and given up once giveUp closes.
func (r *Runner) listWithin(
	ctx context.Context, limit time.Duration, giveUp <-chan struct{},
) ([]*provider.Instance, map[string]error, error) {
	// WHAT A ROUND BEFORE THIS ONE PROVED GONE IS PROVED AGAIN, or is missing: a start an earlier process sent may have
	// landed since. A round that fails or runs out of time so leaves nothing said gone.
	r.newRound()

	instances, err := r.listInTime(ctx, limit, giveUp)

	unproved, err := provider.SplitUnproved(err)

	// WHAT ENDED WITH ITS CALLER says nothing of the backend, one whose time is up and has not been told yet too (#2342).
	if err == nil || deadline.Passed(ctx, time.Now()) == nil {
		r.noteList(err)
	}

	if err != nil {
		return nil, nil, err
	}

	return instances, unproved, nil
}

// errListNoAnswer is a backend that did not list what runs here in time.
var errListNoAnswer = errors.New("the backend did not list what runs here in time")

// noAnswerWithin is errListNoAnswer with the time it had, and what to look at.
func noAnswerWithin(limit time.Duration) error {
	return fmt.Errorf("%w, which was %s, so this reading has failed and the next asks anew; "+slowList,
		errListNoAnswer, limit)
}

// errListGivenUp is a list given up for what waited for it.
var errListGivenUp = errors.New("the list of what runs here was given up, since a command or this node's " +
	"registration waited for it, so this reading has failed and the next asks anew; " + slowList)

// errListsOut is a list that was not asked for, since maxLists before it have not returned.
var errListsOut = fmt.Errorf("%d earlier lists of what runs here have not returned, so none was asked for; "+slowList,
	maxLists)

// slowList is what to look at on a host whose backend does not list in time.
const slowList = "if it goes on, see on this host how long the backend itself takes (`docker ps --all`, or for " +
	"Firecracker a VMM that does not answer, each given 10 s and eight asked at once, or a launch, stop or suspension " +
	"that hangs, which a list waits for) and what `billet check` says"

// listInTime asks a backend on this host for its list within limit, zero for listTimeout, until giveUp closes. OUTSIDE THE CALLER, since a read of a file does
// not end with its context, and one that never returned held every later sweep and a drain with it (#2655). What a late
// one answers is dropped: the readings since are newer.
func (r *Runner) listInTime(
	ctx context.Context, limit time.Duration, giveUp <-chan struct{},
) ([]*provider.Instance, error) {
	if !r.provider.Kind().RunsOnHost() {
		return r.listRemote(ctx, limit, giveUp)
	}

	if limit <= 0 {
		limit = r.listBound()
	}

	// NOTHING IS ASKED FOR A CALLER WHOSE TIME IS UP, which would take a place.
	if err := deadline.Passed(ctx, time.Now()); err != nil {
		return nil, err
	}

	select {
	case <-giveUp:
		return nil, errListGivenUp
	default:
	}

	r.mu.Lock()
	out := r.unlisted.listing
	if out < maxLists {
		r.unlisted.listing++
	}
	r.mu.Unlock()

	if out >= maxLists {
		return nil, errListsOut
	}

	type answer struct {
		instances []*provider.Instance
		err       error
	}

	asked, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	answered := make(chan answer, 1)

	go func() {
		instances, err := r.provider.List(asked)

		// ITS PLACE IS GIVEN BACK ONLY HERE, however late, AND WHAT IT SHOWS IS A SIGN then too.
		r.mu.Lock()
		r.unlisted.listing--
		instances = r.byMachineLocked(instances)
		r.shownLocked(instances, err)
		r.mu.Unlock()

		answered <- answer{instances, err}
	}()

	// SAID ONCE, while the list may still answer: a sweep's own has longer than listTimeout.
	slow := time.AfterFunc(r.listBound(), func() {
		if asked.Err() == nil {
			r.log.Warn("still listing what runs on this host; nothing it lost sight of is recovered until that "+
				"answers. "+slowList, "after", r.listBound(), "given", limit)
		}
	})
	defer slow.Stop()

	select {
	case <-giveUp:
		return nil, errListGivenUp
	case a := <-answered:
		// ONE THAT CAME AT ITS BOUND IS LATE, though the context has not been told yet (#2342).
		if deadline.Passed(asked, time.Now()) == nil {
			return a.instances, a.err
		}
	case <-asked.Done():
	}

	if err := deadline.Passed(ctx, time.Now()); err != nil {
		return nil, err
	}

	return nil, noAnswerWithin(limit)
}

// listRemote asks a backend elsewhere, whose calls end with their context, until giveUp closes, and within limit where
// one is given.
func (r *Runner) listRemote(
	ctx context.Context, limit time.Duration, giveUp <-chan struct{},
) ([]*provider.Instance, error) {
	bounded := ctx

	if limit > 0 {
		within, end := context.WithTimeoutCause(ctx, limit, noAnswerWithin(limit))
		defer end()

		bounded = within
	}

	asked, cancel := context.WithCancelCause(bounded)
	defer cancel(nil)

	go func() {
		select {
		case <-giveUp:
			cancel(errListGivenUp)
		case <-asked.Done():
		}
	}()

	instances, err := r.provider.List(asked)
	if cause := context.Cause(asked); err != nil && (errors.Is(cause, errListGivenUp) || errors.Is(cause, errListNoAnswer)) {
		return nil, cause
	}

	return instances, err
}

func (r *Runner) listBound() time.Duration {
	if r.listTimeoutBound > 0 {
		return r.listTimeoutBound
	}

	return listTimeout
}

// noteList counts the lists that failed in a row, for a drain to name.
func (r *Runner) noteList(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if err == nil {
		r.unlisted.listsFailed, r.unlisted.listsFailedAt, r.unlisted.listsWhy = 0, time.Time{}, nil

		return
	}

	if r.unlisted.listsFailed == 0 {
		r.unlisted.listsFailedAt = r.now()
	}

	r.unlisted.listsFailed++
	r.unlisted.listsWhy = err
}

// noteUnplaced records what the backend showed and the control plane has not accepted, before the first recovery;
// unproved is what the backend could not prove ended.
func (r *Runner) noteUnplaced(listed []*provider.Instance, unproved map[string]error) {
	var names []string

	if !r.recovered.Load() {
		for _, inst := range listed {
			names = append(names, inst.Name)
		}

		for name := range unproved {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.unlisted.unplaced = names
}

// Awaited names what a drain of this node waits for, each lease with its request where this process knows it, what is
// known of its machine and since when (#2655).
func (r *Runner) Awaited() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	// held is each lease this process answers for, by the request it runs, zero where that is not known.
	held := make(map[string]int64)

	for id, c := range r.custody {
		held[id] = c.requestID
	}

	for id, c := range r.launching {
		held[id] = c.requestID
	}

	for request, lease := range r.runningLease {
		inst := r.running[request]
		if inst == nil || r.stoppedProved[inst.Name] || r.unlisted.stopped[lease.ID] {
			continue
		}

		held[lease.ID] = request
	}

	var out []string

	for id, request := range held {
		said := id
		if request != 0 {
			said += fmt.Sprintf(" (request %d)", request)
		}

		said += " held here"

		// ITS HOST'S WORD IS SAID BESIDE IT: one that is gone is passed over above, once that is settled.
		switch rec := r.unlisted.records[id]; {
		case rec == nil:
		case rec.state == recordMissing:
			said += ", and its host has not said whether its machine is gone, first lost sight of at " + sinceOf(rec)
		case rec.state == recordGone:
			said += ", and its host says that its machine is gone"
		}

		out = append(out, said)
	}

	missing := 0

	for id, rec := range r.unlisted.records {
		_, ours := held[id]
		if ours && rec.state == recordMissing {
			missing++
		}

		if ours || rec.state == recordGone || r.unlisted.charged == nil || r.workspaceLocked(id) {
			continue
		}

		switch {
		case rec.state == recordMissing:
			missing++
			out = append(out, id+" missing since "+sinceOf(rec))
		case rec.elsewhere:
			out = append(out, id+" held by another process of this node")
		default:
			out = append(out, id+" here again and not held yet, lost sight of at "+sinceOf(rec))
		}
	}

	if n := r.unlisted.listsFailed; n > 1 {
		out = append(out, fmt.Sprintf("this host's list has failed %d times in a row since %s, with %d job(s) missing: %v",
			n, r.unlisted.listsFailedAt.UTC().Format(time.RFC3339), missing, r.unlisted.listsWhy))
	}

	slices.Sort(out)

	return out
}

// Unplaced names each machine this process saw here, or that its host could not prove ended, and could not place. No
// drain waits for one for this alone, and a stop that could not tell names them (#2655).
func (r *Runner) Unplaced() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	var out []string

	for _, name := range r.unlisted.unplaced {
		if id, ours := provider.LeaseOf(name); ours && r.holdsLocked(id) {
			continue
		}

		out = append(out, name+" is or may be here, and the control plane has not said that it is this node's")
	}

	slices.Sort(out)

	return out
}

func sinceOf(rec *record) string { return rec.since.UTC().Format(time.RFC3339) }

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
		if rec.state != recordGone && !r.workspaceLocked(id) {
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
		// HELD NOW, SO CUSTODY'S TO END. One this process holds whose jail is still gone stays counted.
		if rec.state == recordHere && r.holdsLocked(id) && !rec.ending {
			delete(r.unlisted.records, id)

			continue
		}

		if rec.state != recordGone && !r.workspaceLocked(id) {
			lost[id] = *rec
		}
	}

	say := len(lost) > 0 && (r.unlisted.said.IsZero() || r.now().Sub(r.unlisted.said) >= unlistedSaidEvery)
	if say {
		r.unlisted.said = r.now()
	}
	r.mu.Unlock()

	unread := false

	// WHAT EACH ANSWERS IS RECORDED as it comes (settle).
	for id, answer := range r.askRound(ctx, slices.Collect(maps.Keys(lost))) {
		rec := lost[id]

		if answer.err == nil && !answer.found {
			continue
		}

		// THE FIRST LEASE THAT CANNOT BE READ IS THE LAST ASKED FOR, for a control plane that is away would hold up the
		// tend once for each.
		if answer.err != nil && !unread {
			over, err := r.forgetOver(ctx, id)
			if over {
				continue
			}

			unread = err != nil
		}

		why := answer.err
		if why == nil {
			why = errUnheld
		}

		// SAID HERE TOO, for a drain an upgrade began may wait on it with nobody watching.
		if say {
			r.log.Warn("a compute that this process does not hold may still run here, and a stop or an upgrade of "+
				"this node that drains waits until it ends", "name", provider.InstanceName(id), "lease", id,
				"missing_since", rec.since, "missing_for", r.now().Sub(rec.since).Round(time.Second), "error", why)
		}
	}
}

// forgetOver forgets a job that its backend gives no answer about once its lease is over, and says whether it did.
// ASKED OF THE LEDGER, for a host that answers nothing: no sweep reads its charges then, so a job that ended, here or in
// another process of this node, would hold a drain for ever.
//
// NOT ONE WHOSE BACKEND SAYS THAT IT MAY STILL RUN: that is an answer, whatever became of its lease.
func (r *Runner) forgetOver(ctx context.Context, id string) (bool, error) {
	if _, err := r.alloc.Lease(ctx, id); err == nil {
		return false, nil
	} else if !errors.Is(err, alloc.ErrLeaseNotFound) {
		return false, err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	rec := r.unlisted.records[id]
	if rec != nil && (rec.state != recordMissing || rec.mayRun) {
		return false, nil
	}

	delete(r.unlisted.records, id)

	return true, nil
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

	if err == nil {
		listed, unproved = nil, nil
	}

	r.noteUnplaced(listed, unproved)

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
	// overtaken says a sign that the machine is here, or may be, came since it was asked (signLocked).
	overtaken bool
	// job says it was asked about a job this process held, or had lost sight of.
	job bool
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
func (r *Runner) askUnlisted(ctx context.Context, name string) (bool, error) {
	said := r.ask(ctx, name)()

	return said.found, said.err
}

// answer is what a backend said of one compute.
type answer struct {
	inst  *provider.Instance
	found bool
	err   error
}

// maxRoundOut is how many questions a round lets be out at once, those left from earlier rounds among them.
const maxRoundOut = 8

// roundOut is maxRoundOut, and one for Tart, whose lookup is its whole list behind a lock of its own: several would
// spend their time waiting for each other.
func (r *Runner) roundOut() int {
	if r.provider.Kind() == config.ProviderTart {
		return 1
	}

	return maxRoundOut
}

// askRound asks after the compute of each lease of ids, within a round's time, and answers what was said of each.
//
// SEVERAL AT ONCE, since the next round believes none of these answers: asked one after the other, more jobs than a
// round has time for would never all be said gone in one (#2655). ONE IS ALWAYS LET OUT, though questions that hang
// take up all the others' places: each costs its own compute's capacity and no other's.
//
// IN THE ORDER GIVEN, which is a map's and so none, or computes whose questions hang would use up every round ahead
// of the same others.
func (r *Runner) askRound(ctx context.Context, ids []string) map[string]answer {
	round, cancel := context.WithTimeout(ctx, r.unlistedRound())
	defer cancel()

	type said struct {
		id string
		answer
	}

	all, answers, mine := make(map[string]answer, len(ids)), make(chan said, len(ids)), 0

	r.mu.Lock()
	if r.unlisted.freed == nil {
		r.unlisted.freed = make(chan struct{}, 1)
	}
	freed := r.unlisted.freed
	r.mu.Unlock()

	take := func(s said) {
		all[s.id] = s.answer
		mine--
	}

	for _, id := range ids {
		// FOR A PLACE, WHOEVER LEAVES IT: an earlier round's question that returns is no answer of this one's.
		for mine > 0 && r.questionsOut() >= r.roundOut() {
			select {
			case s := <-answers:
				take(s)
			case <-freed:
			}
		}

		wait := r.ask(round, provider.InstanceName(id))
		mine++

		go func() { answers <- said{id, wait()} }()
	}

	for mine > 0 {
		take(<-answers)
	}

	return all
}

// questionsOut is how many questions have not returned, those past their time too.
func (r *Runner) questionsOut() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := 0
	for _, qs := range r.unlisted.asking {
		out += qs.hung
		if qs.now != nil {
			out++
		}
	}

	return out
}

// ask begins to ask after name, or joins the question that will be, and answers what waits for it.
func (r *Runner) ask(ctx context.Context, name string) func() answer {
	if ctx.Err() != nil {
		return func() answer { return answer{err: errUnlistedNoAnswer} }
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

	return func() answer {
		select {
		case <-q.done:
		case <-ctx.Done():
			r.mu.Lock()
			over := q.over
			q.waiting--
			r.mu.Unlock()

			// AN ANSWER THAT IS HERE IS TAKEN, whichever of them was seen first.
			if !over {
				return answer{err: errUnlistedNoAnswer}
			}
		}

		return answer{q.inst, q.found, q.err}
	}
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
		q.job = !r.workspaceLocked(id) && (q.number != 0 || r.holdsLocked(id))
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
		r.settle(ctx, name, qs, q, answer{err: errUnlistedNoAnswer}, nil, true)
	})

	inst, found, err := r.findMachine(bounded, name)
	stop()

	if err == nil && found && inst == nil {
		found, err = false, fmt.Errorf("node: the backend found %s and described nothing", name)
	}

	said := answer{inst: inst, found: found, err: err}

	// AT ITS BOUND IT IS LATE, though the context has not been told yet (#2342). What it shows is a sign all the same.
	if deadline.Passed(bounded, time.Now()) != nil {
		said = answer{err: errUnlistedNoAnswer}
	}

	if id, ours := provider.LeaseOf(name); ours && isSign(found, err) {
		r.settle(ctx, name, qs, q, said, func() {
			// ONE THAT WAS NEITHER HELD NOR LOST SIGHT OF is its asker's to judge, and no drain waits for a workspace.
			if q.job {
				r.lateLocked(id, err)
			} else {
				r.hereLocked(id, err)
			}
		}, false)

		return
	}

	r.settle(ctx, name, qs, q, said, nil, false)
}

// settle is q answered, or late, by which time it has failed. The first of the two decides, and what it says
// is recorded once, whoever waits. sign records that the machine is here, or may be, HOWEVER LATE that comes and
// whatever those who waited were told.
func (r *Runner) settle(ctx context.Context, name string, qs *questions, q *question,
	said answer, sign func(), late bool,
) {
	id, ours := provider.LeaseOf(name)

	r.mu.Lock()
	defer r.mu.Unlock()

	moved := r.numberLocked(id) != q.number
	if sign != nil {
		sign()
	}

	if q.over {
		// THE HUNG ONE RETURNED. One whose answer came first was never counted.
		if !late {
			qs.hung--
			r.freedLocked()
			r.askNextLocked(ctx, name, qs)
		}

		return
	}

	q.over, q.inst, q.found, q.err = true, said.inst, said.found, said.err

	switch {
	case !ours:
	case moved, said.err == nil && !said.found && q.overtaken:
		q.inst, q.found, q.err = nil, false, errMoved
	case sign != nil:
	case q.number == 0:
		// NEVER LOST SIGHT OF, so whoever asked says what that makes of it.
	case said.err != nil:
		r.learntLocked(id, recordMissing, said.err)
	case q.waiting == 0:
		// NOBODY WAITS FOR IT, so what asked has gone on as if it were not told; the next asks for itself.
	default:
		r.learntLocked(id, recordGone, nil)

		// ONE THIS PROCESS STARTED IS OVER FOR GOOD (#2655): it was here, by the id or the name that only its machine has,
		// and its lease gets no other. Its entry stays for the completion.
		if r.runsLocked(id) {
			r.stopConfirmedLocked(id)
		}
	}

	qs.now = nil

	// ONE THAT IS LATE KEEPS ITS PLACE until it returns.
	if late {
		qs.hung++
	} else {
		r.freedLocked()
	}

	close(q.done)
	r.askNextLocked(ctx, name, qs)
}

// freedLocked tells a round that waits for a place that one is free.
func (r *Runner) freedLocked() {
	select {
	case r.unlisted.freed <- struct{}{}:
	default:
	}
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

	bounded, cancel := context.WithTimeout(ctx, r.heldAsk())
	defer cancel()

	answered := make(chan answer, 1)

	go func() {
		inst, found, err := r.findMachine(bounded, name)

		r.mu.Lock()
		if id, ours := provider.LeaseOf(name); ours && isSign(found, err) {
			r.lateLocked(id, err)
		}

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

// stopConfirmed records that the machine of lease id was confirmed stopped, and forgets what was known of it. THE LEASE
// GETS NO OTHER, so nothing is asked about it again: no destroy waits for a lookup, and no later sweep loses sight of it.
//
// ONLY ON A HOST, as the records are.
func (r *Runner) stopConfirmed(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.stopConfirmedLocked(id)
}

func (r *Runner) stopConfirmedLocked(id string) {
	if !r.provider.Kind().RunsOnHost() {
		return
	}

	delete(r.unlisted.records, id)

	if r.unlisted.stopped == nil {
		r.unlisted.stopped = make(map[string]bool)
	}

	r.unlisted.stopped[id] = true
}

func (r *Runner) stoppedHere(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.unlisted.stopped[id]
}

// errStartedSince is a request that has a start or a job here by the time its destroy is to be answered.
var errStartedSince = errors.New("node: a start or a job of the request is here now")

// unlistedRequest is an error while a compute this process does not hold, and could not prove gone, is
// requestID's (#2574). Its lease is reported as this node's, so "nothing here" would be the plane's
// evidence to release it with its guest still running. EACH IS ASKED ABOUT AGAIN, one said gone before
// too: only a question begun since the destroy came is its proof (#2655). It is done once
// every record with its number is proved gone. ONE WHOSE STOP WAS CONFIRMED HAS NO
// RECORD (Runner.stop), and nothing is asked about it.
func (r *Runner) unlistedRequest(ctx context.Context, requestID int64) error {
	r.mu.Lock()
	lost := slices.Collect(maps.Keys(r.unlisted.records))
	// NO WORKSPACE IS A REQUEST'S, so one that cannot be read refuses no destroy.
	lost = slices.DeleteFunc(lost, func(id string) bool { return r.workspaceLocked(id) })
	r.mu.Unlock()

	// proved is each looked at, and whether it is the request's.
	proved := make(map[string]bool, len(lost))

	for _, id := range lost {
		proved[id] = false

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

		// ANOTHER NODE'S, as on a host that was renamed: its absence here proves nothing of that one.
		if lease.Node != r.node {
			return fmt.Errorf("node: request %d's lease %s is charged to node %q, not to %q, so whether its compute "+
				"is gone cannot be told here", requestID, id, lease.Node, r.node)
		}

		name := provider.InstanceName(id)

		found, err := r.askUnlisted(ctx, name)
		if err == nil && found {
			err = errUnheld
		}

		if err != nil {
			return fmt.Errorf("node: request %d's compute %s is not proved gone, so its lease is kept: %w",
				requestID, name, err)
		}

		proved[id] = true
	}

	// ALL OF IT AT ONCE, under the one lock: a job a sweep takes up goes from a record to custody, and a launch that
	// fails from one of these to another, so what is read of them one after the other can miss it in both.
	r.mu.Lock()
	defer r.mu.Unlock()

	// WHAT WAS LEARNT WHILE THE OTHERS WERE ASKED ABOUT COUNTS TOO: one shown since, or lost since and not looked at.
	for id, rec := range r.unlisted.records {
		if r.workspaceLocked(id) {
			continue
		}

		if its, looked := proved[id]; !looked || its && rec.state != recordGone {
			return fmt.Errorf("node: request %d, lease %s: %w", requestID, id, errMoved)
		}
	}

	for id, c := range r.custody {
		// A RECOVERY MAY HAVE TAKEN UP, from a list of before, the machine that this destroy stopped.
		if c.requestID == requestID && c.unconfirmed.Load() && !r.unlisted.stopped[id] {
			return fmt.Errorf("node: request %d, lease %s: %w", requestID, id, errStartedSince)
		}
	}

	if r.running[requestID] != nil {
		return fmt.Errorf("node: request %d: %w", requestID, errStartedSince)
	}

	for id, c := range r.launching {
		if c.requestID == requestID {
			return fmt.Errorf("node: request %d, lease %s: %w", requestID, id, errStartedSince)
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
