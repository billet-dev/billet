package guestgolden

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/goldenspec"
)

// fakeUnit is start.argv's unit as systemd would say it: running until endAt looks have been
// asked of it, then ended as end says; or, with unreadable, never told; its output, and what
// was asked of it.
type fakeUnit struct {
	mu         sync.Mutex
	endAt      int
	end        UnitEnd
	unreadable bool
	output     []string
	looks      int
	stops      int
	released   int
	stopEnd    UnitEnd
}

func (u *fakeUnit) Ended(context.Context) (UnitEnd, bool, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.looks++

	switch {
	case u.unreadable && u.stops == 0:
		return UnitEnd{}, false, errors.New("systemd did not answer")
	case u.stops > 0:
		return u.stopEnd, true, nil
	case u.endAt > 0 && u.looks >= u.endAt:
		return u.end, true, nil
	}

	return UnitEnd{}, false, nil
}

func (u *fakeUnit) Output(context.Context) []string {
	u.mu.Lock()
	defer u.mu.Unlock()

	return slices.Clone(u.output)
}

func (u *fakeUnit) Stop(context.Context) error {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.stops++

	return nil
}

func (u *fakeUnit) Release(context.Context) {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.released++
}

// argvSteps are startSteps for a declaration whose start is start.argv, run as unit.
func argvSteps(d *startDocker, probe func() bool, unit *fakeUnit, written *[]StackStatus) StartSteps {
	steps := startSteps(d, true, written)
	steps.Probe = func(context.Context, goldenspec.Health) bool { return probe() }
	steps.Run = func(_ context.Context, _ []string, _ string, watch bool) (StartUnit, error) {
		if !watch {
			return nil, errors.New("a stack's start.argv was not watched")
		}

		return unit, nil
	}

	return steps
}

// argvSpec is the stack declaration started by start.argv, under a bound no case reaches.
func argvSpec(t *testing.T) goldenspec.Spec {
	t.Helper()

	spec := aStackSpec(t)
	spec.Start.Argv = []string{"./scripts/stack", "up"}
	spec.Start.Timeout = time.Hour

	return spec
}

// A START.ARGV THAT ENDED WITHOUT MAKING A CHECKOUT SERVICE FAILS THE STACK AT ONCE, NEVER AT THE
// BOUND (#518): what became of its unit (systemd's result, its exit, the last lines it wrote,
// bounded) is said with it, the guest's word, its unit released.
func TestAStartThatEndedWithoutItsServicesFailsAtOnce(t *testing.T) {
	t.Parallel()

	spec := argvSpec(t)

	var written []StackStatus

	d := &startDocker{containers: func() []Container {
		return []Container{{ID: id(1), Project: "app", Service: "db", State: "running", Health: "healthy"}}
	}, lookFor: 50}
	unit := &fakeUnit{endAt: 2, end: UnitEnd{Result: "exit-code", Exit: "status 1"},
		output: []string{"stack: starting", "stack: ERROR: no api/.env: the workspace secret that carries the dev " +
			"secrets was not delivered"}}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	d.cancel = cancel

	got := Start(ctx, spec, theCheckout, argvSteps(d, func() bool { return true }, unit, &written))

	if got.State != StackFailed || got.Start == nil || got.Start.Result != "exit-code" || got.Start.Exit != "status 1" ||
		!slices.Equal(got.Start.Output, unit.output) || got.Start.Stopped {
		t.Fatalf("a start that ended without its services is %+v (start %+v), want failed with its unit's end",
			got, got.Start)
	}

	if d.looks > 3 {
		t.Errorf("the stack was looked at %d times after its start ended, want it failed at the first look after", d.looks)
	}

	if unit.released != 1 || unit.stops != 0 {
		t.Errorf("the ended unit was released %d times and stopped %d, want released once, never stopped",
			unit.released, unit.stops)
	}

	if len(written) != 2 || written[0].State != StackStarting || written[1].State != StackFailed ||
		written[1].Start == nil {
		t.Errorf("the start wrote %+v, want starting, then failed with its unit's end", written)
	}
}

// A START.ARGV THAT ENDED HAVING MADE ITS SERVICES IS WAITED ON FOR THEIR HEALTH (#518): a script
// whose `compose up -d` returns before its services are healthy is the ordinary case, said
// healthy once they are, with nothing of its unit, which is released.
func TestAStartThatEndedHavingMadeItsServicesWaitsForTheirHealth(t *testing.T) {
	t.Parallel()

	var (
		written []StackStatus
		mu      sync.Mutex
		asked   int
	)

	d := &startDocker{containers: aStartedStack(0)}
	unit := &fakeUnit{endAt: 1, end: UnitEnd{Result: "success", Exit: "status 0"}, output: []string{"up"}}

	healthyLater := func() bool {
		mu.Lock()
		defer mu.Unlock()

		asked++

		return asked > 3
	}

	got := Start(t.Context(), argvSpec(t), theCheckout, argvSteps(d, healthyLater, unit, &written))

	if got.State != StackHealthy || got.Start != nil {
		t.Fatalf("a start that made its services is %+v (start %+v), want healthy with nothing of its unit",
			got, got.Start)
	}

	if unit.released != 1 {
		t.Errorf("the ended unit was released %d times, want once", unit.released)
	}
}

// A START.ARGV STILL RUNNING AT ITS BOUND IS STOPPED, AND THE STACK TIMED OUT WITH ITS OUTPUT
// (#518): what it started goes with it. A unit systemd never answers for is never taken for one
// that ended, and is stopped at the bound the same way.
func TestAStartStillRunningAtItsBoundIsStopped(t *testing.T) {
	t.Parallel()

	for name, unit := range map[string]*fakeUnit{
		"running":    {output: []string{"waiting for api"}},
		"unreadable": {unreadable: true, output: []string{"waiting for api"}},
	} {
		var written []StackStatus

		// A STOPPED UNIT IS LET GO AT ONCE, its result no longer said (measured on the guest's
		// systemd 255, 2026-12-13): Stopped is what says the start ended it.
		unit.stopEnd = UnitEnd{}

		ctx, cancel := context.WithCancel(t.Context())

		d := &startDocker{containers: func() []Container {
			return []Container{{ID: id(1), Project: "app", Service: "db", State: "running", Health: "healthy"}}
		}, lookFor: 3, cancel: cancel}

		got := Start(ctx, argvSpec(t), theCheckout, argvSteps(d, func() bool { return true }, unit, &written))

		cancel()

		if got.State != StackTimedOut || got.Start == nil || !got.Start.Stopped || got.Start.Exit != "" ||
			!slices.Equal(got.Start.Output, unit.output) {
			t.Errorf("%s: a start still running at its bound is %+v (start %+v), want timed out, stopped, with its "+
				"output", name, got, got.Start)
		}

		if unit.stops != 1 || unit.released != 1 {
			t.Errorf("%s: the unit was stopped %d times and released %d, want each once", name, unit.stops,
				unit.released)
		}
	}
}

// A START'S OUTPUT IS KEPT BOUNDED (#518): its last 20 lines, each valid UTF-8 with no control
// character but a tab and at most 512 bytes, and within 4 KiB together, the latest kept.
func TestAStartsOutputIsKeptBounded(t *testing.T) {
	t.Parallel()

	lines := make([]string, 0, 30)
	for i := range 30 {
		lines = append(lines, "line "+strings.Repeat("x", i))
	}

	if got := BoundOutput(lines); len(got) != maxStartLines || got[len(got)-1] != lines[29] || got[0] != lines[10] {
		t.Errorf("30 lines kept as %d, from %q to %q; want the last 20", len(got), got[0], got[len(got)-1])
	}

	got := BoundOutput([]string{"a\x1b[31mred\x00\tend", "bad \xff byte", strings.Repeat("é", 400)})
	if got[0] != "a�[31mred�\tend" || got[1] != "bad � byte" || len(got[2]) > maxStartLineSize {
		t.Errorf("the lines were kept as %q", got)
	}

	for _, line := range got {
		if !strings.ContainsRune(line, 'é') && strings.Contains(line, "\xc3") {
			t.Errorf("a line was cut inside a character: %q", line)
		}
	}

	big := make([]string, 20)
	for i := range big {
		big[i] = strings.Repeat(string(rune('a'+i)), 500)
	}

	kept := BoundOutput(big)

	total := 0
	for _, line := range kept {
		total += len(line)
	}

	if total > maxStartOutput || kept[len(kept)-1] != big[19] || len(kept) == len(big) {
		t.Errorf("20 lines of 500 bytes kept %d lines, %d bytes, the last %q; want the latest within 4 KiB",
			len(kept), total, kept[len(kept)-1][:1])
	}
}
