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
	// asked says a destroy of the job was begun, which is what lets its machine be ended while it runs.
	asked bool
	// failed is how many sweeps and tends answered an error.
	failed int
	// broken is each rule this order broke.
	broken []string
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

	if !byName && w.listFails {
		w.listFails = false

		return nil, w.looks, errListBroke
	}

	if !w.running {
		return nil, w.looks, nil
	}

	if w.shown || byName && w.found {
		name := provider.InstanceName(w.lease.ID)

		return &provider.Instance{ID: name, Name: name, Running: true}, w.looks, nil
	}

	return nil, w.looks, errJailGone
}

var errListBroke = errors.New("the backend broke")

// begunRound is what no look before it says anything about: each round proves again what it takes for gone.
func (w *orderWorld) begunRound() {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.round++
	w.known, w.mayRun = w.looks, true
}

func (w *orderWorld) learnt(n int, mayRun bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if n > w.known {
		w.known, w.mayRun = n, mayRun
	}
}

// judge records a rule broken where the job runs and the node's newest look did not say it is gone. A job that
// started after that look is one no node could know of.
func (w *orderWorld) judge(rule string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.running && !w.closed && w.mayRun {
		w.breaksLocked(rule)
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

	// A LIST THAT LEAVES IT OUT SAYS NOTHING OF IT, so only one that has it is learnt from.
	if inst == nil || errors.Is(err, errJailGone) {
		return nil, nil
	}

	w.learnt(n, true)

	return []*provider.Instance{inst}, nil
}

func (w *orderWorld) Find(ctx context.Context, _ string) (*provider.Instance, bool, error) {
	w.mu.Lock()
	round := w.round
	w.mu.Unlock()

	w.wait(ctx, "find")
	inst, n, err := w.look(true)
	w.wait(ctx, "find answered")

	w.mu.Lock()
	current := round == w.round
	w.mu.Unlock()

	// ONE THAT CAME TOO LATE IS NO ANSWER, whatever it says, nor is one asked for before this round.
	if ctx.Err() == nil && current {
		w.learnt(n, inst != nil || err != nil)
	}

	return inst, inst != nil, err
}

func (w *orderWorld) Destroy(context.Context, string) (provider.Teardown, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.running && !w.asked {
		w.breaksLocked("a machine at work was ended")
	}

	w.running = false

	return provider.TeardownStopped, nil
}

func (w *orderWorld) Lease(ctx context.Context, id string) (*alloc.Lease, error) {
	w.wait(ctx, "lease")

	w.mu.Lock()
	closed, lease := w.closed, *w.lease
	w.mu.Unlock()

	w.wait(ctx, "lease answered")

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
		return map[string]bool{}, nil
	}

	return map[string]bool{w.lease.ID: true}, nil
}

func (w *orderWorld) Reconcile(_ context.Context, _ string, running []string, _ time.Time) (int, error) {
	if !slices.Contains(running, w.lease.ID) {
		w.judge("a list was reported without it")
	}

	return 0, nil
}

func (w *orderWorld) Release(context.Context, string, int64, alloc.Phase) error {
	w.judge("its lease was released")

	w.mu.Lock()
	defer w.mu.Unlock()

	w.closed = true

	return nil
}

func (w *orderWorld) QuarantinedLeaseIDs(context.Context, string) (map[string]bool, error) {
	return map[string]bool{}, nil
}

func (w *orderWorld) OpenWorkspaceComputeIDs(context.Context, string) (map[string]workspace.Kind, error) {
	return map[string]workspace.Kind{}, nil
}

func (w *orderWorld) Heartbeat(context.Context, string, int64) error { return nil }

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
}

func (w *orderWorld) event(name string) {
	if name == "time passes" {
		time.Sleep(unlistedAskTimeout + time.Second)

		return
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	switch name {
	case "it starts":
		w.running, w.shown, w.found = true, true, true
	case "it starts unlisted":
		w.running, w.shown, w.found = true, false, true
	case "its files go":
		w.shown, w.found = false, false
	case "its files are back":
		w.shown, w.found = true, true
	case "it ends":
		w.running = false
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
	r := New(w, "host", &fakeJIT{setID: 7}, w, slog.New(slog.DiscardHandler))
	ctx := t.Context()

	if tc.begins != "" {
		w.event(tc.begins)
	}

	if err := r.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	w.gated = true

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
			w.mu.Unlock()
		}

		ctx := context.WithValue(parent, orderOp{}, fmt.Sprintf("%d:%s", begun, op))

		wg.Go(func() {
			switch op {
			case "sweep":
				w.ran(r.Sweep(ctx))
			case "tend":
				// ONE BEGUN ONCE A HELD JOB IS OVER ENDS ITS HOLD, whatever is asked beside it.
				w.mu.Lock()
				over := !w.running
				w.mu.Unlock()
				over = over && r.HoldsInCustodyForTest(w.lease.ID)

				w.ran(r.Tend(ctx))

				if over && r.HoldsInCustodyForTest(w.lease.ID) {
					w.breaks("a job that ended was kept")
				}
			case "destroy":
				if err := r.Destroy(ctx, w.lease.RequestID); err == nil {
					w.judge("a destroy was answered done")
				}
			}
		})
	}

	for {
		synctest.Wait()

		if !r.Holding() {
			w.judge("a drain ended")
		}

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
			waiting = slices.DeleteFunc(waiting, func(g *orderGate) bool { return strings.HasSuffix(g.key, "sweep lease answered") })
		}

		var ready []string
		for _, op := range ops {
			if (free || op == "sweep") && !slices.Contains(ready, op) {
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
	w.listFails = false
	w.mu.Unlock()

	if err := r.Sweep(ctx); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if !r.Holding() {
		w.judge("a drain ended after a whole sweep")
	}

	w.mu.Lock()
	listed := w.running && w.shown && !w.closed
	w.mu.Unlock()

	if listed && !r.HoldsInCustodyForTest(w.lease.ID) {
		w.breaks("a job that is listed is held by nobody")
	}

	w.event("it ends")

	for range 3 {
		time.Sleep(time.Minute)

		if err := errors.Join(r.Sweep(ctx), r.Tend(ctx)); err != nil {
			t.Fatalf("Sweep and Tend: %v", err)
		}
	}

	if r.Holding() {
		w.breaks("a job that ended is held for ever")
	}
}

// everyOrder is how many orders the cases below have together. The test takes that many or fails, and
// scripts/gates/orders.sh fails where the test does not say so, so no case and no order is ever left out unseen.
const everyOrder = 59_744

// THE RACE DETECTOR TAKES racedOrders OF EACH CASE, chosen by chance from orderSeed: its own memory grows with every
// order, by about 75 kB (2026-12-29), and what it looks for is in the same few places of each. Every order is taken
// without it.
const (
	racedOrders = 100
	orderSeed   = 1
)

// THE ORDERS IN WHICH A NODE ASKS, IS ANSWERED AND ACTS ABOUT ONE JOB (#2655), beside what happens to it. While its
// newest look of the round does not say that the job is gone, a node gives none of its room back and ends no drain; it
// ends no machine at work that no destroy asked for; and it holds a job its host lists, and lets go of one that ended.
//
// EVERY ORDER OF EACH CASE BELOW, AND OF NOTHING ELSE. Left out: a second job, a launch of this process, another
// process or node, a workspace; a ledger that fails or changes hands; a paused machine and a teardown not confirmed;
// a list that never returns; what happens between two steps of the node that ask nothing, as inside a destroy; and
// orders a case does not name, as events in another sequence, or operations' where the case says inOrder. IT ALSO
// RUNS WHAT THE NODE'S LOOP DOES NOT: there a sweep never runs beside a destroy, a tend or another sweep.
func TestEveryOrderOfOneJobsAnswers(t *testing.T) {
	t.Parallel()

	cases := []orderCase{
		{name: "a late start and a sweep", ops: []string{"sweep", "tend"}, events: []string{"it starts"}},
		{name: "a late start out of the list", ops: []string{"sweep", "tend"}, events: []string{"it starts unlisted"}},
		{name: "two sweeps", ops: []string{"sweep", "sweep"}, events: []string{"it starts"}},
		{name: "a destroy and a sweep", ops: []string{"sweep", "destroy"}, events: []string{"it starts"}},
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
