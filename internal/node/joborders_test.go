package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspace"
)

// orderWorld is a host, its ledger and one job or two, where every answer the node asks for waits until the order under
// test lets it be taken, and then until it lets it be returned.
type orderWorld struct {
	provider.Provider
	LeaseStore

	jobs []*orderJob

	mu sync.Mutex
	// gated says the calls wait; until then each is answered at once.
	gated   bool
	waiting []*orderGate
	// working is how many operations are under way: an answer that comes when none is was given to nobody.
	working int
}

// orderWorldOf is a world of a job for each lease.
func orderWorldOf(leases ...*alloc.Lease) *orderWorld {
	w := &orderWorld{}

	for i, lease := range leases {
		of := ""
		if i > 0 {
			of = "the other's "
		}

		w.jobs = append(w.jobs, &orderJob{world: w, of: of, lease: lease})
	}

	return w
}

// orderJob is one job, and what its host and its ledger say of it.
type orderJob struct {
	world *orderWorld
	// of is whose a step is, for a world of two.
	of string

	mu sync.Mutex

	lease   *alloc.Lease
	running bool
	// shown says the list has the job, and found that a lookup by name has it. Running with neither, a lookup
	// cannot tell.
	shown, found bool
	closed       bool

	// order numbers the questions asked and the signs given, and signed is the newest sign's: that the machine is here,
	// or may be.
	order, signed int
	// custodyAsked is the newest of custody's own questions.
	custodyAsked int
	// round is how many lists were begun.
	round int
	// mayRun is that no "not there" which counts was given to the node since the newest sign, in this round.
	mayRun bool
	// listFails says the next list does.
	listFails bool
	// started says its one machine did: a lease gets no other.
	started bool
	// mute says the next lookup by name gives no answer, silent that none does, and down that no list does either.
	mute, silent, down bool
	// unanswered is how many lookups gave none.
	unanswered int
	// elsewhere says another process of this node holds the lease, whose job it then is to end.
	elsewhere bool
	// losable says its lease may expire, whose holder then stops renewing it and asks for no destroy (#2634), and lost
	// that it did: it is quarantined, and charged until the job is over.
	losable, lost bool
	// ends says its lease may be over while its machine runs, whose list then says what it could not prove ended.
	ends bool
	// said is that the host's newest answer the node was given is that the machine is there, or may be. A LIST THAT
	// SHOWS IT ENDS THAT: whose lease is over then, the sweep ends as an orphan, or the next process does.
	said bool
	// left says the newest list left it out.
	left bool
	// firstGone is when custody was first told, with nothing else since, that it is not there, and goneAsked when the
	// newest question so answered was asked.
	firstGone, goneAsked time.Time
	// waits says its launch failed, so a machine that starts is believed not to only after strayGrace.
	waits bool
	// releaseFails and stopFails say the next one does.
	releaseFails, stopFails bool
	// finding is how many lookups are out.
	finding int
	// asked says a destroy of the job was begun, which is what lets its machine be ended while it runs.
	asked bool
	// given is what the node was told since the last step, as the table of moves names it (testdata/jobstates.md).
	given []string
	// launched and pending are the case's, and state is what the node last knew of it.
	launched, pending bool
	state             string
	// renamed says its machine was given another name by hand, and another that a machine that is not the job's has its
	// name since.
	renamed, another bool
	// known says this process started or took over the job, and so knows its machine's id.
	known bool
	// unnamed says no list names a machine it cannot show any more.
	unnamed bool
	// broken is each rule this order broke.
	broken []string
}

// movedLocked judges a move by the table, on what the node was told since the last, in that order.
func (w *orderJob) movedLocked(t *testing.T, was, state string) {
	t.Helper()

	if !jobMoves(t).allow(was, state, w.given) {
		w.breaksLocked(fmt.Sprintf("it went from %s to %s on %s", was, state, strings.Join(w.given, ", then ")))
	}

	w.given = nil
}

func (w *orderJob) tell(what string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.tellLocked(what)
}

func (w *orderJob) tellLocked(what string) {
	w.given = append(w.given, what)
}

// orderGate is a call that waits.
type orderGate struct {
	key  string
	pass chan struct{}
}

type orderOp struct{}

// wait holds ctx's operation at what until the order lets it on.
func (w *orderWorld) wait(ctx context.Context, of, what string) {
	w.mu.Lock()
	if !w.gated {
		w.mu.Unlock()

		return
	}

	g := &orderGate{key: fmt.Sprint(of, ctx.Value(orderOp{}), " ", what), pass: make(chan struct{})}
	w.waiting = append(w.waiting, g)
	w.mu.Unlock()

	<-g.pass
}

func (w *orderJob) wait(ctx context.Context, what string) { w.world.wait(ctx, w.of, what) }

// heeded says whether somebody waits for an answer.
func (w *orderWorld) heeded() bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.working > 0 || !w.gated
}

// add counts an operation begun, or ended.
func (w *orderWorld) add(n int) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.working += n
}

func (w *orderWorld) gate(on bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.gated = on
}

// of is the job a lease or a machine's name is.
func (w *orderWorld) of(id string) *orderJob {
	for _, j := range w.jobs {
		if len(w.jobs) == 1 || id == j.lease.ID || id == provider.InstanceName(j.lease.ID) || id == j.machine() {
			return j
		}
	}

	panic("no job of " + id)
}

// look is what the host says of the job now.
func (w *orderJob) look(asked bool) (*provider.Instance, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if asked && (w.mute || w.silent || w.down) {
		w.mute = false
		w.unanswered++

		return nil, errNoAnswer
	}

	if !asked && (w.listFails || w.down) {
		w.listFails = false

		return nil, errListBroke
	}

	if !w.running {
		return nil, nil
	}

	if w.shown || asked && w.found {
		return w.instanceLocked(), nil
	}

	return nil, errJailGone
}

// instanceLocked is the job's machine.
func (w *orderJob) instanceLocked() *provider.Instance {
	name := provider.InstanceName(w.lease.ID)
	if w.renamed {
		name = "by-hand"
	}

	return &provider.Instance{ID: w.machine(), Name: name, Running: true}
}

// machine is the id of the job's machine, which no other has.
func (w *orderJob) machine() string { return "id-" + w.lease.ID }

// otherID is that of the machine that was given the job's name.
const otherID = "id-of-another"

// errNoAnswer is a lookup that ended with no answer, which says nothing of the job. How long it took is not modelled:
// one that is late is asked for in one round and answered in another.
var errNoAnswer = fmt.Errorf("the backend is slow: %w", errUnlistedNoAnswer)

var errListBroke = errors.New("the backend broke")

// begunRound is what no look before it says anything about: each round proves again what it takes for gone.
func (w *orderJob) begunRound() {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.round++
	w.mayRun = true
	w.tellLocked("a new round")
}

// signLocked is the node given a sign that the machine is here, or may be, HOWEVER LATE: from here only a question asked
// later can say that it is not there. said is that no list showed it, which would leave one whose lease is over to the
// sweep, or to the next process.
func (w *orderJob) signLocked(said bool) {
	w.order++
	w.signed, w.mayRun, w.said = w.order, true, said
	w.firstGone = time.Time{}
}

// custodyHeard is what a lookup that is no sign answered custody, asked at asked, and whether it counts. NO ANSWER
// BREAKS THE RUN of those that say it is not there.
func (w *orderJob) custodyHeardLocked(gone, counts bool, asked time.Time) {
	switch {
	case !gone:
		w.firstGone = time.Time{}
	case counts:
		if w.firstGone.IsZero() {
			w.firstGone = time.Now()
		}

		w.goneAsked = asked
	}
}

// judge records a rule broken where the job runs and the node was not told that it is not there, in an answer that
// counts. A job that started after that answer's look, with no sign since, is one no node could know of.
func (w *orderJob) judge(rule string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.running && (!w.closed && w.mayRun || w.closed && w.said) {
		w.breaksLocked(rule)
	}
}

// judgeStart is judge, and that a failed launch's machine is not believed never to start before its time is up.
func (w *orderJob) judgeStart(rule string) {
	w.judge(rule)

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.waits && w.running && !w.closed && (w.firstGone.IsZero() || w.goneAsked.Sub(w.firstGone) < strayGrace) {
		w.breaksLocked(rule + ", on a question asked before its time was up")
	}
}

func (w *orderJob) breaks(rule string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.breaksLocked(rule)
}

func (w *orderJob) breaksLocked(rule string) {
	if !slices.Contains(w.broken, rule) {
		w.broken = append(w.broken, rule)
	}
}

func (w *orderWorld) Kind() config.ProviderKind         { return config.ProviderDocker }
func (w *orderWorld) Accepts(provider.TrustClass) error { return nil }

func (w *orderWorld) List(ctx context.Context) ([]*provider.Instance, error) {
	for _, j := range w.jobs {
		j.begunRound()
	}

	w.wait(ctx, "", "list")

	// ONE LOOK AT ALL OF THEM, whatever happens before it is answered.
	seen := make([]listLook, len(w.jobs))
	for i, j := range w.jobs {
		seen[i].inst, seen[i].err = j.look(false)

		j.mu.Lock()
		seen[i].another = j.another
		j.mu.Unlock()
	}

	// AN ANSWER COMES HOWEVER LATE, and what it shows is a sign.
	w.wait(ctx, "", "list answered")

	heeded := w.heeded()

	for _, l := range seen {
		if errors.Is(l.err, errListBroke) {
			return nil, l.err
		}
	}

	var instances []*provider.Instance

	unproved := make(map[string]error)

	for i, j := range w.jobs {
		inst, why := j.listed(seen[i], heeded)
		if inst != nil {
			instances = append(instances, inst)
		}

		if why != nil {
			unproved[provider.InstanceName(j.lease.ID)] = why
		}
	}

	for i, j := range w.jobs {
		if seen[i].another {
			instances = append(instances, &provider.Instance{ID: otherID, Name: provider.InstanceName(j.lease.ID), Running: true})
		}
	}

	if len(unproved) > 0 {
		return instances, &provider.UnprovedError{Why: unproved}
	}

	return instances, nil
}

// listLook is what a list saw of one job.
type listLook struct {
	inst *provider.Instance
	err  error
	// another is that a machine that is not the job's has its name.
	another bool
}

// listed is what a list that saw l tells the node of the job, and why it could not prove it ended. ONE NOBODY WAITS FOR
// ANY MORE leaves the job to no sweep.
func (w *orderJob) listed(l listLook, heeded bool) (*provider.Instance, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.left = l.inst == nil

	if w.ends && !w.unnamed && errors.Is(l.err, errJailGone) {
		w.signLocked(true)
		w.tellLocked("may run")

		return nil, l.err
	}

	// A LIST THAT LEAVES IT OUT SAYS NOTHING OF IT, so only one that has it is learnt from.
	if l.inst == nil {
		return nil, nil
	}

	w.signLocked(!heeded)
	w.tellLocked("shown by a list")

	return l.inst, nil
}

func (w *orderWorld) Find(ctx context.Context, name string) (*provider.Instance, bool, error) {
	j := w.of(name)

	j.mu.Lock()
	if j.known && j.running && !j.elsewhere {
		j.breaksLocked("it was asked about by its name, though its machine's id is known")
	}
	j.mu.Unlock()

	return j.find(ctx)
}

func (w *orderWorld) FindMachine(ctx context.Context, id string) (*provider.Instance, bool, error) {
	return w.of(id).find(ctx)
}

func (w *orderWorld) Destroy(_ context.Context, id string) (provider.Teardown, error) {
	if id == otherID {
		return w.jobs[0].destroyOther()
	}

	return w.of(id).destroy()
}

func (w *orderWorld) Lease(ctx context.Context, id string) (*alloc.Lease, error) {
	return w.of(id).read(ctx)
}

func (w *orderWorld) LaunchedLeaseIDs(ctx context.Context, _ string) (map[string]bool, error) {
	w.wait(ctx, "", "charges")

	charged := make(map[string]bool)

	for _, j := range w.jobs {
		if j.charged() {
			charged[j.lease.ID] = true
		}
	}

	return charged, nil
}

func (w *orderWorld) QuarantinedLeaseIDs(ctx context.Context, _ string) (map[string]bool, error) {
	quarantined := make(map[string]bool)

	if !slices.ContainsFunc(w.jobs, func(j *orderJob) bool { return j.losable }) {
		return quarantined, nil
	}

	w.wait(ctx, "", "quarantined")

	for _, j := range w.jobs {
		if j.quarantined() {
			quarantined[j.lease.ID] = true
		}
	}

	return quarantined, nil
}

func (w *orderWorld) Reconcile(_ context.Context, _ string, running []string, _ time.Time) (int, error) {
	for _, j := range w.jobs {
		j.reported(running)
	}

	return 0, nil
}

func (w *orderWorld) Release(_ context.Context, id string, _ int64, _ alloc.Phase) error {
	return w.of(id).release()
}

func (w *orderWorld) Heartbeat(_ context.Context, id string, _ int64) error {
	return w.of(id).heartbeat()
}

func (w *orderWorld) OpenWorkspaceComputeIDs(context.Context, string) (map[string]workspace.Kind, error) {
	return map[string]workspace.Kind{}, nil
}

func (w *orderWorld) Advance(context.Context, string, int64, alloc.Phase) error { return nil }

func (w *orderWorld) MarkFailure(context.Context, string, int64, string) error { return nil }

func (w *orderWorld) InventoryMark() time.Time { return time.Time{} }

func (w *orderWorld) LeaseTTL() time.Duration { return time.Hour }

func (w *orderJob) find(ctx context.Context) (*provider.Instance, bool, error) {
	custodys := askedByCustody()

	w.mu.Lock()
	w.order++
	round, asked, at := w.round, w.order, time.Now()
	w.finding++
	if custodys {
		w.custodyAsked = asked
	}
	w.mu.Unlock()

	w.wait(ctx, "find")
	inst, err := w.look(true)
	w.wait(ctx, "find answered")

	heeded := w.world.heeded()

	w.mu.Lock()
	defer w.mu.Unlock()

	w.finding--

	switch gone := inst == nil && err == nil; {
	case inst != nil:
		w.signLocked(true)
		w.tellLocked("found by name")
	case errors.Is(err, provider.ErrMayRun):
		w.signLocked(true)
		w.tellLocked("may run")
	default:
		// "NOT THERE" COUNTS ONLY WHERE IT WAS ASKED AFTER THE LAST SIGN, and in time.
		counts := gone && ctx.Err() == nil && asked > w.signed

		if custodys {
			w.custodyHeardLocked(gone && ctx.Err() == nil, counts, at)
		}

		switch {
		case !gone:
			w.tellLocked("no answer")
		// CUSTODY'S IS OF NO ROUND.
		case counts && (custodys || round == w.round && heeded):
			w.mayRun, w.said = false, false
			w.tellLocked("not there")
		default:
			w.tellLocked("not there, too late")
		}
	}

	return inst, inst != nil, err
}

// askedByCustody says whether a lookup is custody's own (findHeld), whose answers alone its five minutes count.
func askedByCustody() bool {
	pcs := make([]uintptr, 16)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])

	for {
		f, more := frames.Next()
		if strings.Contains(f.Function, "findHeld") {
			return true
		}

		if !more {
			return false
		}
	}
}

// destroyOther ends the machine that has the job's name and is not the job's: an orphan once the job's lease is over and
// this node holds the job no more.
func (w *orderJob) destroyOther() (provider.Teardown, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if !w.closed || slices.Contains([]string{"Starting", "Running", "Held", "Ending"}, w.state) {
		w.breaksLocked("another machine was ended for it")
	}

	w.another = false
	w.tellLocked("stop confirmed")

	return provider.TeardownStopped, nil
}

// destroy ends the job's machine, which no other is ever named for.
func (w *orderJob) destroy() (provider.Teardown, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	// ONE WHOSE LEASE IS OVER is an orphan, which a list the control plane accepted ends.
	if w.running && !w.asked && !w.closed {
		w.breaksLocked("a machine at work was ended")
	}

	if w.stopFails {
		w.stopFails = false
		w.tellLocked("stop not confirmed")

		return provider.TeardownRequested, errListBroke
	}

	w.running, w.mayRun = false, false
	w.tellLocked("stop confirmed")

	return provider.TeardownStopped, nil
}

func (w *orderJob) read(ctx context.Context) (*alloc.Lease, error) {
	w.wait(ctx, "lease")

	w.mu.Lock()
	closed, lease := w.closed, *w.lease
	if w.lost {
		lease.Phase = alloc.PhaseQuarantine
	}
	w.mu.Unlock()

	w.wait(ctx, "lease answered")

	// A DESTROY'S AND A TEND'S READ TAKES UP NOTHING.
	op := fmt.Sprint(ctx.Value(orderOp{}))

	switch {
	case closed:
		w.tell("its lease is over")
	case !strings.HasSuffix(op, "tend") && !strings.HasSuffix(op, "destroy"):
		w.tell("taken up")
	}

	if closed {
		return nil, alloc.ErrLeaseNotFound
	}

	return &lease, nil
}

// charged says whether the ledger charges it to this node.
func (w *orderJob) charged() bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		w.tellLocked("its lease is over")
	} else if w.left {
		w.tellLocked("charged here and not listed")
	}

	return !w.closed && !w.lost
}

func (w *orderJob) quarantined() bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		w.tellLocked("its lease is over")
	}

	return !w.closed && w.lost
}

// reported is a list of running given to the control plane.
func (w *orderJob) reported(running []string) {
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()

	// ONE WHOSE LEASE IS OVER HAS NO ROOM LEFT TO GIVE BACK.
	if !closed && !slices.Contains(running, w.lease.ID) {
		w.judge("a list was reported without it")
	}

	// TOLD TWICE, it is one machine or two to whoever reads it.
	if n := len(slices.DeleteFunc(slices.Clone(running), func(id string) bool { return id != w.lease.ID })); n > 1 {
		w.breaks("a list was reported with it twice")
	}
}

func (w *orderJob) release() error {
	w.judgeStart("its lease was released")

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.releaseFails {
		w.releaseFails = false

		return errListBroke
	}

	// ITS MACHINE MAY STILL LAND, though it is not here yet, so nothing but this look can tell that it was too soon.
	if w.waits && !w.started && (w.firstGone.IsZero() || w.goneAsked.Sub(w.firstGone) < strayGrace) {
		w.breaksLocked("a failed launch's lease was released before its time was up")
	}

	w.closed = true

	return nil
}

func (w *orderJob) heartbeat() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	// THAT ANOTHER PROCESS HOLDS IT SAYS IT MAY RUN, whatever a look said before.
	if w.elsewhere {
		w.tellLocked("another process holds it")
		w.signLocked(w.said)

		return dispatch.ErrHeldElsewhere
	}

	if w.ends && w.closed {
		w.tellLocked("its lease is over")

		return alloc.ErrLeaseNotFound
	}

	return nil
}

// orderCase is what runs beside what, and what happens to the job meanwhile.
type orderCase struct {
	name string
	// ops are the node's own, each begun whenever the order says.
	ops []string
	// events happen to the job in this order, each whenever the order says.
	events []string
	// begins is an event before the node's recovery.
	begins string
	// inOrder says ops begin in the order written, for a case with too many orders otherwise.
	inOrder bool
	// launched says this process started the job, once it had recovered.
	launched bool
	// pending says this process holds a launch of it that failed, whose create may still land.
	pending bool
	// byChance says there are too many orders to take each, so many are taken by chance.
	byChance bool
	// other is a second job of the host's: how it is before the node's recovery, and after. What happens to it is among
	// events, as "the other's: " and the event, and "destroy the other" is an operation.
	other *orderOther
}

type orderOther struct {
	begins            string
	launched, pending bool
}

const ofTheOther = "the other's: "

// event is something that happens to a job, or to the host of both.
func (w *orderWorld) event(name string) {
	switch name {
	case "its host stops answering", "its next list fails", "its lookups give no answer":
		for _, j := range w.jobs {
			j.event(name)
		}
	case "almost five minutes pass":
		time.Sleep(strayGrace - time.Second)
	case "time passes":
		// EACH QUESTION OUT HAS HAD ITS TIME.
		for _, j := range w.jobs {
			j.outOfTime()
		}

		time.Sleep(unlistedAskTimeout + time.Second)
	default:
		if of, ok := strings.CutPrefix(name, ofTheOther); ok {
			w.jobs[1].event(of)
		} else {
			w.jobs[0].event(name)
		}
	}
}

func (w *orderJob) outOfTime() {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.finding > 0 {
		w.tellLocked("no answer")
	}
}

func (w *orderJob) event(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	switch name {
	case "it starts", "it starts unlisted":
		if w.started {
			panic("a lease gets one machine")
		}

		w.started, w.running, w.shown, w.found = true, true, name == "it starts", true
	case "it runs with its files gone":
		w.started, w.running = true, true
	case "its next release and its next stop fail":
		w.releaseFails, w.stopFails = true, true
	case "its lease is over":
		w.closed = true
	case "it is found by name":
		w.found = true
	case "its next release fails":
		w.releaseFails = true
	case "it is renamed by hand":
		w.renamed = true
	case "another machine has its name":
		w.renamed, w.another = true, true
	case "no list names it":
		w.unnamed = true
	case "its files go":
		w.shown, w.found = false, false
	case "its files are back":
		w.shown, w.found = true, true
	case "it ends":
		w.running = false
	case "another process holds it":
		w.elsewhere = true
	case "its lease is lost":
		w.lost = true
	case "its holder ends it":
		w.running, w.closed = false, true
	case "its next lookup gives no answer":
		w.mute = true
	case "its lookups give no answer":
		w.silent = true
	case "its host stops answering":
		w.down = true
	case "its next list fails":
		w.listFails = true
	default:
		panic("no event " + name)
	}
}

// run takes one order: at each step the choice'th of what can happen next, and the first where choices has none. It
// answers how many there were at each step, and the steps taken.
//
// WITH chance, each choice past those given is that one's.
func (tc *orderCase) run(t *testing.T, choices []int, chance *rand.Rand) (counts []int, steps, broken []string) {
	t.Helper()

	leases := []*alloc.Lease{{
		ID: strings.Repeat("a", 32), Node: "host", RequestID: 7, Epoch: 1, Tier: "tier", Phase: alloc.PhaseOnline,
	}}
	begins, launched, pending := []string{tc.begins}, []bool{tc.launched}, []bool{tc.pending}

	if tc.other != nil {
		leases = append(leases, &alloc.Lease{
			ID: strings.Repeat("b", 32), Node: "host", RequestID: 8, Epoch: 1, Tier: "tier", Phase: alloc.PhaseOnline,
		})
		begins, launched = append(begins, tc.other.begins), append(launched, tc.other.launched)
		pending = append(pending, tc.other.pending)
	}

	w := orderWorldOf(leases...)
	for i, j := range w.jobs {
		of := ""
		if i > 0 {
			of = ofTheOther
		}

		j.losable = slices.Contains(tc.events, of+"its lease is lost")
		j.ends = slices.Contains(tc.events, of+"its lease is over") || slices.Contains(tc.events, of+"it runs with its files gone")
		j.launched, j.pending = launched[i], pending[i]
		j.known = launched[i] || begins[i] == "it starts"
	}

	r := New(w, "host", &fakeJIT{setID: 7}, w, slog.New(slog.DiscardHandler))
	ctx := t.Context()

	for i, j := range w.jobs {
		if begins[i] != "" {
			j.event(begins[i])
		}
	}

	if err := r.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	for _, j := range w.jobs {
		j.given = nil
		j.begin(r)
	}

	w.gate(true)

	for _, j := range w.jobs {
		j.state = stateOf(r, j.lease.ID)
	}

	ops, events, begun := slices.Clone(tc.ops), slices.Clone(tc.events), 0

	var wg sync.WaitGroup

	// giveUp ends the first operation's context, whose questions go on without it.
	ctx, giveUp := context.WithCancel(ctx)
	first := ctx
	ctx = t.Context()

	defer giveUp()

	begin := func(op string) {
		begun++

		parent := ctx
		if begun == 1 {
			parent = first
		}

		job := w.jobs[0]
		if op == "destroy the other" {
			job, op = w.jobs[1], "destroy"
		}

		if op == "destroy" {
			job.mu.Lock()
			job.asked = true
			job.tellLocked("a destroy is asked")
			job.mu.Unlock()
		}

		ctx := context.WithValue(parent, orderOp{}, fmt.Sprintf("%d:%s", begun, op))

		w.add(1)

		// WHAT A PASS ANSWERS IS NOT JUDGED: one that failed learnt less, and what it did is.
		wg.Go(func() {
			defer w.add(-1)

			switch op {
			case "sweep":
				r.Sweep(ctx) //nolint:errcheck // what it did is judged, not what it answers
			case "recover":
				r.Recover(ctx) //nolint:errcheck // what it did is judged, not what it answers
			case "tend":
				w.tend(ctx, r)
			case "destroy":
				if err := r.Destroy(ctx, job.lease.RequestID); err == nil {
					job.judgeStart("a destroy was answered done")
				}
			default:
				panic("no operation " + op)
			}
		})
	}

	for {
		synctest.Wait()

		w.judgeHolding(r, "")
		w.moved(t, r)

		w.mu.Lock()
		slices.SortStableFunc(w.waiting, func(a, b *orderGate) int { return strings.Compare(a.key, b.key) })
		waiting := slices.Clone(w.waiting)
		w.mu.Unlock()

		// A TEND, A DESTROY AND A SWEEP'S TAKING UP TAKE ONE LOCK, which synctest does not see a goroutine wait for:
		// none goes on to it while another has it. A sweep reads the lease just before.
		free := r.tending.TryLock()
		if free {
			r.tending.Unlock()
		} else {
			waiting = slices.DeleteFunc(waiting, func(g *orderGate) bool {
				return strings.HasSuffix(g.key, "sweep lease answered") || strings.HasSuffix(g.key, "recover lease answered")
			})
		}

		// ONE DESTROY AT A TIME, which synctest does not see either.
		alone := r.lifecycle.TryLock()
		if alone {
			r.lifecycle.Unlock()
		}

		var ready []string
		for _, op := range ops {
			if (free || op == "sweep" || op == "recover") && (alone || !strings.HasPrefix(op, "destroy")) && !slices.Contains(ready, op) {
				ready = append(ready, op)
			}

			if tc.inOrder {
				break
			}
		}

		n := len(waiting) + len(ready)
		if len(events) > 0 && (events[0] != "the first gives up" || begun > 0) {
			n++
		}

		if n == 0 {
			break
		}

		pick := 0
		if len(counts) < len(choices) {
			pick = choices[len(counts)]
			if pick >= n {
				t.Fatalf("choice %d of %d after %v: the same order went another way", pick, n, steps)
			}
		}
		if chance != nil {
			pick = chance.IntN(n)
		}
		counts = append(counts, n)

		switch {
		case pick < len(waiting):
			g := waiting[pick]
			steps = append(steps, g.key)

			w.mu.Lock()
			w.waiting = slices.DeleteFunc(w.waiting, func(o *orderGate) bool { return o == g })
			w.mu.Unlock()

			close(g.pass)
		case pick < len(waiting)+len(ready):
			op := ready[pick-len(waiting)]
			steps = append(steps, "begin "+op)
			begin(op)
			i := slices.Index(ops, op)
			ops = slices.Delete(ops, i, i+1)
		case events[0] == "the first gives up":
			steps = append(steps, events[0])
			for _, j := range w.jobs {
				j.tell("no answer")
			}
			giveUp()
			events = events[1:]
		default:
			steps = append(steps, events[0])
			w.event(events[0])
			events = events[1:]
		}
	}

	wg.Wait()

	w.gate(false)
	tc.settle(t, ctx, w, r)

	for _, j := range w.jobs {
		for _, rule := range j.broken {
			broken = append(broken, j.of+rule)
		}
	}

	return counts, steps, broken
}

// begin is a job this process started once it had recovered, or a launch of it that failed.
func (w *orderJob) begin(r *Runner) {
	if w.launched {
		w.event("it starts")

		w.mu.Lock()
		inst := w.instanceLocked()
		w.signLocked(false)
		w.mu.Unlock()

		r.mu.Lock()
		r.running[w.lease.RequestID] = inst
		r.runningLease[w.lease.RequestID] = w.lease
		r.mu.Unlock()
	}

	if w.pending {
		// ITS LAUNCH FAILED, so its machine is to be ended whenever it lands.
		w.asked, w.waits = true, true
		// AFTER THE NODE HAD RECOVERED, whose list was of before the job.
		r.forgetUntold(w.lease.ID)
		r.hold(w.lease, provider.InstanceName(w.lease.ID), w.lease.RequestID)
	}
}

// tend is a tend, and that ONE BEGUN ONCE A HELD JOB IS OVER ENDS ITS HOLD, whatever is asked beside it.
func (w *orderWorld) tend(ctx context.Context, r *Runner) {
	over, unanswered := make([]bool, len(w.jobs)), make([]int, len(w.jobs))

	for i, j := range w.jobs {
		j.mu.Lock()
		over[i], unanswered[i] = !j.running && !j.pending && !j.releaseFails, j.unanswered
		j.custodyAsked = j.order
		j.mu.Unlock()

		over[i] = over[i] && r.HoldsInCustodyForTest(j.lease.ID)
	}

	r.Tend(ctx) //nolint:errcheck // what it did is judged, not what it answers

	for i, j := range w.jobs {
		j.mu.Lock()
		// NOR WHERE A SIGN CAME WHILE IT WAS ASKED ABOUT, of a look from before its end: it is asked about again.
		over[i] = over[i] && j.unanswered == unanswered[i] && j.signed <= j.custodyAsked
		j.mu.Unlock()

		if over[i] && r.HoldsInCustodyForTest(j.lease.ID) {
			j.breaks("a job that ended was kept")
		}
	}
}

// judgeHolding is that no drain ends while a job may run, and with two of them that neither is let go behind the other,
// which alone would hold the drain.
func (w *orderWorld) judgeHolding(r *Runner, when string) {
	holding := r.Holding()

	for _, j := range w.jobs {
		if !holding {
			j.judgeStart("a drain ended" + when)
		}

		if len(w.jobs) > 1 && slices.Contains([]string{"None", "Gone", "Over"}, stateOf(r, j.lease.ID)) {
			j.judgeStart("it holds no drain" + when)
		}
	}
}

// moved judges what each job's state has become.
func (w *orderWorld) moved(t *testing.T, r *Runner) {
	t.Helper()

	for _, j := range w.jobs {
		state := stateOf(r, j.lease.ID)

		j.mu.Lock()
		j.movedLocked(t, j.state, state)
		j.state = state
		j.mu.Unlock()
	}
}

// settle is what holds once nothing is under way: one more sweep and a job that runs is held, and once it ended its
// node lets it go.
func (tc *orderCase) settle(t *testing.T, ctx context.Context, w *orderWorld, r *Runner) {
	t.Helper()

	for _, j := range w.jobs {
		j.mu.Lock()
		j.listFails, j.mute, j.releaseFails, j.stopFails = false, false, false, false
		j.mu.Unlock()
	}

	// BOTH ARE THE HOST'S, so either job says it.
	down, silent := w.jobs[0].down, w.jobs[0].silent

	sweep := context.WithValue(ctx, orderOp{}, "sweep")
	tend := context.WithValue(ctx, orderOp{}, "tend")
	destroy := context.WithValue(ctx, orderOp{}, "destroy")

	if err := r.Sweep(sweep); err != nil && !down {
		t.Fatalf("Sweep: %v", err)
	}

	w.moved(t, r)
	w.judgeHolding(r, " after a whole sweep")

	for _, j := range w.jobs {
		j.mu.Lock()
		if !down && j.running && j.shown && j.closed && !j.elsewhere {
			j.breaksLocked("a machine that is listed and whose lease is over was not ended")
		}

		listed := !down && j.running && j.shown && !j.closed && !j.elsewhere
		j.mu.Unlock()

		if listed && !r.HoldsInCustodyForTest(j.lease.ID) {
			j.breaks("a job that is listed is held by nobody")
		}

		j.event("it ends")

		// WITH NO LOOKUP TO PROVE IT GONE, only its lease's end says that nothing waits for it.
		j.mu.Lock()
		j.closed = j.closed || silent || down
		j.mu.Unlock()
	}

	// ITS COMPLETION'S DESTROY COMES, as for every job started here, whatever became of its lease.
	for _, j := range w.jobs {
		if !j.launched {
			continue
		}

		j.tell("a destroy is asked")

		if err := r.Destroy(destroy, j.lease.RequestID); err != nil && !down && !silent {
			j.breaks("a destroy of a job that ended is not answered done")
		}

		w.moved(t, r)
	}

	for range 3 {
		// A FAILED LAUNCH'S MACHINE IS BELIEVED NOT TO START ONLY AFTER strayGrace.
		time.Sleep(strayGrace)

		if err := errors.Join(r.Sweep(sweep), r.Tend(tend)); err != nil && !down && !silent {
			t.Fatalf("Sweep and Tend: %v", err)
		}

		w.moved(t, r)
	}

	// ONE IN CUSTODY WAITS FOR ITS BACKEND'S ANSWER, whatever its lease says.
	waits := (silent || down) && slices.ContainsFunc(w.jobs, func(j *orderJob) bool {
		return r.HoldsInCustodyForTest(j.lease.ID)
	})

	if r.Holding() && !waits {
		w.jobs[0].breaks("a job that ended is held for ever")
	}
}

// everyOrder is how many orders the cases below have together, with the 20,000 of each that is taken by
// chance. The test takes that many or fails, and scripts/gates/orders.sh fails where the test does not say so, so no
// case and no order is ever left out unseen.
const everyOrder = 1_071_071

// THE RACE DETECTOR TAKES racedOrders OF EACH CASE, chosen by chance from orderSeed: its own memory grows with every
// order, by about 75 kB (2026-12-29), and what it looks for is in the same few places of each. Every order is taken
// without it.
const (
	racedOrders = 100
	orderSeed   = 1
)

// THE ORDERS IN WHICH A NODE ASKS, IS ANSWERED AND ACTS ABOUT ONE JOB, or two (#2655), beside what happens to it. While its
// newest look of the round does not say that the job is gone, a node gives none of its room back and ends no drain, and
// where its host says that the machine may still run, none though its lease is over; it ends no machine at work that no
// destroy asked for; it holds a job its host lists, and lets go of one that ended; and what it knows of the job moves
// only as the table in testdata/jobstates.md says.
//
// ITS LEASE GETS ONE MACHINE (onemachine.go), so none ever takes the name of one that ended.
//
// EVERY ORDER OF EACH CASE BELOW, AND OF NOTHING ELSE; of a case with two jobs, or taken byChance, only 20,000 orders,
// chosen by chance and not the same ones in every run, so one of those that passes proves less. Left out: a third job; a
// launch while it is under way; another node, and whatever another process of this one does but hold the job and end it; a workspace; a ledger
// that fails or changes hands; a paused machine and a teardown not confirmed; how long an answer takes, but that it is
// late or never comes; what happens between two steps of the node that ask nothing, as inside a destroy; and orders a
// case does not name, as events in another sequence, or operations' where the case says inOrder. IT ALSO RUNS WHAT THE
// NODE'S LOOP DOES NOT: there a sweep never runs beside a destroy, a tend or another sweep.
func TestEveryOrderOfOneJobsAnswers(t *testing.T) {
	t.Parallel()

	cases := []orderCase{
		{name: "a late start and a sweep", ops: []string{"sweep", "tend"}, events: []string{"it starts"}},
		{name: "a late start out of the list", ops: []string{"sweep", "tend"}, events: []string{"it starts unlisted"}},
		{name: "two sweeps", ops: []string{"sweep", "sweep"}, events: []string{"it starts"}},
		{name: "a destroy and a sweep", ops: []string{"sweep", "destroy"}, events: []string{"it starts"}},
		{name: "a destroy and a sweep that finds it by name", ops: []string{"sweep", "destroy"}, events: []string{"it starts unlisted"}},
		{
			name: "another process holds a job found by its name", begins: "it starts unlisted",
			ops: []string{"sweep", "tend", "destroy"}, events: []string{"another process holds it"}, inOrder: true,
		},
		{
			name: "another process holds a job that is listed", begins: "it starts",
			ops: []string{"tend", "sweep", "destroy"}, events: []string{"another process holds it"}, inOrder: true,
		},
		{
			name: "a launch said gone lands and is another process's", pending: true,
			ops: []string{"sweep", "tend"}, events: []string{"it starts", "another process holds it"},
		},
		{
			name: "another process's job ends on a host that answers no more", begins: "it starts",
			ops: []string{"tend", "sweep"}, inOrder: true,
			events: []string{"another process holds it", "its host stops answering", "its holder ends it"},
		},
		{
			name: "a destroy whose lookups give no answer", launched: true,
			ops: []string{"sweep", "destroy"}, events: []string{"its files go", "its lookups give no answer"},
		},
		{
			name: "one lookup of a job no list shows gives no answer", begins: "it starts unlisted",
			ops: []string{"sweep", "tend"}, events: []string{"its next lookup gives no answer", "it ends"},
		},
		{
			name: "one lookup beside a destroy gives no answer", ops: []string{"sweep", "destroy"},
			events: []string{"it starts unlisted", "its next lookup gives no answer"},
		},
		{
			name: "a job started here is destroyed", launched: true,
			ops: []string{"sweep", "destroy"}, events: []string{"its files go"},
		},
		{
			name: "the lease of a job started here is lost", launched: true,
			ops: []string{"sweep", "tend"}, events: []string{"its lease is lost", "it ends"},
		},
		{
			name: "the lease of a job no list shows is lost", launched: true,
			ops: []string{"sweep", "tend"}, events: []string{"its files go", "its lease is lost"},
		},
		{
			name: "a job whose lease was lost is destroyed", launched: true,
			ops: []string{"sweep", "destroy"}, events: []string{"its lease is lost"},
		},
		{
			name: "the lease of a job that may still run is over", begins: "it runs with its files gone",
			ops: []string{"sweep", "tend"}, events: []string{"its lease is over", "its next lookup gives no answer"},
		},
		{
			name: "no list names a job that may still run, whose lease is over", begins: "it runs with its files gone",
			ops: []string{"sweep", "tend"}, events: []string{"no list names it", "its lease is over"},
		},
		{
			name: "a job started here is destroyed beside a recovery", launched: true,
			ops: []string{"recover", "destroy", "tend"}, events: []string{"its host stops answering"},
		},
		{
			name: "a job that may still run is destroyed beside a recovery", launched: true,
			ops: []string{"recover", "destroy"}, events: []string{"its files go", "its lease is over"},
		},
		{
			name: "a failed launch's machine starts as its time is up", pending: true, inOrder: true,
			ops: []string{"tend", "tend"}, events: []string{"almost five minutes pass", "it starts", "time passes"},
		},
		{
			name: "a job that may still run is found by name, and its lease is over", begins: "it runs with its files gone",
			ops: []string{"tend", "sweep"}, events: []string{"no list names it", "it is found by name", "its lease is over"}, inOrder: true,
		},
		{
			name: "a job lands beside a list that says it may run", ops: []string{"sweep", "destroy"},
			events: []string{"it runs with its files gone"},
		},
		{
			name: "a job lands beside a recovery whose list says it may run", ops: []string{"recover", "destroy"},
			events: []string{"it runs with its files gone"},
		},
		{
			name: "a failed launch lands after its release failed, and its stop fails", pending: true, inOrder: true,
			begins: "its next release and its next stop fail", ops: []string{"tend", "tend", "destroy"},
			events: []string{"almost five minutes pass", "time passes", "it starts"},
		},
		{
			name: "a held job ends and its release fails", begins: "it starts",
			ops: []string{"tend", "sweep", "tend"}, inOrder: true, events: []string{"its next release fails", "it ends"},
		},
		{
			name: "a job started here is renamed by hand", launched: true,
			ops: []string{"sweep", "tend"}, events: []string{"it is renamed by hand", "it ends"},
		},
		{
			name: "a job renamed by hand is destroyed", launched: true,
			ops: []string{"sweep", "destroy"}, events: []string{"it is renamed by hand"},
		},
		{
			name: "a held job is renamed by hand", begins: "it starts",
			ops: []string{"sweep", "tend"}, events: []string{"it is renamed by hand", "it ends"},
		},
		{
			name: "another machine has the name of a job started here", launched: true,
			ops: []string{"sweep", "destroy"}, events: []string{"another machine has its name"},
		},
		{
			name: "another machine has the name of a held job", begins: "it starts", inOrder: true,
			ops: []string{"recover", "tend", "destroy"}, events: []string{"another machine has its name"},
		},
		{
			name: "a job started here ends and its lease is over", launched: true,
			ops: []string{"sweep", "tend"}, events: []string{"it ends", "its lease is over"},
		},
		{name: "all three", ops: []string{"sweep", "tend", "destroy"}, events: []string{"it starts"}, inOrder: true},
		{name: "a held job ends", begins: "it starts", ops: []string{"sweep", "tend", "tend"}, events: []string{"it ends"}},
		{
			name: "a held job no list shows ends", begins: "it starts",
			ops: []string{"sweep", "tend"}, events: []string{"its files go", "it ends"},
		},
		{
			name: "a tend out of time", begins: "it starts unlisted",
			ops: []string{"sweep", "tend"}, events: []string{"its files go", "time passes"},
		},
		{
			name: "a round cut short and one that fails", ops: []string{"sweep", "sweep"},
			events: []string{"the first gives up", "its next list fails", "it starts unlisted"},
		},
		{name: "a sweep out of time", ops: []string{"sweep"}, events: []string{"it starts unlisted", "time passes", "time passes"}},
		{
			name: "files that go and come back", begins: "it starts unlisted",
			ops: []string{"sweep", "tend"}, events: []string{"its files go", "its files are back"},
		},
		{
			name: "an unknown job ends", begins: "it starts unlisted",
			ops: []string{"sweep", "tend"}, events: []string{"its files go", "it ends"},
		},
		{
			name: "a lookup past its time finds it as the next says it is gone", inOrder: true,
			ops: []string{"recover", "destroy"}, events: []string{"time passes", "it starts unlisted"}, byChance: true,
		},
		{
			name: "a failed launch is found past its lookup's time", pending: true, inOrder: true,
			ops: []string{"sweep", "tend"}, events: []string{"time passes", "it starts unlisted"},
		},
		{
			name: "a list shows a failed launch as its time is up", pending: true, inOrder: true, byChance: true,
			ops:    []string{"tend", "tend", "sweep"},
			events: []string{"almost five minutes pass", "time passes", "it starts"},
		},
		{
			name: "a list shows a failed launch between two lookups", pending: true, inOrder: true, byChance: true,
			ops:    []string{"tend", "sweep", "tend"},
			events: []string{"almost five minutes pass", "it starts", "time passes"},
		},
		// TWO JOBS, where what is said of one must say nothing of the other.
		{
			name: "two jobs: one lands as the other is said gone", other: &orderOther{},
			ops: []string{"sweep"}, events: []string{"it starts unlisted"},
		},
		{
			name: "two jobs: one ends as the other lands", begins: "it starts unlisted", other: &orderOther{},
			ops: []string{"sweep"}, events: []string{"it ends", "the other's: it starts unlisted"},
		},
		{
			name: "two jobs: one is destroyed beside a sweep that asks about the other", launched: true,
			other: &orderOther{begins: "it starts unlisted"}, inOrder: true,
			ops: []string{"sweep", "destroy"}, events: []string{"the other's: its files go"},
		},
		{
			name: "two jobs: a held one ends while the other's lookup gives no answer", begins: "it starts",
			other: &orderOther{begins: "it starts"}, inOrder: true,
			ops: []string{"tend", "sweep"}, events: []string{"it ends", "the other's: its next lookup gives no answer"},
		},
		{
			name: "two jobs: a failed launch lands beside a sweep that asks about the other", pending: true,
			other: &orderOther{}, inOrder: true,
			ops: []string{"tend", "sweep"}, events: []string{"it starts unlisted"},
		},
		{
			name: "two jobs: a list fails between the end of one and the start of the other", begins: "it starts",
			other: &orderOther{}, inOrder: true,
			ops: []string{"sweep", "sweep"}, events: []string{"its next list fails", "it ends", "the other's: it starts unlisted"},
		},
		{
			name: "two jobs: another process holds one of them", begins: "it starts",
			other: &orderOther{begins: "it starts unlisted"},
			ops:   []string{"sweep", "tend"}, events: []string{"another process holds it", "the other's: its files go"},
		},
		{
			name: "two jobs: the lease of one that may run is over beside the other's", begins: "it runs with its files gone",
			other: &orderOther{begins: "it runs with its files gone"}, inOrder: true,
			ops: []string{"sweep", "tend"}, events: []string{"its lease is over", "the other's: its files are back"},
		},
	}

	var ran, taken atomic.Int64

	// ONCE EVERY CASE HAS ENDED, which is when a test's cleanup runs. A run of some cases by name proves nothing of all.
	t.Cleanup(func() {
		switch n := taken.Load(); {
		case ran.Load() != int64(len(cases)):
			t.Logf("only %d of %d cases ran", ran.Load(), len(cases))
		case raceBuild:
			t.Logf("%d orders of each of %d cases, chosen by chance from the seed %d", racedOrders, len(cases), orderSeed)
		case n != everyOrder:
			t.Errorf("%d orders were taken, want everyOrder's %d: a case that is added or changed changes it", n, everyOrder)
		default:
			t.Logf("every order was taken: %d orders of %d cases", n, len(cases))
		}
	})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			const most = 300_000

			var choices []int

			orders, broke, first := 0, map[string]int{}, map[string][]string{}

			judged := func(steps, broken []string) {
				for _, rule := range broken {
					broke[rule]++
					if len(first[rule]) == 0 || len(steps) < len(first[rule]) {
						first[rule] = steps
					}
				}
			}

			// TWO JOBS ARE WALKED IN A MAP'S ORDER, so no order of theirs can be taken again: many are taken by chance.
			sampled := uint64(20_000)
			if raceBuild {
				sampled = racedOrders
			}

			byChance := raceBuild || tc.byChance || tc.other != nil
			if byChance {
				different := make(map[string]bool)

				for i := range sampled {
					synctest.Test(t, func(t *testing.T) {
						_, steps, broken := tc.run(t, nil, rand.New(rand.NewPCG(orderSeed, i)))
						different[strings.Join(steps, "\n")] = true
						judged(steps, broken)
					})

					orders++
				}

				t.Logf("%d of the orders are different", len(different))
			}

			for ; !byChance && orders < most; orders++ {
				var counts []int

				synctest.Test(t, func(t *testing.T) {
					var steps, broken []string

					counts, steps, broken = tc.run(t, choices, nil)
					judged(steps, broken)
				})

				// THE NEXT ORDER: the last step that had another choice takes it.
				last := len(counts) - 1
				for ; last >= 0; last-- {
					if at(choices, last)+1 < counts[last] {
						break
					}
				}

				if last < 0 {
					orders++

					break
				}

				next := make([]int, last+1)
				copy(next, choices)
				next[last]++
				choices = next
			}

			t.Logf("%d orders", orders)
			ran.Add(1)
			taken.Add(int64(orders))

			if orders == most {
				t.Errorf("not every order was taken in %d", most)
			}

			for _, rule := range slices.Sorted(maps.Keys(broke)) {
				t.Errorf("%s in %d of %d orders, such as:\n  %s", rule, broke[rule], orders, strings.Join(first[rule], "\n  "))
			}
		})
	}
}

func at(choices []int, i int) int {
	if i < len(choices) {
		return choices[i]
	}

	return 0
}
