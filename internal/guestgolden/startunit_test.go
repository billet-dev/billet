package guestgolden

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/gueststack"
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
	// stopErr is what a stop answers: a unit that could not be proved stopped.
	stopErr error
}

func (u *fakeUnit) Ended(context.Context) (UnitEnd, bool, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.looks++

	switch {
	case u.unreadable && (u.stops == 0 || u.stopErr != nil):
		return UnitEnd{}, false, errors.New("systemd did not answer")
	case u.stops > 0 && u.stopErr == nil:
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

func (u *fakeUnit) Stop(context.Context) (UnitEnd, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.stops++

	if u.stopErr != nil {
		return UnitEnd{}, u.stopErr
	}

	return u.stopEnd, nil
}

// looked is how many times the unit was asked whether it ended.
func (u *fakeUnit) looked() int {
	u.mu.Lock()
	defer u.mu.Unlock()

	return u.looks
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

		if got.Began == "" || written[0].Began != got.Began {
			t.Errorf("%s: the records began %q and %q, want the start's beginning on each", name, written[0].Began,
				got.Began)
		}
	}
}

// A STOP THAT CANNOT BE PROVED IS SAID SO, NEVER AS A STOP OR AS NONE (#518): its unit is not
// released, since it may still run; and a unit that ended by itself before the bound is said as it
// ended, never stopped.
func TestAStopAtTheBoundIsSaidAsItWas(t *testing.T) {
	t.Parallel()

	// A START THAT MADE NO CHECKOUT SERVICE IS STOPPED AT THE BOUND.
	dbAlone := func() []Container {
		return []Container{{ID: id(1), Project: "app", Service: "db", State: "running", Health: "healthy"}}
	}

	for name, c := range map[string]struct {
		unit            *fakeUnit
		containers      func() []Container
		stopped, unprov bool
		stops, released int
		result          string
	}{
		"unproved": {unit: &fakeUnit{stopErr: errors.New("still active")}, containers: dbAlone, unprov: true,
			stops: 1},
		// ITS END FIRST SEEN BY THE LOOK BEFORE THE STOP: the loop's three looks and the fourth, which
		// the bound cancels, all saw it running.
		"ended by itself": {unit: &fakeUnit{endAt: 5, end: UnitEnd{Result: "exit-code", Exit: "status 2"}},
			containers: aStartedStack(0), released: 1, result: "exit-code"},
	} {
		var written []StackStatus

		ctx, cancel := context.WithCancel(t.Context())

		d := &startDocker{containers: c.containers, lookFor: 3, cancel: cancel}

		got := Start(ctx, argvSpec(t), theCheckout, argvSteps(d, func() bool { return false }, c.unit, &written))

		cancel()

		if got.State != StackTimedOut || got.Start == nil || got.Start.Stopped != c.stopped ||
			got.Start.StopUnproved != c.unprov || got.Start.Result != c.result {
			t.Errorf("%s: the stack is %+v (start %+v)", name, got, got.Start)
		}

		if c.unit.stops != c.stops || c.unit.released != c.released {
			t.Errorf("%s: the unit was stopped %d times and released %d, want %d and %d", name, c.unit.stops,
				c.unit.released, c.stops, c.released)
		}
	}
}

// THE UNIT IS ASKED BEFORE THE STACK IS LOOKED AT (#518): a start that makes its services and then
// ends is judged on a look made after its end was seen, so it is never taken for one that ended
// having made nothing.
func TestTheUnitIsAskedBeforeTheStack(t *testing.T) {
	t.Parallel()

	var written []StackStatus

	unit := &fakeUnit{endAt: 2, end: UnitEnd{Result: "success", Exit: "status 0"}}

	// ITS SERVICES EXIST ONCE IT HAS ENDED, as a script's `compose up -d` makes them before it exits.
	d := &startDocker{containers: func() []Container {
		if unit.looked() < 2 {
			return []Container{{ID: id(1), Project: "app", Service: "db", State: "running", Health: "healthy"}}
		}

		return aStartedStack(0)()
	}}

	if got := Start(t.Context(), argvSpec(t), theCheckout, argvSteps(d, func() bool { return true }, unit, &written)); got.State != StackHealthy {
		t.Errorf("a start that made its services and ended is %+v (start %+v), want healthy", got, got.Start)
	}
}

// A CHECKOUT SERVICE THE HEALTH JUDGE NEVER WAITS FOR IS NEVER UNMADE, AND ONE IT COUNTS IS MADE
// (#518): a service declared with no check need never have a container, and a one-shot `compose run`
// made is the service's as the judge counts it; neither fails a stack whose start ended.
func TestUnmadeIsAsTheHealthJudgeCounts(t *testing.T) {
	t.Parallel()

	noCheck := argvSpec(t)
	api := noCheck.Services["api"]
	api.Health = goldenspec.Health{Kind: goldenspec.HealthNone}
	noCheck.Services["api"] = api

	ran := argvSpec(t)

	for name, c := range map[string]struct {
		spec       goldenspec.Spec
		containers func() []Container
	}{
		// MIGRATE STILL RUNNING AT THE FIRST LOOKS, so the stack is not yet healthy when the start's end
		// is seen, and api, never made, is what the rule judges.
		"a service with no check, never made": {noCheck, migrateLater()},
		"a one-shot compose run made": {ran, func() []Container {
			return []Container{
				{ID: id(1), Project: "app", Service: "db", State: "running", Health: "healthy"},
				{ID: id(2), Project: "app", Service: "migrate", State: "exited", OneOff: true},
				{ID: id(3), Project: "app", Service: "api", State: "running"},
			}
		}},
	} {
		var (
			written []StackStatus
			mu      sync.Mutex
			asked   int
		)

		unit := &fakeUnit{endAt: 1, end: UnitEnd{Result: "success", Exit: "status 0"}}
		d := &startDocker{containers: c.containers}

		healthyLater := func() bool {
			mu.Lock()
			defer mu.Unlock()

			asked++

			return asked > 2
		}

		if got := Start(t.Context(), c.spec, theCheckout, argvSteps(d, healthyLater, unit, &written)); got.State != StackHealthy {
			t.Errorf("%s: the stack is %+v (start %+v), want healthy", name, got, got.Start)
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

	got := BoundOutput([]string{"a\x1b[31mred\x00\tend\x7f\u0085", "bad \xff byte", "x" + strings.Repeat("é", 400),
		"right\u202eleft\u2066\u200bsep\u2028"})
	if got[0] != "a\uFFFD[31mred\uFFFD\tend\uFFFD\uFFFD" || got[1] != "bad \uFFFD byte" ||
		got[3] != "right\uFFFDleft\uFFFD\uFFFDsep\uFFFD" {
		t.Errorf("the lines were kept as %q", got)
	}

	// CUT ON A CHARACTER'S BOUNDARY: one ASCII byte, then two-byte characters, puts the 512th byte
	// inside one.
	if !utf8.ValidString(got[2]) || len(got[2]) > maxStartLineSize || len(got[2]) < maxStartLineSize-1 {
		t.Errorf("a long line was cut to %d bytes, valid %t", len(got[2]), utf8.ValidString(got[2]))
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

// migrateLater is db healthy, and migrate running for its first three looks and then exited 0: a
// stack not yet healthy when its start's end is first seen.
func migrateLater() func() []Container {
	var (
		mu    sync.Mutex
		looks int
	)

	return func() []Container {
		mu.Lock()
		defer mu.Unlock()

		looks++

		migrate := Container{ID: id(2), Project: "app", Service: "migrate", State: "exited"}
		if looks <= 3 {
			migrate.State = "running"
		}

		return []Container{{ID: id(1), Project: "app", Service: "db", State: "running", Health: "healthy"}, migrate}
	}
}

// A START STILL RUNNING AT ITS BOUND THAT MADE A CHECKOUT SERVICE IS LEFT RUNNING (#518): it may be
// the workspace's application (a dev server slow to pass its check, an attached compose up that
// would stop its own containers on a stop), so the stack is timed out with what it wrote so far and
// said running, never stopped or released.
func TestAStartThatMadeItsServicesIsLeftRunningAtItsBound(t *testing.T) {
	t.Parallel()

	var written []StackStatus

	unit := &fakeUnit{output: []string{"api: compiling"}}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	d := &startDocker{containers: aStartedStack(0), lookFor: 3, cancel: cancel}

	got := Start(ctx, argvSpec(t), theCheckout, argvSteps(d, func() bool { return false }, unit, &written))

	if got.State != StackTimedOut || got.Start == nil || !got.Start.Running || got.Start.Stopped ||
		got.Start.StopUnproved || !slices.Equal(got.Start.Output, unit.output) {
		t.Errorf("a start that made its services, still running at its bound, is %+v (start %+v); want timed out, "+
			"running, with its output", got, got.Start)
	}

	if unit.stops != 0 || unit.released != 0 {
		t.Errorf("the unit was stopped %d times and released %d, want neither", unit.stops, unit.released)
	}
}

// WHAT A START WRITES IS WHAT ITS GUEST'S SERVICE READS BACK (#518): a failed start's record, its
// output among it, written through the real writer, is one gueststack reads whole; a record it
// refuses would be answered as could-not-tell.
func TestWhatAStartWritesIsReadBack(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "stack.json")

	d := &startDocker{containers: func() []Container {
		return []Container{{ID: id(1), Project: "app", Service: "db", State: "running", Health: "healthy"}}
	}, lookFor: 50}
	unit := &fakeUnit{endAt: 1, end: UnitEnd{Result: "exit-code", Exit: "status 1"},
		output: []string{"stack: ERROR: no api/.env", "a\x1b[31m <red> & \"quoted\""}}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	d.cancel = cancel

	var written []StackStatus

	steps := argvSteps(d, func() bool { return true }, unit, &written)
	steps.Write = func(s StackStatus) error { return WriteStatus(path, s) }

	got := Start(ctx, argvSpec(t), theCheckout, steps)

	back, err := gueststack.ReadStatus(path)
	if err != nil || back.State != StackFailed || back.Start == nil || back.Start.Exit != "status 1" ||
		!slices.Equal(back.Start.Output, got.Start.Output) || back.Began != got.Began {
		t.Fatalf("the record read back as %+v (start %+v), %v; want what the start said, %+v", back, back.Start, err, got)
	}
}

// A CONTAINER NAMED OUTSIDE A SERVICE'S GRAMMAR NEVER KEEPS A START'S RECORD AT STARTING (#518): a
// label compose's own names refuse is left out of the record, the rest written and read back.
func TestAStrayContainersNameIsLeftOutOfTheRecord(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "stack.json")

	d := &startDocker{containers: func() []Container {
		return []Container{{ID: id(1), Project: "app", Service: "db", State: "running", Health: "healthy"},
			{ID: id(2), Project: "app", Service: "", State: "running"},
			{ID: id(3), Project: "app", Service: "_x", State: "running"},
			{ID: id(4), Project: "app", Service: "stray", State: "running"}}
	}, lookFor: 50}
	unit := &fakeUnit{endAt: 1, end: UnitEnd{Result: "exit-code", Exit: "status "}}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	d.cancel = cancel

	var written []StackStatus

	steps := argvSteps(d, func() bool { return true }, unit, &written)
	steps.Write = func(s StackStatus) error { return WriteStatus(path, s) }

	got := Start(ctx, argvSpec(t), theCheckout, steps)

	back, err := gueststack.ReadStatus(path)
	if err != nil || back.State == StackStarting || back.State != got.State ||
		!slices.Equal(back.Undeclared, []string{"stray"}) || back.Start == nil || back.Start.Exit != "" {
		t.Fatalf("the record read back as %+v (start %+v), %v; want the start's end without what no grammar takes",
			back, back.Start, err)
	}
}
