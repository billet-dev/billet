package nodeclient_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeclient"
	"github.com/billet-dev/billet/internal/nodeplane"
)

// startingCompute holds every browser session's start open until release is closed, and a
// job's destroy until holdDestroy's channel closes, counting the starts open at once, the
// most of one compute's, whether a workspace's destroy, a find or a sweep reached the compute
// while any start was open, and each command the loop ran in line.
type startingCompute struct {
	*fakeCompute

	release chan struct{}
	once    sync.Once

	mu              sync.Mutex
	inflight        map[string]int
	open            int
	most            int
	mostOfOne       int
	destroyedDuring bool
	foundDuring     bool
	sweptDuring     bool
	sweeps          int
	inLine          []string
	turns           []string
	destroyHeld     chan struct{}
	destroying      bool
	// launchHeld holds every job's launch while it is open, counting those held.
	launchHeld chan struct{}
	launching  int
}

func newStartingCompute() *startingCompute {
	s := &startingCompute{fakeCompute: &fakeCompute{}, release: make(chan struct{}), inflight: map[string]int{}}
	s.onSweep = func(context.Context) error {
		s.mu.Lock()
		defer s.mu.Unlock()

		s.sweeps++

		if s.open > 0 {
			s.sweptDuring = true
		}

		return nil
	}

	return s
}

func (s *startingCompute) letGo() { s.once.Do(func() { close(s.release) }) }

// Destroy holds a job's destroy while destroyHeld is open, as a teardown that waits on its
// guest does, so the destroys' line is busy.
func (s *startingCompute) Destroy(ctx context.Context, requestID int64) error {
	s.mu.Lock()
	held := s.destroyHeld
	s.destroying = true
	s.mu.Unlock()

	if held != nil {
		select {
		case <-held:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return s.fakeCompute.Destroy(ctx, requestID)
}

// Launch holds a job's launch while launchHeld is open, so the launches' slots are taken.
func (s *startingCompute) Launch(ctx context.Context, lease *alloc.Lease, tier *nodeapi.TierSpec, job dispatch.Job,
) error {
	s.mu.Lock()
	held := s.launchHeld
	s.launching++
	s.mu.Unlock()

	if held != nil {
		select {
		case <-held:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return s.fakeCompute.Launch(ctx, lease, tier, job)
}

func (s *startingCompute) WorkspaceCommand(ctx context.Context, kind nodeapi.CommandKind, cmd nodeapi.WorkspaceCommand,
	_ bool,
) nodeapi.CommandResult {
	switch kind {
	case nodeapi.CommandBrowserLaunch:
		s.mu.Lock()
		s.inflight[cmd.Compute]++
		s.open++
		s.most = max(s.most, s.open)
		s.mostOfOne = max(s.mostOfOne, s.inflight[cmd.Compute])
		s.mu.Unlock()

		select {
		case <-s.release:
		case <-ctx.Done():
		}

		s.mu.Lock()
		s.inflight[cmd.Compute]--
		s.open--
		s.mu.Unlock()
	case nodeapi.CommandWorkspaceDestroy, nodeapi.CommandWorkspaceFind:
		s.mu.Lock()
		if s.open > 0 {
			if kind == nodeapi.CommandWorkspaceDestroy {
				s.destroyedDuring = true
			} else {
				s.foundDuring = true
			}
		}
		s.mu.Unlock()
	}

	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}
}

// opened is how many starts are open now, and the most there were at once.
func (s *startingCompute) opened() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.open, s.most
}

// saw says the loop has told of turn (SetTurnsHookForTest).
func (s *startingCompute) saw(turn string) bool { return s.sawSince(0, turn) }

// sweepWaiting says one of the node's own queued sweeps has begun its turn and not yet ended it:
// while a start holds the gate, it waits there behind the start, however long before the start
// it began.
func (s *startingCompute) sweepWaiting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	waits, ran := 0, 0

	for _, t := range s.turns {
		switch t {
		case "node sweep waits":
			waits++
		case "node sweep ran":
			ran++
		}
	}

	return waits > ran
}

// sawSince says the loop has told of turn since it had told of mark turns.
func (s *startingCompute) sawSince(mark int, turn string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, t := range s.turns[mark:] {
		if t == turn {
			return true
		}
	}

	return false
}

// ranInLine says the loop has taken kind and is running it in line.
func (s *startingCompute) ranInLine(kind nodeapi.CommandKind) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, k := range s.inLine {
		if k == string(kind) {
			return true
		}
	}

	return false
}

// aStart is a browser session's start of compute.
func aStart(compute string) nodeapi.WorkspaceCommand {
	return nodeapi.WorkspaceCommand{Compute: compute, Browser: &nodeapi.BrowserStart{
		Session: strings.Repeat("c", 32), Identity: `{"locale":"en-US"}`, Learn: true},
		Network: &nodeapi.WorkspaceNetwork{Public: true}}
}

// startingHarness runs compute on a loop with launch concurrency concurrency (and a sweep every
// sweepEvery, none if zero), recording what it runs in line, and answers the plane and the
// node's name once it registered.
func startingHarness(t *testing.T, compute *startingCompute, concurrency int, sweepEvery time.Duration,
) (*nodeplane.Plane, string) {
	t.Helper()

	p, c := harnessWithCommandTimeout(t, 30*time.Second)
	runLoopWithOptions(t, c, compute, concurrency, func(o *nodeclient.LoopOptions) {
		o.SweepEvery = sweepEvery
		nodeclient.SetInLineHookForTest(o, func(kind string) {
			compute.mu.Lock()
			compute.inLine = append(compute.inLine, kind)
			compute.mu.Unlock()
		})
		nodeclient.SetTurnsHookForTest(o, func(turn string) {
			compute.mu.Lock()
			compute.turns = append(compute.turns, turn)
			compute.mu.Unlock()
		})
	})
	t.Cleanup(compute.letGo)
	waitFor(t, func() bool { return len(p.Nodes()) == 1 })

	return p, p.Nodes()[0]
}

// send asks the plane for kind of body on node, on commands, and answers on the channel it
// returns.
func send(t *testing.T, commands *sync.WaitGroup, p *nodeplane.Plane, node string, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand,
) <-chan nodeapi.CommandResult {
	t.Helper()

	answered := make(chan nodeapi.CommandResult, 1)

	commands.Go(func() {
		res, _, err := p.WorkspaceCommand(t.Context(), node, kind, body, nodeplane.WorkspaceDispatch{})
		if err != nil {
			res.Error = err.Error()
		}

		answered <- res
	})

	return answered
}

// A NODE STARTS BROWSER SESSIONS BESIDE EACH OTHER, AND A DESTROY WAITS FOR THEM (#1132): on its
// loop one node started one session every 7 to 26 seconds whatever its room; beside it, starts
// of several sessions are all asked before any answers, and a destroy, which may be of a
// compute still starting, is taken and held in line until they have.
func TestBrowserStartsRunBesideEachOtherAndADestroyWaitsForThem(t *testing.T) {
	t.Parallel()

	compute := newStartingCompute()
	p, node := startingHarness(t, compute, 4, 0)

	var commands sync.WaitGroup
	t.Cleanup(commands.Wait)
	t.Cleanup(compute.letGo)

	var starts []<-chan nodeapi.CommandResult
	for _, c := range []string{"a", "b", "d"} {
		starts = append(starts, send(t, &commands, p, node, nodeapi.CommandBrowserLaunch, aStart(strings.Repeat(c, 32))))
	}

	waitFor(t, func() bool {
		open, _ := compute.opened()

		return open == 3
	})

	destroyed := send(t, &commands, p, node, nodeapi.CommandWorkspaceDestroy,
		nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)})

	// TAKEN, AND HELD IN LINE behind the starts.
	waitFor(t, func() bool { return compute.ranInLine(nodeapi.CommandWorkspaceDestroy) })

	compute.letGo()

	for i, answered := range starts {
		if res := <-answered; !res.OK {
			t.Errorf("start %d answered %+v", i, res)
		}
	}

	if res := <-destroyed; !res.OK {
		t.Errorf("the destroy answered %+v", res)
	}

	if _, most := compute.opened(); most != 3 {
		t.Errorf("at most %d starts ran at once, want 3", most)
	}

	compute.mu.Lock()
	during := compute.destroyedDuring
	compute.mu.Unlock()

	if during {
		t.Error("a destroy reached the compute while a start was in flight")
	}
}

// A START ASKED AGAIN OF A COMPUTE STILL STARTING RUNS BEHIND IT, never beside it (#1132): two
// starts of one session's fork at once would restore it twice.
func TestAStartAskedAgainOfAComputeStillStartingRunsBehindIt(t *testing.T) {
	t.Parallel()

	compute := newStartingCompute()
	p, node := startingHarness(t, compute, 4, 0)

	var commands sync.WaitGroup
	t.Cleanup(commands.Wait)
	t.Cleanup(compute.letGo)

	first := send(t, &commands, p, node, nodeapi.CommandBrowserLaunch, aStart(strings.Repeat("a", 32)))

	waitFor(t, func() bool {
		open, _ := compute.opened()

		return open == 1
	})

	again := send(t, &commands, p, node, nodeapi.CommandBrowserLaunch, aStart(strings.Repeat("a", 32)))

	// TAKEN, AND HELD IN LINE behind the first.
	waitFor(t, func() bool { return compute.ranInLine(nodeapi.CommandBrowserLaunch) })

	compute.letGo()

	for _, answered := range []<-chan nodeapi.CommandResult{first, again} {
		if res := <-answered; !res.OK {
			t.Errorf("a start answered %+v", res)
		}
	}

	compute.mu.Lock()
	mostOfOne := compute.mostOfOne
	compute.mu.Unlock()

	if mostOfOne != 1 {
		t.Errorf("%d starts of one compute ran at once, want one", mostOfOne)
	}
}

// THE NODE'S OWN SWEEP WAITS FOR THE STARTS IN FLIGHT (#1132): it keeps the workspaces it finds and
// reconciles every guest's egress, and no restore has ever run beside those.
func TestTheNodesSweepWaitsForTheStartsInFlight(t *testing.T) {
	t.Parallel()

	compute := newStartingCompute()
	p, node := startingHarness(t, compute, 4, 20*time.Millisecond)

	var commands sync.WaitGroup
	t.Cleanup(commands.Wait)
	t.Cleanup(compute.letGo)

	answered := send(t, &commands, p, node, nodeapi.CommandBrowserLaunch, aStart(strings.Repeat("a", 32)))

	waitFor(t, func() bool {
		open, _ := compute.opened()

		return open == 1
	})

	// A SWEEP COMES DUE AND WAITS for the start: a queued turn begun and not ended while the start
	// holds the gate, which it cannot pass. One begun just before the start took the gate counts:
	// it waits behind the start all the same, and no other is queued while it does.
	waitFor(t, compute.sweepWaiting)

	compute.letGo()

	if res := <-answered; !res.OK {
		t.Errorf("the start answered %+v", res)
	}

	// AND THE SWEEP RUNS ONCE IT HAS: the loop was waiting, not stopped.
	compute.mu.Lock()
	before := compute.sweeps
	compute.mu.Unlock()

	waitFor(t, func() bool {
		compute.mu.Lock()
		defer compute.mu.Unlock()

		return compute.sweeps > before
	})

	compute.mu.Lock()
	during := compute.sweptDuring
	compute.mu.Unlock()

	if during {
		t.Error("the node's sweep ran while a session's start was in flight")
	}
}

// A START IS NOT HELD UP BY A SWEEP QUEUED BEHIND A TEARDOWN, AND THE SWEEP NEVER RUNS BESIDE IT
// (#1132): a sweep due while a destroy holds the line waits for its turn there, the start runs
// meanwhile, and when the sweep's turn comes it waits for the start.
func TestAStartIsNotHeldByASweepQueuedBehindATeardown(t *testing.T) {
	t.Parallel()

	compute := newStartingCompute()
	compute.destroyHeld = make(chan struct{})
	p, node := startingHarness(t, compute, 4, 20*time.Millisecond)

	releaseDestroy := sync.OnceFunc(func() { close(compute.destroyHeld) })

	// RELEASED BEFORE THE COMMANDS ARE WAITED FOR (cleanups run last first), so a test that
	// fails early never waits on a destroy it holds.
	var commands sync.WaitGroup
	t.Cleanup(commands.Wait)
	t.Cleanup(releaseDestroy)
	t.Cleanup(compute.letGo)

	destroyed := make(chan error, 1)
	commands.Go(func() { destroyed <- p.NewRunner().Destroy(t.Context(), 42) })

	waitFor(t, func() bool {
		compute.mu.Lock()
		defer compute.mu.Unlock()

		return compute.destroying
	})

	// A SWEEP COMES DUE AND QUEUES BEHIND THE DESTROY.
	waitFor(t, func() bool { return compute.saw("node sweep queued") })

	started := send(t, &commands, p, node, nodeapi.CommandBrowserLaunch, aStart(strings.Repeat("a", 32)))

	// OPEN WHILE THE DESTROY HOLDS THE LINE, a sweep queued behind it.
	waitFor(t, func() bool {
		open, _ := compute.opened()

		return open == 1
	})

	releaseDestroy()

	if err := <-destroyed; err != nil {
		t.Errorf("the destroy: %v", err)
	}

	// THE QUEUED SWEEP'S TURN COMES, AND IT WAITS FOR THE START.
	waitFor(t, func() bool { return compute.saw("node sweep waits") })

	compute.letGo()

	if res := <-started; !res.OK {
		t.Errorf("the start answered %+v", res)
	}

	compute.mu.Lock()
	before := compute.sweeps
	compute.mu.Unlock()

	waitFor(t, func() bool {
		compute.mu.Lock()
		defer compute.mu.Unlock()

		return compute.sweeps > before
	})

	compute.mu.Lock()
	during := compute.sweptDuring
	compute.mu.Unlock()

	if during {
		t.Error("a sweep queued behind a teardown ran beside a start")
	}
}

// THE LOOP GOES ON TAKING COMMANDS WHILE A START RUNS AND A SWEEP IS DUE (#1132): the sweep takes a
// turn in the destroys' line and waits for the start there, never holding the loop, so a job's
// launch is still taken.
func TestTheLoopTakesCommandsWhileAStartRunsAndASweepIsDue(t *testing.T) {
	t.Parallel()

	compute := newStartingCompute()
	p, node := startingHarness(t, compute, 4, 20*time.Millisecond)

	var commands sync.WaitGroup
	t.Cleanup(commands.Wait)
	t.Cleanup(compute.letGo)

	started := send(t, &commands, p, node, nodeapi.CommandBrowserLaunch, aStart(strings.Repeat("a", 32)))

	waitFor(t, func() bool {
		open, _ := compute.opened()

		return open == 1
	})

	// A SWEEP COMES DUE while the start is held, and waits for it in the destroys' line: a queued
	// turn begun and not ended while the start holds the gate.
	waitFor(t, compute.sweepWaiting)

	// WAITED FOR before the test returns, whose context ends as it does.
	launched := make(chan error, 1)
	commands.Go(func() { launched <- p.NewRunner().Launch(t.Context(), testLease(1), dispatch.Job{RequestID: 401}) })

	waitFor(t, func() bool {
		compute.mu.Lock()
		defer compute.mu.Unlock()

		return compute.launching == 1
	})

	compute.letGo()

	if res := <-started; !res.OK {
		t.Errorf("the start answered %+v", res)
	}

	if err := <-launched; err != nil {
		t.Errorf("Launch: %v", err)
	}
}

// ONE AT A TIME, AND EVERY OTHER COMMAND IN LINE BEHIND IT, where launches are: every provider but
// Firecracker.
func TestBrowserStartsRunInLineWhereLaunchesDo(t *testing.T) {
	t.Parallel()

	compute := newStartingCompute()
	p, node := startingHarness(t, compute, 1, 0)

	var commands sync.WaitGroup
	t.Cleanup(commands.Wait)
	t.Cleanup(compute.letGo)

	start := send(t, &commands, p, node, nodeapi.CommandBrowserLaunch, aStart(strings.Repeat("a", 32)))

	waitFor(t, func() bool {
		open, _ := compute.opened()

		return open == 1
	})

	found := send(t, &commands, p, node, nodeapi.CommandWorkspaceFind,
		nodeapi.WorkspaceCommand{Compute: strings.Repeat("b", 32)})

	// AN ABSENCE, held over a window: long enough for the find to have been polled and to
	// have reached the compute had the loop gone on beside the start (foundDuring).
	time.Sleep(200 * time.Millisecond)

	compute.letGo()

	for _, answered := range []<-chan nodeapi.CommandResult{start, found} {
		if res := <-answered; !res.OK {
			t.Errorf("a command answered %+v", res)
		}
	}

	compute.mu.Lock()
	foundDuring := compute.foundDuring
	compute.mu.Unlock()

	if foundDuring {
		t.Error("a command reached the compute beside a start on a node that runs one command at a time")
	}

	if compute.ranInLine(nodeapi.CommandBrowserLaunch) == false {
		t.Error("the start did not run in line on a node that runs one command at a time")
	}
}

// A START RUNS BESIDE THE LOOP AGAIN ONCE THE LAST OF ITS COMPUTE HAS ENDED (#1132): what marks
// a compute starting goes with its start, or every later start of it would wait in line.
func TestAStartOfAComputeWhoseLastStartEndedRunsBesideTheLoop(t *testing.T) {
	t.Parallel()

	compute := newStartingCompute()
	compute.letGo()
	p, node := startingHarness(t, compute, 4, 0)

	var commands sync.WaitGroup
	t.Cleanup(commands.Wait)

	for range 2 {
		if res := <-send(t, &commands, p, node, nodeapi.CommandBrowserLaunch, aStart(strings.Repeat("a", 32))); !res.OK {
			t.Fatalf("a start answered %+v", res)
		}
	}

	if compute.ranInLine(nodeapi.CommandBrowserLaunch) {
		t.Error("a start of a compute whose last start had ended ran in line")
	}
}

// STARTS ARE HELD TO THE NODE'S LAUNCH CONCURRENCY, IN A SET OF THEIR OWN (#1132): no more of them
// open at once than it, and none kept waiting for a slot job launches hold.
func TestBrowserStartsAreBoundedInASetOfTheirOwn(t *testing.T) {
	t.Parallel()

	t.Run("bounded", func(t *testing.T) {
		t.Parallel()

		compute := newStartingCompute()
		p, node := startingHarness(t, compute, 2, 0)

		var commands sync.WaitGroup
		t.Cleanup(commands.Wait)
		t.Cleanup(compute.letGo)

		var starts []<-chan nodeapi.CommandResult
		for _, c := range []string{"a", "b", "d"} {
			starts = append(starts, send(t, &commands, p, node, nodeapi.CommandBrowserLaunch, aStart(strings.Repeat(c, 32))))
		}

		// ALL THREE TAKEN, two open and one waiting for a slot.
		taken(t, p, node, 3)
		waitFor(t, func() bool {
			open, _ := compute.opened()

			return open == 2
		})

		compute.letGo()

		for _, answered := range starts {
			if res := <-answered; !res.OK {
				t.Errorf("a start answered %+v", res)
			}
		}

		if _, most := compute.opened(); most != 2 {
			t.Errorf("at most %d starts ran at once on a node of two launches, want 2", most)
		}
	})

	t.Run("beside held launches", func(t *testing.T) {
		t.Parallel()

		compute := newStartingCompute()
		compute.launchHeld = make(chan struct{})
		p, node := startingHarness(t, compute, 2, 0)

		releaseLaunches := sync.OnceFunc(func() { close(compute.launchHeld) })

		var (
			commands sync.WaitGroup
			launches sync.WaitGroup
		)

		// JOINED HOWEVER THE TEST ENDS, after what they wait on is let go (cleanups run last
		// first).
		t.Cleanup(commands.Wait)
		t.Cleanup(launches.Wait)
		t.Cleanup(releaseLaunches)
		t.Cleanup(compute.letGo)

		// THE LAUNCHES ARE WAITED FOR before the test returns: its context ends as it does, and a
		// launch whose node had not yet reported would answer that instead.
		for i := range 2 {
			launches.Go(func() {
				if err := p.NewRunner().Launch(t.Context(), testLease(i), dispatch.Job{RequestID: int64(300 + i)}); err != nil {
					t.Errorf("Launch %d: %v", i, err)
				}
			})
		}

		waitFor(t, func() bool {
			compute.mu.Lock()
			defer compute.mu.Unlock()

			return compute.launching == 2
		})

		started := send(t, &commands, p, node, nodeapi.CommandBrowserLaunch, aStart(strings.Repeat("a", 32)))

		// OPEN while both launches' slots are held.
		waitFor(t, func() bool {
			open, _ := compute.opened()

			return open == 1
		})

		compute.letGo()
		releaseLaunches()

		if res := <-started; !res.OK {
			t.Errorf("the start answered %+v", res)
		}

		launches.Wait()
	})
}

// THE PLANE'S SWEEP WAITS FOR THE STARTS IN FLIGHT (#1132): it takes its turn in the destroys'
// line behind them, never beside one.
func TestThePlanesSweepWaitsForTheStartsInFlight(t *testing.T) {
	t.Parallel()

	compute := newStartingCompute()
	p, node := startingHarness(t, compute, 4, 0)

	var commands sync.WaitGroup
	t.Cleanup(commands.Wait)
	t.Cleanup(compute.letGo)

	started := send(t, &commands, p, node, nodeapi.CommandBrowserLaunch, aStart(strings.Repeat("a", 32)))

	waitFor(t, func() bool {
		open, _ := compute.opened()

		return open == 1
	})

	swept := make(chan error, 1)
	commands.Go(func() { swept <- p.NewRunner().Sweep(t.Context()) })

	// TAKEN, beside the start, and waiting for it in the destroys' line.
	taken(t, p, node, 2)
	waitFor(t, func() bool { return compute.saw("plane's " + string(nodeapi.CommandSweep) + " waits") })

	if compute.ranInLine(nodeapi.CommandSweep) {
		t.Error("the plane's sweep took its turn while a start was in flight")
	}

	compute.letGo()

	if res := <-started; !res.OK {
		t.Errorf("the start answered %+v", res)
	}

	if err := <-swept; err != nil {
		t.Errorf("the plane's sweep: %v", err)
	}

	compute.mu.Lock()
	during := compute.sweptDuring
	compute.mu.Unlock()

	if during || !compute.ranInLine(nodeapi.CommandSweep) {
		t.Errorf("the plane's sweep ran beside the start %t, or never took its turn", during)
	}
}
