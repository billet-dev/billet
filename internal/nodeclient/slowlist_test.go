package nodeclient_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeclient"
	"github.com/billet-dev/billet/internal/nodeplane"
)

// errGivenUp is a hanging list that the loop gave up.
var errGivenUp = errors.New("the list was given up")

// hangingList is a node one of whose lists hangs until end, or until the loop gives it up, with launches that overlap or
// do not: the first list begun once it is armed. Every other answers at once.
type hangingList struct {
	plane   *nodeplane.Plane
	compute *heldCompute
	polls   *pollCounter
	node    string
	limit   time.Duration
	end     func()
	hurry   func()
	armed   atomic.Bool
	// began closes once the list hangs.
	began chan struct{}
	// ended closes once the hanging list has returned.
	ended chan struct{}
}

// hanging is a node whose first list hangs already.
func hanging(t *testing.T, concurrency int, patience time.Duration) *hangingList {
	t.Helper()

	h := unarmed(t, concurrency, patience)
	h.armed.Store(true)
	<-h.began

	return h
}

func unarmed(t *testing.T, concurrency int, patience time.Duration) *hangingList {
	t.Helper()

	end, hurry := make(chan struct{}), make(chan struct{})
	h := &hangingList{
		compute: newHeldCompute(), began: make(chan struct{}), ended: make(chan struct{}),
		end: sync.OnceFunc(func() { close(end) }), hurry: sync.OnceFunc(func() { close(hurry) }),
	}

	var once sync.Once

	h.compute.onList = func(limit time.Duration, giveUp <-chan struct{}) error {
		first := false
		if h.armed.Load() {
			once.Do(func() { first = true })
		}

		if !first {
			return nil
		}

		h.limit = limit
		close(h.began)
		defer close(h.ended)

		select {
		case <-end:
			return nil
		case <-giveUp:
			return errGivenUp
		}
	}

	h.plane, h.compute, h.polls, h.node = heldHarnessOf(t, h.compute, 50*time.Millisecond, 0, 30*time.Second,
		func(o *nodeclient.LoopOptions) {
			o.LaunchConcurrency = concurrency
			o.Hurry = hurry
			nodeclient.SetListPatienceForTest(o, patience)
		})
	// WHATEVER FAILS, or the harness waits for this list for ever.
	t.Cleanup(h.end)

	return h
}

// stillHanging fails the test if the first list has returned.
func (h *hangingList) stillHanging(t *testing.T) {
	t.Helper()

	select {
	case <-h.ended:
		t.Fatalf("the list returned: %v", h.compute.eventsNow())
	default:
	}
}

// turns counts what the loop said of its own turns.
func (h *hangingList) turns(what string) int {
	h.compute.mu.Lock()
	defer h.compute.mu.Unlock()

	n := 0

	for _, turn := range h.compute.turns {
		if turn == what {
			n++
		}
	}

	return n
}

// holds has the node hold something until the test ends, however it ends: a drain waits for it.
func holds(t *testing.T, compute *heldCompute) {
	t.Helper()

	set := func(holding bool) {
		compute.fakeCompute.mu.Lock()
		defer compute.fakeCompute.mu.Unlock()

		compute.holding = holding
	}

	set(true)
	t.Cleanup(func() { set(false) })
}

// eachConcurrency runs test where launches overlap, as on Firecracker, and where they do not, as on Docker and Tart.
func eachConcurrency(t *testing.T, test func(t *testing.T, concurrency int)) {
	t.Helper()

	for name, n := range map[string]int{"overlapping": 4, "one at a time": 1} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, n)
		})
	}
}

// WHILE A LIST OF THE HOST HANGS THE NODE GOES ON (#2762): it polls, it starts a job and answers for it, it renews, and
// a destroy leaves the loop and waits for the list, which changes nothing beside it.
func TestANodeGoesOnWhileAListHangs(t *testing.T) {
	t.Parallel()

	eachConcurrency(t, func(t *testing.T, concurrency int) {
		t.Helper()

		h := hanging(t, concurrency, time.Hour)

		if h.limit != 10*time.Minute {
			t.Errorf("the node's own list was given %s, want ten minutes", h.limit)
		}

		if err := h.plane.NewRunner().Launch(t.Context(), testLease(1), dispatch.Job{RequestID: 91}); err != nil {
			t.Fatalf("Launch beside a hanging list: %v", err)
		}

		commands := &h.compute.commands
		destroyIn(t, commands, h.plane, 92)
		taken(t, h.plane, h.node, 1)

		// AND A START AFTER THAT DESTROY, which waits.
		if err := h.plane.NewRunner().Launch(t.Context(), testLease(2), dispatch.Job{RequestID: 93}); err != nil {
			t.Fatalf("Launch past a destroy that waits for the list: %v", err)
		}

		n := h.polls.n.Load()
		launchIn(t, commands, h.plane, 3, 94)
		waitFor(t, func() bool { return h.polls.n.Load() > n && h.compute.seen("launch-done l3") })

		h.compute.fakeCompute.mu.Lock()
		kept, ended := h.compute.keptAlive, h.compute.aliveReturned
		h.compute.fakeCompute.mu.Unlock()

		if kept != 1 || ended != 0 {
			t.Errorf("the renewals began %d times and ended %d times, want them to go on", kept, ended)
		}

		h.stillHanging(t)

		// ONE SWEEP OF ITS OWN IS QUEUED AT A TIME, however long it takes: as many as began.
		queued, began := h.turns("node sweep queued"), h.turns("node sweep waits")
		if queued != began {
			t.Errorf("%d sweeps were queued and %d began, want none queued behind one that hangs", queued, began)
		}

		if h.compute.seen("destroy-start 92") || h.compute.seen("sweep") {
			t.Fatalf("a destroy ran beside a list, or the sweep acted before it: %v", h.compute.eventsNow())
		}

		h.end()
		commands.Wait()

		if !before(h.compute.eventsNow(), "sweep", "destroy-start 92") {
			t.Errorf("events %v, want the sweep and then the destroy that waited for it", h.compute.eventsNow())
		}
	})
}

// A LAUNCH WHOSE REPORT IS LOST TAKES CUSTODY WHILE A LIST HANGS: nothing renews its lease until it has.
func TestALostReportsCustodyWaitsForNoList(t *testing.T) {
	t.Parallel()

	eachConcurrency(t, func(t *testing.T, concurrency int) {
		t.Helper()

		h := hanging(t, concurrency, time.Hour)
		h.polls.loseReports.Store(true)

		ctx, giveUp := context.WithCancel(t.Context())
		defer giveUp()

		h.compute.commands.Go(func() {
			if err := h.plane.NewRunner().Launch(ctx, testLease(1), dispatch.Job{RequestID: 91}); err == nil {
				t.Error("a launch whose report was lost was answered")
			}
		})

		waitFor(t, func() bool { return h.compute.seen("custody-done l1") })
		h.stillHanging(t)
		giveUp()
	})
}

// A LIST IS GIVEN UP FOR A DESTROY THAT HAS WAITED FOR IT TOO LONG, so a job's room is not held for as long as a list may
// take, and what follows the list is not done.
func TestAListIsGivenUpForADestroyThatWaits(t *testing.T) {
	t.Parallel()

	eachConcurrency(t, func(t *testing.T, concurrency int) {
		t.Helper()

		h := hanging(t, concurrency, 200*time.Millisecond)

		h.stillHanging(t)

		if err := h.plane.NewRunner().Destroy(t.Context(), 92); err != nil {
			t.Fatalf("Destroy behind a list that hangs: %v", err)
		}

		if !before(h.compute.eventsNow(), "list given up", "destroy-start 92") {
			t.Errorf("events %v, want the list given up and then the destroy", h.compute.eventsNow())
		}
	})
}

// A LIST THAT NOTHING WAITS FOR GOES ON past that time.
func TestASlowListNothingWaitsForGoesOn(t *testing.T) {
	t.Parallel()

	eachConcurrency(t, func(t *testing.T, concurrency int) {
		t.Helper()

		h := hanging(t, concurrency, 20*time.Millisecond)

		// EACH TURN OF THE PLANE'S IS ANSWERED ONLY ONCE THE LIST IS SLOW, so by then its time is past.
		for range 3 {
			if err := h.plane.NewRunner().Sweep(t.Context()); err == nil || !strings.Contains(err.Error(), "still lists") {
				t.Fatalf("Sweep = %v, want that the node still lists what runs there", err)
			}

			if err := h.plane.NewRunner().Tend(t.Context()); err == nil || !strings.Contains(err.Error(), "still lists") {
				t.Fatalf("Tend = %v, want that the node still lists what runs there", err)
			}
		}

		if err := h.plane.NewRunner().Launch(t.Context(), testLease(1), dispatch.Job{RequestID: 91}); err != nil {
			t.Fatalf("Launch: %v", err)
		}

		h.stillHanging(t)
		h.end()

		// AS WHAT EVERY CONTROL PLANE TAKES FOR A FAILURE, and nothing one could take for a host that runs nothing.
		answers := h.polls.resultsNow()
		if len(answers) < 6 {
			t.Fatalf("%d answers were sent, want one to each of the six turns", len(answers))
		}

		for _, res := range answers[:6] {
			if res.OK || res.Error == "" || res.BarrierID != "" || res.Instances != nil || res.Custody || res.Draining {
				t.Errorf("a turn that did not run was answered %+v, want its failure alone", res)
			}
		}

		// BEHIND EVERY TURN THAT WAS ANSWERED, none of which runs then.
		destroyIn(t, &h.compute.commands, h.plane, 92)
		h.compute.commands.Wait()

		if h.compute.ranInLine(nodeapi.CommandSweep) || h.compute.ranInLine(nodeapi.CommandTend) {
			t.Error("a turn of the plane's ran after it was answered as not run")
		}

		if h.compute.seen("list given up") {
			t.Errorf("the list was given up with nothing waiting for it: %v", h.compute.eventsNow())
		}

		// AND THE PLANE'S RUN AGAIN once it has ended.
		waitFor(t, func() bool { return h.plane.NewRunner().Sweep(t.Context()) == nil })
	})
}

// A LIST GIVES WAY TO A COMMAND THAT NEEDS THE NODE TO ITSELF, which holds the loop.
func TestAListIsGivenUpForACommandInLine(t *testing.T) {
	t.Parallel()

	eachConcurrency(t, func(t *testing.T, concurrency int) {
		t.Helper()

		h := hanging(t, concurrency, 200*time.Millisecond)

		// ONE THIS NODE'S RUNTIME DOES NOT KNOW, which it says once it has run it in line.
		<-send(t, &h.compute.commands, h.plane, h.node, nodeapi.CommandWorkspaceDestroy, nodeapi.WorkspaceCommand{})

		if !h.compute.ranInLine(nodeapi.CommandWorkspaceDestroy) || !h.compute.seen("list given up") {
			t.Errorf("events %v, want the list given up for a command in line", h.compute.eventsNow())
		}
	})
}

// WHERE LAUNCHES DO NOT OVERLAP, NOTHING BUT A LIST RUNS BESIDE ONE: what a sweep changes waits for the launch.
func TestASweepChangesNothingBesideALaunchWhereLaunchesDoNotOverlap(t *testing.T) {
	t.Parallel()

	h := hanging(t, 1, time.Hour)
	release := h.compute.holdLaunch(91)

	launchIn(t, &h.compute.commands, h.plane, 1, 91)
	waitFor(t, func() bool { return h.compute.seen("launch-start l1") })

	h.end()
	<-h.ended

	// THE LOOP GOES ROUND with the sweep's list in, and the launch still held.
	n := h.polls.n.Load()
	destroyIn(t, &h.compute.commands, h.plane, 92)
	taken(t, h.plane, h.node, 2)
	waitFor(t, func() bool { return h.polls.n.Load() > n })

	if events := h.compute.eventsNow(); slices.Contains(events, "sweep") || slices.Contains(events, "destroy-start 92") {
		t.Fatalf("something changed beside a launch: %v", events)
	}

	release()
	h.compute.commands.Wait()

	if events := h.compute.eventsNow(); !before(events, "launch-done l1", "sweep") ||
		!before(events, "sweep", "destroy-start 92") {
		t.Errorf("events %v, want the launch, the sweep and then the destroy", events)
	}
}

// WHERE LAUNCHES DO NOT OVERLAP, NO LAUNCH RUNS BESIDE A DESTROY that left the loop to wait for a list.
func TestALaunchWaitsForADestroyThatLeftTheLoop(t *testing.T) {
	t.Parallel()

	h := hanging(t, 1, time.Hour)
	release := h.compute.holdDestroy(92)

	destroyIn(t, &h.compute.commands, h.plane, 92)
	taken(t, h.plane, h.node, 1)
	h.end()
	waitFor(t, func() bool { return h.compute.seen("destroy-start 92") })

	n := h.polls.n.Load()
	launchIn(t, &h.compute.commands, h.plane, 1, 91)
	taken(t, h.plane, h.node, 2)
	waitFor(t, func() bool { return h.polls.n.Load() > n+1 })

	if h.compute.seen("launch-start l1") {
		t.Fatalf("a launch ran beside a destroy: %v", h.compute.eventsNow())
	}

	release()
	h.compute.commands.Wait()

	if events := h.compute.eventsNow(); !before(events, "destroy-done 92", "launch-start l1") {
		t.Errorf("events %v, want the destroy and then the launch", events)
	}
}

// A DESTROY THAT WAITED LONG BEHIND ANOTHER AND HAS RUN gives up no list after it.
func TestADestroyThatRanWaitsForNoList(t *testing.T) {
	t.Parallel()

	const patience = 50 * time.Millisecond

	h := unarmed(t, 4, patience)
	release := h.compute.holdDestroy(91)

	destroyIn(t, &h.compute.commands, h.plane, 91)
	waitFor(t, func() bool { return h.compute.seen("destroy-start 91") })
	destroyIn(t, &h.compute.commands, h.plane, 92)
	taken(t, h.plane, h.node, 2)
	time.Sleep(3 * patience)
	release()
	h.compute.commands.Wait()

	h.armed.Store(true)
	<-h.began

	// ANSWERED ONCE THE LIST IS SLOW, which is when it would be given up.
	if err := h.plane.NewRunner().Tend(t.Context()); err == nil || !strings.Contains(err.Error(), "still lists") {
		t.Fatalf("Tend = %v, want that the node still lists what runs there", err)
	}

	h.stillHanging(t)
}

// A BROWSER SESSION'S START WAITS FOR NO LIST LONGER THAN THAT EITHER, though no turn runs beside one (#1132).
func TestAListIsGivenUpForASessionsStart(t *testing.T) {
	t.Parallel()

	h := hanging(t, 4, 200*time.Millisecond)

	<-send(t, &h.compute.commands, h.plane, h.node, nodeapi.CommandBrowserLaunch, aStart(strings.Repeat("a", 32)))

	if h.compute.ranInLine(nodeapi.CommandBrowserLaunch) || !h.compute.seen("list given up") {
		t.Errorf("events %v, want the list given up for a start beside the loop", h.compute.eventsNow())
	}
}

// A NODE THE PLANE FORGOT REGISTERS AGAIN AT ONCE: no list holds it up.
func TestAListIsGivenUpToRegisterAgain(t *testing.T) {
	t.Parallel()

	eachConcurrency(t, func(t *testing.T, concurrency int) {
		t.Helper()

		h := hanging(t, concurrency, time.Hour)
		h.plane.ForgetForTest(h.node)

		waitFor(t, func() bool { return h.compute.seen("list given up") && len(h.plane.Nodes()) == 1 })
	})
}

// THE CONTROL PLANE'S SWEEP KEEPS THE RUNTIME'S OWN LIMIT, since its reaper waits for the answer.
func TestThePlanesSweepIsGivenNoLonger(t *testing.T) {
	t.Parallel()

	limits := make(chan time.Duration, 1)
	compute := newHeldCompute()
	compute.onList = func(limit time.Duration, _ <-chan struct{}) error {
		limits <- limit

		return nil
	}

	p, _, _, _ := heldHarnessOf(t, compute, 0, 0, 30*time.Second, func(*nodeclient.LoopOptions) {})

	if err := p.NewRunner().Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if limit := <-limits; limit != 0 {
		t.Errorf("the plane's sweep was given %s, want the runtime's own limit", limit)
	}
}

// A SWEEP WHOSE LIST CAME IN AS THE SECOND SIGNAL DID changes nothing, as nothing queued starts then.
func TestASweepChangesNothingAfterTheSecondSignal(t *testing.T) {
	t.Parallel()

	h := hanging(t, 1, time.Hour)
	release := h.compute.holdLaunch(91)

	launchIn(t, &h.compute.commands, h.plane, 1, 91)
	waitFor(t, func() bool { return h.compute.seen("launch-start l1") })

	h.end()
	<-h.ended
	h.hurry()
	release()
	h.compute.commands.Wait()
	waitFor(t, func() bool { return h.turns("node sweep ran") > 0 })

	if events := h.compute.eventsNow(); slices.Contains(events, "sweep") || slices.Contains(events, "tend") {
		t.Errorf("events %v, want nothing changed after the second signal", events)
	}
}

// A DESTROY THAT WAITED FOR A LAUNCH AS THE SECOND SIGNAL CAME does not start, where they run one at a time: its command is
// the plane's to give again.
func TestADestroyThatWaitedForALaunchDoesNotStartAfterTheSecondSignal(t *testing.T) {
	t.Parallel()

	h := hanging(t, 1, time.Hour)
	releaseLaunch := h.compute.holdLaunch(91)
	t.Cleanup(h.compute.releaseAll)

	turn, launched := make(chan struct{}), make(chan struct{})
	goOn := sync.OnceFunc(func() { close(launched) })
	t.Cleanup(goOn)

	h.compute.mu.Lock()
	h.compute.onDestroysTurn = func() {
		close(turn)
		<-launched
	}
	h.compute.mu.Unlock()

	// ITS CALLER GETS NO ANSWER, so it goes with the test.
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	h.compute.commands.Go(func() {
		if err := h.plane.NewRunner().Destroy(ctx, 92); err == nil {
			t.Error("a destroy that did not start was answered as done")
		}
	})
	taken(t, h.plane, h.node, 1)

	// A LAUNCH TAKES THE MACHINE between the destroy's turn and its start.
	h.end()
	<-turn
	launchIn(t, &h.compute.commands, h.plane, 1, 91)
	waitFor(t, func() bool { return h.compute.seen("launch-start l1") })
	goOn()
	time.Sleep(20 * time.Millisecond)

	h.compute.stop()
	h.hurry()
	releaseLaunch()
	waitFor(t, func() bool { return h.compute.seen("launch-done l1") })
	time.Sleep(50 * time.Millisecond)

	if h.compute.seen("destroy-start 92") {
		t.Errorf("events %v, want no destroy begun after the second signal", h.compute.eventsNow())
	}

	cancel()
}

// STARTS THAT WAIT FOR A LIST HOLD NO POLL, however many: a launch on Firecracker waits for the lock its list holds. And
// they give the list up as a destroy does.
func TestLaunchesThatWaitForAListHoldNoPollAndGiveItUp(t *testing.T) {
	t.Parallel()

	const patience = 500 * time.Millisecond

	h := unarmed(t, 4, patience)
	for id := int64(1); id <= 6; id++ {
		h.compute.holdLaunch(90 + id)
	}
	t.Cleanup(h.compute.releaseAll)

	h.armed.Store(true)
	<-h.began

	for id := int64(1); id <= 6; id++ {
		launchIn(t, &h.compute.commands, h.plane, int(id), 90+id)
	}

	taken(t, h.plane, h.node, 6)

	n := h.polls.n.Load()
	waitFor(t, func() bool { return h.polls.n.Load() > n+3 })

	select {
	case <-h.ended:
	case <-time.After(20 * time.Second):
		t.Fatal("the list goes on though starts have waited for it")
	}

	waitFor(t, func() bool { return h.compute.seen("list given up") })
	h.compute.releaseAll()
	h.compute.commands.Wait()
}

// WHERE LAUNCHES DO NOT OVERLAP, THE LOOP GOES ON BESIDE A LAUNCH THAT LEFT IT, though this node holds something to tend.
func TestAnIdlePollWaitsForNoLaunchThatLeftTheLoop(t *testing.T) {
	t.Parallel()

	compute := newHeldCompute()

	p, _, polls, node := heldHarnessOf(t, compute, 0, 0, 30*time.Second, func(*nodeclient.LoopOptions) {})
	releaseTends := compute.holdTends()
	releaseLaunch := compute.holdLaunch(91)
	// WHATEVER FAILS, or the harness waits for them for ever.
	t.Cleanup(compute.releaseAll)

	tended := make(chan error, 1)
	go func() { tended <- p.NewRunner().Tend(t.Context()) }()
	waitFor(t, func() bool { return compute.ranInLine(nodeapi.CommandTend) })

	launchIn(t, &compute.commands, p, 1, 91)
	taken(t, p, node, 2)
	releaseTends()

	if err := <-tended; err != nil {
		t.Fatalf("Tend: %v", err)
	}

	waitFor(t, func() bool { return compute.seen("launch-start l1") })

	// ONLY NOW: an idle tend held above would hold the loop itself.
	holds(t, compute)

	n := polls.n.Load()
	waitFor(t, func() bool { return polls.n.Load() > n+3 })
	releaseLaunch()
	compute.commands.Wait()
}

// A DRAIN'S OWN LIST GOES ON THOUGH THE PLANE ASKS IT TO TEND AND SWEEP every thirty seconds, or a slow host would never
// prove its drain.
func TestADrainsListIsNotGivenUpForThePlanesTurns(t *testing.T) {
	t.Parallel()

	h := unarmed(t, 1, 50*time.Millisecond)

	holds(t, h.compute)

	h.compute.stop()
	waitFor(t, func() bool { return h.compute.seen("tend") })
	h.armed.Store(true)
	<-h.began

	for range 3 {
		if err := h.plane.NewRunner().Tend(t.Context()); err == nil || !strings.Contains(err.Error(), "still lists") {
			t.Fatalf("Tend = %v, want that the node still lists what runs there", err)
		}
	}

	h.stillHanging(t)
}

// A HOST WHOSE LISTS ARE SLOW AND THAT ALWAYS HAS SOMETHING TO TEAR DOWN FINISHES A SWEEP: the list after two given up has
// its whole time, and what waits then waits for it.
func TestAListIsNotGivenUpAThirdTimeInARow(t *testing.T) {
	t.Parallel()

	eachConcurrency(t, func(t *testing.T, concurrency int) {
		t.Helper()

		const patience = 30 * time.Millisecond

		var given atomic.Int64

		compute, end, whole := newHeldCompute(), make(chan struct{}), make(chan struct{})
		begun := sync.OnceFunc(func() { close(whole) })
		compute.onList = func(_ time.Duration, giveUp <-chan struct{}) error {
			if given.Load() == 2 {
				begun()
			}

			select {
			case <-end:
				return nil
			case <-giveUp:
				given.Add(1)

				return errGivenUp
			}
		}

		var said syncBuffer

		p, _, _, _ := heldHarnessOf(t, compute, time.Millisecond, 0, 30*time.Second, func(o *nodeclient.LoopOptions) {
			o.LaunchConcurrency = concurrency
			o.Log = slog.New(slog.NewTextHandler(&said, nil))
			nodeclient.SetListPatienceForTest(o, patience)
		})
		finish := sync.OnceFunc(func() { close(end) })
		t.Cleanup(finish)

		// ONE JOB AFTER THE OTHER ENDS, each waiting for the list under way.
		stop := make(chan struct{})
		compute.commands.Go(func() {
			for id := int64(100); ; id++ {
				select {
				case <-stop:
					return
				default:
					if err := p.NewRunner().Destroy(t.Context(), id); err != nil {
						t.Errorf("Destroy: %v", err)
					}
				}
			}
		})

		select {
		case <-whole:
		case <-time.After(20 * time.Second):
			t.Fatal("no third list began")
		}

		time.Sleep(5 * patience)

		if n := given.Load(); n != 2 {
			t.Errorf("%d lists were given up, want the third to have its whole time", n)
		}

		if compute.seen("sweep") {
			t.Error("a sweep went on past a list that was given up")
		}

		if n := strings.Count(said.String(), "has its whole time"); n != 1 {
			t.Errorf("that this list has its whole time was said %d times, want once", n)
		}

		if strings.Contains(said.String(), "NEW JOBS") {
			t.Error("new jobs are said to wait for a list that holds none")
		}

		close(stop)
		finish()
		waitFor(t, func() bool { return compute.seen("sweep") })
	})
}

// WHERE NO JOB STARTS WHILE THE HOST LISTS, the log says before such a list that new jobs wait for it, and the next slow
// ones are given up again; elsewhere every third in a row has its whole time.
func TestAListThatHoldsStartsHasItsWholeTimeRarely(t *testing.T) {
	t.Parallel()

	for _, holds := range []bool{true, false} {
		t.Run(fmt.Sprintf("holds starts %t", holds), func(t *testing.T) {
			t.Parallel()
			listsWithTheirWholeTime(t, holds)
		})
	}
}

func listsWithTheirWholeTime(t *testing.T, holds bool) {
	t.Helper()

	const patience = 30 * time.Millisecond

	var lists, given atomic.Int64

	compute := newHeldCompute()
	compute.listHoldsStarts = holds

	end := make(chan struct{})
	compute.onList = func(_ time.Duration, giveUp <-chan struct{}) error {
		// A WHOLE ONE ENDS BY ITSELF.
		if n := lists.Add(1); n == 3 || !holds && n%3 == 0 {
			time.Sleep(5 * patience)

			return nil
		}

		select {
		case <-end:
			return nil
		case <-giveUp:
			given.Add(1)

			return errGivenUp
		}
	}

	var said syncBuffer

	p, _, _, _ := heldHarnessOf(t, compute, time.Millisecond, 0, 30*time.Second, func(o *nodeclient.LoopOptions) {
		o.LaunchConcurrency = 4
		o.Log = slog.New(slog.NewTextHandler(&said, nil))
		nodeclient.SetListPatienceForTest(o, patience)
	})
	finish := sync.OnceFunc(func() { close(end) })
	t.Cleanup(finish)

	stop := make(chan struct{})
	compute.commands.Go(func() {
		for id := int64(100); ; id++ {
			select {
			case <-stop:
				return
			default:
				if err := p.NewRunner().Destroy(t.Context(), id); err != nil {
					t.Errorf("Destroy: %v", err)
				}
			}
		}
	})

	waitFor(t, func() bool { return given.Load() >= 6 })

	whole, jobs := strings.Count(said.String(), "has its whole time"), strings.Count(said.String(), "NEW JOBS ON THIS HOST")
	if holds && (whole != 1 || jobs != 1) || !holds && (whole < 2 || jobs != 0) {
		t.Errorf("%d lists were said to have their whole time and %d to hold new jobs", whole, jobs)
	}

	close(stop)
	finish()
	compute.commands.Wait()
}

// syncBuffer is a log that is read while it is written.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}
