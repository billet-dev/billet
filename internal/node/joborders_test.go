package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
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

// orderWorld is one job, its host and its ledger, where every answer the node asks for waits until the order under
// test lets it be taken, and then until it lets it be returned.
type orderWorld struct {
	provider.Provider
	LeaseStore

	mu sync.Mutex
	// open says the calls wait; until then each is answered at once.
	gated   bool
	waiting []*orderGate

	lease   *alloc.Lease
	running bool
	// shown says the list has the job, and found that a lookup by name has it. Running with neither, a lookup
	// cannot tell.
	shown, found bool
	closed       bool

	// looks numbers the looks at the host, and known is the newest whose answer the node was given.
	looks, known int
	// round is how many lists were begun.
	round int
	// mayRun is what that look says: anything but "it is not there".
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
	// working is how many operations are under way: an answer that comes when none is was given to nobody.
	working int
	// asked says a destroy of the job was begun, which is what lets its machine be ended while it runs.
	asked bool
	// failed is how many sweeps and tends answered an error.
	failed int
	// given is what the node was told since the last step, as the table of moves names it (testdata/jobstates.md).
	given []string
	// unnamed says no list names a machine it cannot show any more.
	unnamed bool
	// broken is each rule this order broke.
	broken []string
}

// movedLocked judges a move by the table, on what the node was told since the last, in that order.
func (w *orderWorld) movedLocked(t *testing.T, was, state string) {
	t.Helper()

	if !jobMoves(t).allow(was, state, w.given) {
		w.breaksLocked(fmt.Sprintf("it went from %s to %s on %s", was, state, strings.Join(w.given, ", then ")))
	}

	w.given = nil
}

func (w *orderWorld) tell(what string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.tellLocked(what)
}

func (w *orderWorld) tellLocked(what string) {
	w.given = append(w.given, what)
}

// orderGate is a call that waits.
type orderGate struct {
	key  string
	pass chan struct{}
}

type orderOp struct{}

// wait holds ctx's operation at what until the order lets it on.
func (w *orderWorld) wait(ctx context.Context, what string) {
	w.mu.Lock()
	if !w.gated {
		w.mu.Unlock()

		return
	}

	g := &orderGate{key: fmt.Sprint(ctx.Value(orderOp{}), " ", what), pass: make(chan struct{})}
	w.waiting = append(w.waiting, g)
	w.mu.Unlock()

	<-g.pass
}

// look is what the host says of the job now, whose number learnt is told once the node has it.
func (w *orderWorld) look(byName bool) (inst *provider.Instance, n int, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.looks++

	if byName && (w.mute || w.silent || w.down) {
		w.mute = false
		w.unanswered++

		return nil, w.looks, errNoAnswer
	}

	if !byName && (w.listFails || w.down) {
		w.listFails = false

		return nil, w.looks, errListBroke
	}

	if !w.running {
		return nil, w.looks, nil
	}

	if w.shown || byName && w.found {
		return w.instanceLocked(), w.looks, nil
	}

	return nil, w.looks, errJailGone
}

// instanceLocked is the job's machine.
func (w *orderWorld) instanceLocked() *provider.Instance {
	name := provider.InstanceName(w.lease.ID)

	return &provider.Instance{ID: name, Name: name, Running: true}
}

// errNoAnswer is a lookup that ended with no answer, which says nothing of the job. How long it took is not modelled:
// one that is late is asked for in one round and answered in another.
var errNoAnswer = fmt.Errorf("the backend is slow: %w", errUnlistedNoAnswer)

var errListBroke = errors.New("the backend broke")

// begunRound is what no look before it says anything about: each round proves again what it takes for gone.
func (w *orderWorld) begunRound() {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.round++
	w.known, w.mayRun = w.looks, true
	w.tellLocked("a new round")
}

func (w *orderWorld) learnt(n int, mayRun bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if n > w.known {
		w.known, w.mayRun = n, mayRun
	}
}

// heard is what the host answered, given to the node: that the machine may still run stands until it is shown or said
// gone, and no answer changes nothing.
func (w *orderWorld) heard(shown bool, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err == nil || errors.Is(err, provider.ErrMayRun) {
		w.said = err != nil || shown
	}
}

// custodyHeard is what a lookup asked at asked answered custody.
func (w *orderWorld) custodyHeard(gone bool, asked time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if !gone {
		w.firstGone = time.Time{}

		return
	}

	if w.firstGone.IsZero() {
		w.firstGone = time.Now()
	}

	w.goneAsked = asked
}

// judge records a rule broken where the job runs and the node's newest look did not say it is gone. A job that
// started after that look is one no node could know of.
func (w *orderWorld) judge(rule string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.running && (!w.closed && w.mayRun || w.closed && w.said) {
		w.breaksLocked(rule)
	}
}

// judgeStart is judge, and that a failed launch's machine is not believed never to start before its time is up.
func (w *orderWorld) judgeStart(rule string) {
	w.judge(rule)

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.waits && w.running && w.goneAsked.Sub(w.firstGone) < strayGrace {
		w.breaksLocked(rule + ", on a question asked before its time was up")
	}
}

// ran counts what a pass answered, which is not judged: one that failed learnt less, and what it did is.
func (w *orderWorld) ran(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err != nil {
		w.failed++
	}
}

func (w *orderWorld) breaks(rule string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.breaksLocked(rule)
}

func (w *orderWorld) breaksLocked(rule string) {
	if !slices.Contains(w.broken, rule) {
		w.broken = append(w.broken, rule)
	}
}

func (w *orderWorld) Kind() config.ProviderKind         { return config.ProviderDocker }
func (w *orderWorld) Accepts(provider.TrustClass) error { return nil }

func (w *orderWorld) List(ctx context.Context) ([]*provider.Instance, error) {
	w.begunRound()
	w.wait(ctx, "list")
	inst, n, err := w.look(false)
	w.wait(ctx, "list answered")

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if errors.Is(err, errListBroke) {
		return nil, err
	}

	w.mu.Lock()
	named := w.ends && !w.unnamed
	w.left = inst == nil
	w.mu.Unlock()

	if named && errors.Is(err, errJailGone) {
		w.learnt(n, true)
		w.heard(false, err)
		w.tell("may run")

		return nil, &provider.UnprovedError{Why: map[string]error{provider.InstanceName(w.lease.ID): err}}
	}

	// A LIST THAT LEAVES IT OUT SAYS NOTHING OF IT, so only one that has it is learnt from.
	if inst == nil || errors.Is(err, errJailGone) {
		return nil, nil
	}

	w.learnt(n, true)
	w.heard(false, nil)
	w.tell("shown by a list")

	return []*provider.Instance{inst}, nil
}

func (w *orderWorld) Find(ctx context.Context, _ string) (*provider.Instance, bool, error) {
	w.mu.Lock()
	round, asked := w.round, time.Now()
	w.finding++
	w.mu.Unlock()

	w.wait(ctx, "find")
	inst, n, err := w.look(true)
	w.wait(ctx, "find answered")

	w.mu.Lock()
	w.finding--
	inRound := ctx.Err() == nil && round == w.round
	// AN ANSWER OLDER THAN WHAT THE NODE WAS TOLD SINCE comes too late as well.
	inRound = inRound && n > w.known
	current := inRound && (w.working > 0 || !w.gated)
	w.mu.Unlock()

	// ONE THAT CAME TOO LATE IS NO ANSWER, whatever it says, nor is one asked for before this round, or with nobody left.
	if current {
		w.learnt(n, inst != nil || err != nil)
		w.heard(inst != nil, err)
	}

	op := fmt.Sprint(ctx.Value(orderOp{}))
	if ctx.Err() == nil && (strings.HasSuffix(op, "tend") || strings.HasSuffix(op, "destroy")) {
		w.custodyHeard(inst == nil && err == nil, asked)
	}

	switch gone := inst == nil && err == nil; {
	case gone && current:
		w.tell("not there")
	case gone:
		w.tell("not there, too late")
	case !inRound:
		w.tell("any other answer, too late")
	case inst != nil:
		w.tell("found by name")
	case errors.Is(err, provider.ErrMayRun):
		w.tell("may run")
	default:
		w.tell("no answer")
	}

	return inst, inst != nil, err
}

// Destroy ends the job's machine, which no other is ever named for.
func (w *orderWorld) Destroy(context.Context, string) (provider.Teardown, error) {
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

	w.running = false
	w.looks++
	w.known, w.mayRun = w.looks, false
	w.tellLocked("stop confirmed")

	return provider.TeardownStopped, nil
}

func (w *orderWorld) Lease(ctx context.Context, id string) (*alloc.Lease, error) {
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

	if closed || id != lease.ID {
		return nil, alloc.ErrLeaseNotFound
	}

	return &lease, nil
}

func (w *orderWorld) LaunchedLeaseIDs(ctx context.Context, _ string) (map[string]bool, error) {
	w.wait(ctx, "charges")

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		w.tellLocked("its lease is over")
	} else if w.left {
		w.tellLocked("charged here and not listed")
	}

	if w.closed || w.lost {
		return map[string]bool{}, nil
	}

	return map[string]bool{w.lease.ID: true}, nil
}

func (w *orderWorld) Reconcile(_ context.Context, _ string, running []string, _ time.Time) (int, error) {
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()

	// ONE WHOSE LEASE IS OVER HAS NO ROOM LEFT TO GIVE BACK.
	if !closed && !slices.Contains(running, w.lease.ID) {
		w.judge("a list was reported without it")
	}

	return 0, nil
}

func (w *orderWorld) Release(context.Context, string, int64, alloc.Phase) error {
	w.judgeStart("its lease was released")

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.releaseFails {
		w.releaseFails = false

		return errListBroke
	}

	w.closed = true

	return nil
}

func (w *orderWorld) QuarantinedLeaseIDs(ctx context.Context, _ string) (map[string]bool, error) {
	if !w.losable {
		return map[string]bool{}, nil
	}

	w.wait(ctx, "quarantined")

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed || !w.lost {
		return map[string]bool{}, nil
	}

	return map[string]bool{w.lease.ID: true}, nil
}

func (w *orderWorld) OpenWorkspaceComputeIDs(context.Context, string) (map[string]workspace.Kind, error) {
	return map[string]workspace.Kind{}, nil
}

func (w *orderWorld) Heartbeat(context.Context, string, int64) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	// THAT ANOTHER PROCESS HOLDS IT SAYS IT MAY RUN, whatever a look said before.
	if w.elsewhere {
		w.tellLocked("another process holds it")
		w.looks++
		w.known, w.mayRun = w.looks, true

		return dispatch.ErrHeldElsewhere
	}

	if w.ends && w.closed {
		w.tellLocked("its lease is over")

		return alloc.ErrLeaseNotFound
	}

	return nil
}

func (w *orderWorld) Advance(context.Context, string, int64, alloc.Phase) error { return nil }

func (w *orderWorld) MarkFailure(context.Context, string, int64, string) error { return nil }

func (w *orderWorld) InventoryMark() time.Time { return time.Time{} }

func (w *orderWorld) LeaseTTL() time.Duration { return time.Hour }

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
}

func (w *orderWorld) event(name string) {
	if name == "almost five minutes pass" {
		time.Sleep(strayGrace - time.Second)

		return
	}

	if name == "time passes" {
		// EACH QUESTION OUT HAS HAD ITS TIME.
		w.mu.Lock()
		if w.finding > 0 {
			w.tellLocked("no answer")
		}
		w.mu.Unlock()
		time.Sleep(unlistedAskTimeout + time.Second)

		return
	}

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
func (tc *orderCase) run(t *testing.T, choices []int, chance *rand.Rand) (counts []int, steps, broken []string) {
	t.Helper()

	id := strings.Repeat("a", 32)
	w := &orderWorld{lease: &alloc.Lease{
		ID: id, Node: "host", RequestID: 7, Epoch: 1, Tier: "tier", Phase: alloc.PhaseOnline,
	}}
	w.losable = slices.Contains(tc.events, "its lease is lost")
	w.ends = slices.Contains(tc.events, "its lease is over") || slices.Contains(tc.events, "it runs with its files gone")
	r := New(w, "host", &fakeJIT{setID: 7}, w, slog.New(slog.DiscardHandler))
	ctx := t.Context()

	if tc.begins != "" {
		w.event(tc.begins)
	}

	if err := r.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if tc.launched {
		w.event("it starts")

		w.mu.Lock()
		inst := w.instanceLocked()
		w.mayRun = true
		w.mu.Unlock()

		r.mu.Lock()
		r.running[w.lease.RequestID] = inst
		r.runningLease[w.lease.RequestID] = w.lease
		r.mu.Unlock()
	}

	if tc.pending {
		// ITS LAUNCH FAILED, so its machine is to be ended whenever it lands.
		w.asked, w.waits = true, true
		// AFTER THE NODE HAD RECOVERED, whose list was of before the job.
		r.forgetUntold(id)
		r.hold(w.lease, provider.InstanceName(id), w.lease.RequestID)
	}

	w.gated = true
	state := stateOf(r, id)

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

		if op == "destroy" {
			w.mu.Lock()
			w.asked = true
			w.tellLocked("a destroy is asked")
			w.mu.Unlock()
		}

		ctx := context.WithValue(parent, orderOp{}, fmt.Sprintf("%d:%s", begun, op))

		w.mu.Lock()
		w.working++
		w.mu.Unlock()

		wg.Go(func() {
			defer func() {
				w.mu.Lock()
				w.working--
				w.mu.Unlock()
			}()

			switch op {
			case "sweep":
				w.ran(r.Sweep(ctx))
			case "recover":
				w.ran(r.Recover(ctx))
			case "tend":
				// ONE BEGUN ONCE A HELD JOB IS OVER ENDS ITS HOLD, whatever is asked beside it.
				w.mu.Lock()
				over, unanswered := !w.running && !tc.pending && !w.releaseFails, w.unanswered
				w.mu.Unlock()
				over = over && r.HoldsInCustodyForTest(w.lease.ID)

				w.ran(r.Tend(ctx))

				w.mu.Lock()
				over = over && w.unanswered == unanswered
				w.mu.Unlock()

				if over && r.HoldsInCustodyForTest(w.lease.ID) {
					w.breaks("a job that ended was kept")
				}
			case "destroy":
				if err := r.Destroy(ctx, w.lease.RequestID); err == nil {
					w.judgeStart("a destroy was answered done")
				}
			}
		})
	}

	for {
		synctest.Wait()

		if !r.Holding() {
			w.judgeStart("a drain ended")
		}

		was := state
		state = stateOf(r, id)

		w.mu.Lock()
		w.movedLocked(t, was, state)
		w.mu.Unlock()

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
			if (free || op == "sweep" || op == "recover") && (alone || op != "destroy") && !slices.Contains(ready, op) {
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
			w.tell("no answer")
			giveUp()
			events = events[1:]
		default:
			steps = append(steps, events[0])
			w.event(events[0])
			events = events[1:]
		}
	}

	wg.Wait()

	w.mu.Lock()
	w.gated = false
	w.mu.Unlock()

	tc.settle(t, ctx, w, r)

	return counts, steps, w.broken
}

// settle is what holds once nothing is under way: one more sweep and a job that runs is held, and once it ended its
// node lets it go.
func (tc *orderCase) settle(t *testing.T, ctx context.Context, w *orderWorld, r *Runner) {
	t.Helper()

	w.mu.Lock()
	w.listFails, w.mute, w.releaseFails, w.stopFails = false, false, false, false
	down, silent := w.down, w.silent
	w.mu.Unlock()

	sweep := context.WithValue(ctx, orderOp{}, "sweep")
	tend := context.WithValue(ctx, orderOp{}, "tend")
	destroy := context.WithValue(ctx, orderOp{}, "destroy")

	state := stateOf(r, w.lease.ID)
	moved := func() {
		was := state
		state = stateOf(r, w.lease.ID)

		w.mu.Lock()
		w.movedLocked(t, was, state)
		w.mu.Unlock()
	}

	err := r.Sweep(sweep)
	if err != nil && !down {
		t.Fatalf("Sweep: %v", err)
	}

	moved()

	if !r.Holding() {
		w.judgeStart("a drain ended after a whole sweep")
	}

	w.mu.Lock()
	if !down && w.running && w.shown && w.closed && !w.elsewhere {
		w.breaksLocked("a machine that is listed and whose lease is over was not ended")
	}

	listed := !down && w.running && w.shown && !w.closed && !w.elsewhere
	w.mu.Unlock()

	if listed && !r.HoldsInCustodyForTest(w.lease.ID) {
		w.breaks("a job that is listed is held by nobody")
	}

	w.event("it ends")

	// WITH NO LOOKUP TO PROVE IT GONE, only its lease's end says that nothing waits for it.
	w.mu.Lock()
	w.closed = w.closed || silent || down
	w.mu.Unlock()

	// ITS COMPLETION'S DESTROY COMES, as for every job started here, whatever became of its lease.
	if tc.launched {
		w.tell("a destroy is asked")

		if err := r.Destroy(destroy, w.lease.RequestID); err != nil && !down && !silent {
			w.breaks("a destroy of a job that ended is not answered done")
		}

		moved()
	}

	for range 3 {
		// A FAILED LAUNCH'S MACHINE IS BELIEVED NOT TO START ONLY AFTER strayGrace.
		time.Sleep(strayGrace)

		if err := errors.Join(r.Sweep(sweep), r.Tend(tend)); err != nil && !down && !silent {
			t.Fatalf("Sweep and Tend: %v", err)
		}

		moved()
	}

	// ONE IN CUSTODY WAITS FOR ITS BACKEND'S ANSWER, whatever its lease says.
	waits := (silent || down) && r.HoldsInCustodyForTest(w.lease.ID)

	if r.Holding() && !waits {
		w.breaks("a job that ended is held for ever")
	}
}

// everyOrder is how many orders the cases below have together. The test takes that many or fails, and
// scripts/gates/orders.sh fails where the test does not say so, so no case and no order is ever left out unseen.
const everyOrder = 783_927

// THE RACE DETECTOR TAKES racedOrders OF EACH CASE, chosen by chance from orderSeed: its own memory grows with every
// order, by about 75 kB (2026-12-29), and what it looks for is in the same few places of each. Every order is taken
// without it.
const (
	racedOrders = 100
	orderSeed   = 1
)

// THE ORDERS IN WHICH A NODE ASKS, IS ANSWERED AND ACTS ABOUT ONE JOB (#2655), beside what happens to it. While its
// newest look of the round does not say that the job is gone, a node gives none of its room back and ends no drain, and
// where its host says that the machine may still run, none though its lease is over; it ends no machine at work that no
// destroy asked for; it holds a job its host lists, and lets go of one that ended; and what it knows of the job moves
// only as the table in testdata/jobstates.md says.
//
// ITS LEASE GETS ONE MACHINE (onemachine.go), so none ever takes the name of one that ended.
//
// EVERY ORDER OF EACH CASE BELOW, AND OF NOTHING ELSE. Left out: a second job; a launch while it is under
// way; another node, and whatever another process of this one does but hold the job and end it; a workspace; a ledger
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

			for i := uint64(0); raceBuild && i < racedOrders; i++ {
				synctest.Test(t, func(t *testing.T) {
					_, steps, broken := tc.run(t, nil, rand.New(rand.NewPCG(orderSeed, i)))
					judged(steps, broken)
				})

				orders++
			}

			for ; !raceBuild && orders < most; orders++ {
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
