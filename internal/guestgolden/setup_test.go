package guestgolden

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/guestclone"
	"github.com/billet-dev/billet/internal/guestsetup"
)

// setupGuest is a workspace's guest as its setup sees it: its clone's commit, its
// repository's declaration, and every step it was asked, in order.
type setupGuest struct {
	events      []string
	commit      string
	cloneErr    error
	declaration []byte
	declErr     error
	docker      *fakeDocker
	probe       bool
	warmErr     error
	startErr    error
	written     []guestsetup.Record
}

func aSetupGuest(declaration string) *setupGuest {
	g := &setupGuest{commit: aCommit, declaration: []byte(declaration), probe: true}
	g.docker = &fakeDocker{events: &g.events, services: []string{"api", "db", "migrate"},
		made: []Container{
			{ID: id(1), Project: "app", Service: "db", State: "running", Health: "healthy", Mounts: []Mount{plain}},
			{ID: id(2), Project: "app", Service: "api", State: "running"},
			{ID: id(3), Project: "app", Service: "migrate", State: "exited"},
		}}

	return g
}

func (g *setupGuest) steps() SetupSteps {
	return SetupSteps{
		Cloned: func() (string, error) { return g.commit, g.cloneErr },
		Declaration: func(_ context.Context, commit string) ([]byte, error) {
			g.events = append(g.events, "declaration at "+commit)

			return g.declaration, g.declErr
		},
		Docker: func(compose goldenspec.Compose, checkout string) Docker {
			g.events = append(g.events, "docker "+compose.Project+" in "+checkout)

			return g.docker
		},
		Probe: func(context.Context, goldenspec.Health) bool { return g.probe },
		WarmUp: func(_ context.Context, argv []string, checkout string) error {
			g.events = append(g.events, "warm-up "+strings.Join(argv, " ")+" in "+checkout)

			return g.warmErr
		},
		Start: func(_ context.Context, argv []string, checkout string) error {
			g.events = append(g.events, "start "+strings.Join(argv, " ")+" in "+checkout)

			return g.startErr
		},
		Write: func(r guestsetup.Record) error { g.written = append(g.written, r); return nil },
		Poll:  time.Millisecond,
	}
}

// A REPOSITORY'S SETUP RUNS WHAT ITS DECLARATION SAYS, IN ORDER (#1588): the declaration read
// at the cloned commit, its stack brought up and healthy, its warm-up run and its start
// started, each in the checkout; running recorded once the declaration reads, and ran at the
// end. Nothing of a golden's build happens: no service is removed, nothing emptied, no stack
// recorded.
func TestASetupRunsWhatItsRepositoryDeclares(t *testing.T) {
	t.Parallel()

	g := aSetupGuest(stackDeclaration)

	rec := Setup(t.Context(), theCheckout, g.steps())
	if rec.State != guestsetup.StateRan || rec.Commit != aCommit {
		t.Fatalf("the setup is %+v, want ran at the clone's commit", rec)
	}

	want := []string{"declaration at " + aCommit, "docker app in " + theCheckout, "start", "up",
		"warm-up make seed in " + theCheckout}
	if !slices.Equal(g.events[:len(want)], want) {
		t.Errorf("the setup's steps were %q, want them to begin %q", g.events, want)
	}

	for _, e := range g.events {
		if strings.HasPrefix(e, "remove ") || strings.HasPrefix(e, "empty ") || e == "record" {
			t.Errorf("the setup did what only a golden's build does: %q", e)
		}
	}

	if len(g.written) != 2 || g.written[0].State != guestsetup.StateRunning || g.written[1] != rec {
		t.Errorf("recorded %+v, want running and then the outcome", g.written)
	}
}

// A DECLARATION OF COMMANDS ALONE starts no dockerd: its warm-up, then its start.
func TestASetupOfCommandsAloneStartsNoStack(t *testing.T) {
	t.Parallel()

	g := aSetupGuest(commandsDeclaration)

	if rec := Setup(t.Context(), theCheckout, g.steps()); rec.State != guestsetup.StateRan {
		t.Fatalf("the setup is %+v, want ran", rec)
	}

	want := []string{"declaration at " + aCommit, "warm-up npm ci in " + theCheckout,
		"start npm run dev in " + theCheckout}
	if !slices.Equal(g.events, want) {
		t.Errorf("the setup's steps were %q, want %q", g.events, want)
	}
}

// WHAT CANNOT BE SET UP IS SAID, BY ITS REASON AND ITS STEP, AND STOPS NOTHING ELSE: a commit
// with no declaration is none declared; a clone that holds no commit, a declaration that
// cannot be read or that the rules refuse, a stack that does not start or never becomes
// healthy, a warm-up that fails or outruns its bound, and a start that does not start.
func TestWhatCannotBeSetUpIsSaid(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		change func(*setupGuest)
		decl   string
		state  guestsetup.State
		reason guestsetup.Reason
		step   string
	}{
		{name: "no declaration", decl: stackDeclaration, change: func(g *setupGuest) { g.declErr = guestclone.ErrNoFile },
			state: guestsetup.StateNoneDeclared},
		{name: "no clone", decl: stackDeclaration, change: func(g *setupGuest) { g.cloneErr = errors.New("refused") },
			state: guestsetup.StateFailed, reason: guestsetup.ReasonCheckoutUnread},
		{name: "a commit cut short", decl: stackDeclaration, change: func(g *setupGuest) { g.commit = "0123" },
			state: guestsetup.StateFailed, reason: guestsetup.ReasonCheckoutUnread},
		{name: "an unread declaration", decl: stackDeclaration,
			change: func(g *setupGuest) { g.declErr = errors.New("git said no") },
			state:  guestsetup.StateFailed, reason: guestsetup.ReasonCheckoutUnread},
		{name: "a refused declaration", decl: "version: 2\n",
			state: guestsetup.StateFailed, reason: guestsetup.ReasonDeclarationRefused},
		{name: "a dockerd that does not start", decl: stackDeclaration,
			change: func(g *setupGuest) { g.docker.startErr = errors.New("no dockerd") },
			state:  guestsetup.StateFailed, reason: guestsetup.ReasonStackFailed},
		{name: "a stack that does not come up", decl: stackDeclaration,
			change: func(g *setupGuest) { g.docker.upErr = errors.New("pull refused") },
			state:  guestsetup.StateFailed, reason: guestsetup.ReasonStackFailed},
		{name: "a one-shot that failed", decl: stackDeclaration, change: func(g *setupGuest) {
			g.docker.made[2].ExitCode = 1
		}, state: guestsetup.StateFailed, reason: guestsetup.ReasonStackUnhealthy, step: "migrate"},
		{name: "a failed warm-up", decl: stackDeclaration, change: func(g *setupGuest) { g.warmErr = errors.New("1") },
			state: guestsetup.StateFailed, reason: guestsetup.ReasonWarmUpFailed, step: "warm_up"},
		{name: "a start that did not start", decl: commandsDeclaration,
			change: func(g *setupGuest) { g.startErr = errors.New("no such file") },
			state:  guestsetup.StateFailed, reason: guestsetup.ReasonStartFailed, step: "start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			g := aSetupGuest(tc.decl)
			if tc.change != nil {
				tc.change(g)
			}

			rec := Setup(t.Context(), theCheckout, g.steps())
			if rec.State != tc.state || rec.Reason != tc.reason || rec.Step != tc.step {
				t.Fatalf("the setup is %+v, want %s %s %q", rec, tc.state, tc.reason, tc.step)
			}

			if err := rec.Check(); err != nil {
				t.Fatalf("its record is one no guest of billet's writes: %v", err)
			}

			if last := g.written[len(g.written)-1]; last != rec {
				t.Fatalf("the record written last is %+v, not the outcome %+v", last, rec)
			}
		})
	}
}

// A WARM-UP PAST ITS BOUND IS TIMED OUT, AT ITS STEP: the build's bound is derived from the
// setup's own context, which ends first here.
func TestAWarmUpPastItsBoundTimesOut(t *testing.T) {
	t.Parallel()

	g := aSetupGuest(commandsDeclaration)
	steps := g.steps()
	steps.WarmUp = func(ctx context.Context, _ []string, _ string) error { <-ctx.Done(); return ctx.Err() }

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	rec := Setup(ctx, theCheckout, steps)
	if rec.State != guestsetup.StateFailed || rec.Reason != guestsetup.ReasonTimedOut || rec.Step != "warm_up" {
		t.Fatalf("the setup is %+v, want timed out at its warm-up", rec)
	}
}

// EACH STEP IS BOUNDED BY WHAT THE DECLARATION SAYS: the warm-up by build.timeout and the start
// by start.timeout, each its own, read from the deadline the step is handed; and a start past
// its bound is timed out at its step.
func TestEachStepIsBoundedByItsDeclaredTimeout(t *testing.T) {
	t.Parallel()

	// TWO BOUNDS APART, so a step handed the other's is told from one handed its own.
	const declaration = "version: 1\nbuild:\n  warm_up: [npm, ci]\n  timeout: 30m\n" +
		"start:\n  argv: [npm, run, dev]\n  timeout: 5m\n"

	spec, err := goldenspec.Parse([]byte(declaration))
	if err != nil {
		t.Fatal(err)
	}

	if spec.Build.Timeout != 30*time.Minute || spec.Start.Timeout != 5*time.Minute {
		t.Fatalf("the declaration's bounds are %s and %s", spec.Build.Timeout, spec.Start.Timeout)
	}

	g := aSetupGuest(declaration)
	steps := g.steps()

	var warmLeft, startLeft time.Duration

	steps.WarmUp = func(ctx context.Context, _ []string, _ string) error {
		deadline, _ := ctx.Deadline()
		warmLeft = time.Until(deadline)

		return nil
	}
	steps.Start = func(ctx context.Context, _ []string, _ string) error {
		deadline, _ := ctx.Deadline()
		startLeft = time.Until(deadline)

		return nil
	}

	if rec := Setup(t.Context(), theCheckout, steps); rec.State != guestsetup.StateRan {
		t.Fatalf("the setup is %+v, want ran", rec)
	}

	within := func(left, bound time.Duration) bool { return left > bound-time.Minute && left <= bound }

	if !within(warmLeft, spec.Build.Timeout) {
		t.Errorf("the warm-up was handed %s, want build.timeout's %s", warmLeft, spec.Build.Timeout)
	}

	if !within(startLeft, spec.Start.Timeout) {
		t.Errorf("the start was handed %s, want start.timeout's %s", startLeft, spec.Start.Timeout)
	}

	// THE START PAST ITS BOUND, timed out at its step.
	steps.Start = func(ctx context.Context, _ []string, _ string) error { <-ctx.Done(); return ctx.Err() }

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	if rec := Setup(ctx, theCheckout, steps); rec.State != guestsetup.StateFailed ||
		rec.Reason != guestsetup.ReasonTimedOut || rec.Step != "start" {
		t.Fatalf("a start past its bound is %+v, want timed out at start", rec)
	}
}

// THE STACK IS BOUNDED BY build.timeout: compose's up is handed that deadline.
func TestTheStackIsBoundedByTheBuildsTimeout(t *testing.T) {
	t.Parallel()

	spec, err := goldenspec.Parse([]byte(stackDeclaration))
	if err != nil {
		t.Fatal(err)
	}

	g := aSetupGuest(stackDeclaration)
	steps := g.steps()

	var upLeft time.Duration

	steps.Docker = func(goldenspec.Compose, string) Docker { return &deadlineDocker{fakeDocker: g.docker, left: &upLeft} }

	if rec := Setup(t.Context(), theCheckout, steps); rec.State != guestsetup.StateRan {
		t.Fatalf("the setup is %+v, want ran", rec)
	}

	if upLeft <= spec.Build.Timeout-time.Minute || upLeft > spec.Build.Timeout {
		t.Errorf("compose's up was handed %s, want build.timeout's %s", upLeft, spec.Build.Timeout)
	}
}

// deadlineDocker is fakeDocker that records what is left of the deadline Up is handed.
type deadlineDocker struct {
	*fakeDocker
	left *time.Duration
}

func (d *deadlineDocker) Up(ctx context.Context) error {
	deadline, _ := ctx.Deadline()
	*d.left = time.Until(deadline)

	return d.fakeDocker.Up(ctx)
}

// A SERVICE NEVER HEALTHY WITHIN THE BOUND IS TIMED OUT, NAMED: its container's own check
// says unhealthy, which may yet pass, so only the bound ends the wait.
func TestAServiceNeverHealthyTimesOutNamed(t *testing.T) {
	t.Parallel()

	g := aSetupGuest(stackDeclaration)
	g.docker.made[0].Health = "unhealthy"

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	rec := Setup(ctx, theCheckout, g.steps())
	if rec.State != guestsetup.StateFailed || rec.Reason != guestsetup.ReasonTimedOut || rec.Step != "db" {
		t.Fatalf("the setup is %+v, want timed out at db", rec)
	}
}

// A SETUP ITS GUEST STOPPED IS NEITHER PAST ITS BOUND NOR THE REPOSITORY'S FAILURE: a
// warm-up ended by its guest's shutdown is said stopped.
func TestASetupStoppedIsNotTimedOut(t *testing.T) {
	t.Parallel()

	g := aSetupGuest(commandsDeclaration)
	steps := g.steps()
	steps.WarmUp = func(ctx context.Context, _ []string, _ string) error { <-ctx.Done(); return ctx.Err() }

	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, cancel)

	if rec := Setup(ctx, theCheckout, steps); rec.State != guestsetup.StateFailed ||
		rec.Reason != guestsetup.ReasonStopped || rec.Step != "warm_up" {
		t.Fatalf("a setup stopped in its warm-up is %+v, want stopped at warm_up", rec)
	}
}

// A DECLARED START STANDS IN FOR THE CHECKOUT SERVICES (#1588): with a stack and a start both
// declared, the checkout services compose brought up for the warm-up are stopped and removed
// after it and before the start, as a workspace restored from a golden of the same
// declaration starts it; the warm services run on.
func TestADeclaredStartReplacesTheCheckoutServices(t *testing.T) {
	t.Parallel()

	g := aSetupGuest(stackDeclaration + "start:\n  argv: [npm, run, dev]\n")

	if rec := Setup(t.Context(), theCheckout, g.steps()); rec.State != guestsetup.StateRan {
		t.Fatalf("the setup is %+v, want ran", rec)
	}

	warmed, removed, started := -1, slices.Index(g.events, "remove api,migrate"), -1

	for i, e := range g.events {
		switch {
		case strings.HasPrefix(e, "warm-up "):
			warmed = i
		case strings.HasPrefix(e, "start "):
			started = i
		}
	}

	if warmed < 0 || removed < warmed || started < removed {
		t.Fatalf("the setup did %q, want the warm-up, then the checkout services removed, then the start",
			g.events)
	}

	g.docker.mu.Lock()
	held := slices.Clone(g.docker.held)
	g.docker.mu.Unlock()

	if len(held) != 1 || held[0].Service != "db" {
		t.Fatalf("after the start dockerd holds %+v, want the warm service db alone", held)
	}
}

// A SETUP STOPPED WHILE ITS DECLARATION IS READ IS SAID STOPPED, never a checkout that could
// not be read.
func TestASetupStoppedReadingItsDeclarationIsStopped(t *testing.T) {
	t.Parallel()

	g := aSetupGuest(commandsDeclaration)
	steps := g.steps()
	steps.Declaration = func(ctx context.Context, _ string) ([]byte, error) { <-ctx.Done(); return nil, ctx.Err() }

	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, cancel)

	if rec := Setup(ctx, theCheckout, steps); rec.State != guestsetup.StateFailed ||
		rec.Reason != guestsetup.ReasonStopped {
		t.Fatalf("a setup stopped reading its declaration is %+v, want stopped", rec)
	}
}
