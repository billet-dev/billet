package nodeclient_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeclient"
	"github.com/junioryono/billet/internal/nodeplane"
)

// startingCompute holds every browser session's start open until release is closed,
// counting the starts open at once, the most of one compute's, and whether a destroy or a
// sweep reached the compute while any was.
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
	sweptDuring     bool
}

func newStartingCompute() *startingCompute {
	s := &startingCompute{fakeCompute: &fakeCompute{}, release: make(chan struct{}), inflight: map[string]int{}}
	s.onSweep = func(context.Context) error {
		s.mu.Lock()
		defer s.mu.Unlock()

		if s.open > 0 {
			s.sweptDuring = true
		}

		return nil
	}

	return s
}

func (s *startingCompute) letGo() { s.once.Do(func() { close(s.release) }) }

func (s *startingCompute) WorkspaceCommand(_ context.Context, kind nodeapi.CommandKind, cmd nodeapi.WorkspaceCommand,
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

		<-s.release

		s.mu.Lock()
		s.inflight[cmd.Compute]--
		s.open--
		s.mu.Unlock()
	case nodeapi.CommandWorkspaceDestroy:
		s.mu.Lock()
		if s.open > 0 {
			s.destroyedDuring = true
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

// aStart is a browser session's start of compute.
func aStart(compute string) nodeapi.WorkspaceCommand {
	return nodeapi.WorkspaceCommand{Compute: compute, Browser: &nodeapi.BrowserStart{
		Session: strings.Repeat("c", 32), Identity: `{"locale":"en-US"}`, Learn: true},
		Network: &nodeapi.WorkspaceNetwork{Public: true}}
}

// startingHarness runs compute on a loop with launch concurrency concurrency (and a sweep every
// sweepEvery, none if zero), and answers the plane and the node's name once it registered.
func startingHarness(t *testing.T, compute *startingCompute, concurrency int, sweepEvery time.Duration,
) (*nodeplane.Plane, string) {
	t.Helper()

	p, c := harnessWithCommandTimeout(t, 30*time.Second)
	runLoopWithOptions(t, c, compute, concurrency, func(o *nodeclient.LoopOptions) { o.SweepEvery = sweepEvery })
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
// compute still starting, reaches the compute only once they have.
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

	// A DESTROY THAT IS ANSWERED WHILE THE STARTS ARE HELD has overtaken them; destroyedDuring
	// below is what carries the test.
	select {
	case res := <-destroyed:
		t.Fatalf("a destroy was answered while starts were in flight: %+v", res)
	case <-time.After(100 * time.Millisecond):
	}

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

	// Long enough for the second to have reached the compute had the loop started it beside.
	time.Sleep(100 * time.Millisecond)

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

	// Long enough for several sweeps to have come due while the start is held.
	time.Sleep(200 * time.Millisecond)

	compute.letGo()

	if res := <-answered; !res.OK {
		t.Errorf("the start answered %+v", res)
	}

	// AND THE SWEEP RUNS ONCE IT HAS: the loop was waiting, not stopped.
	compute.mu.Lock()
	before := compute.swept
	compute.mu.Unlock()

	waitFor(t, func() bool {
		compute.mu.Lock()
		defer compute.mu.Unlock()

		return compute.swept > before
	})

	compute.mu.Lock()
	during := compute.sweptDuring
	compute.mu.Unlock()

	if during {
		t.Error("the node's sweep ran while a session's start was in flight")
	}
}

// ONE AT A TIME WHERE LAUNCHES ARE, which is every provider but Firecracker.
func TestBrowserStartsRunOneAtATimeWhereLaunchesDo(t *testing.T) {
	t.Parallel()

	compute := newStartingCompute()
	p, node := startingHarness(t, compute, 1, 0)

	var commands sync.WaitGroup
	t.Cleanup(commands.Wait)
	t.Cleanup(compute.letGo)

	var starts []<-chan nodeapi.CommandResult
	for _, c := range []string{"a", "b"} {
		starts = append(starts, send(t, &commands, p, node, nodeapi.CommandBrowserLaunch, aStart(strings.Repeat(c, 32))))
	}

	waitFor(t, func() bool {
		open, _ := compute.opened()

		return open == 1
	})

	// Long enough for the second to have reached the compute had the loop started it beside.
	time.Sleep(100 * time.Millisecond)

	compute.letGo()

	for _, answered := range starts {
		<-answered
	}

	if _, most := compute.opened(); most != 1 {
		t.Errorf("%d starts ran at once on a node configured for one", most)
	}
}
