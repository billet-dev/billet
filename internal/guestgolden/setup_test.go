package guestgolden

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/guestsetup"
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
