package guestgolden

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/goldenspec"
)

// commandsDeclaration is a declaration of commands alone (#1588).
const commandsDeclaration = `version: 1
build:
  warm_up: [npm, ci]
  timeout: 10m
start:
  argv: [npm, run, dev]
`

func aCommandsSpec(t *testing.T) goldenspec.Spec {
	t.Helper()

	spec, err := goldenspec.Parse([]byte(commandsDeclaration))
	if err != nil {
		t.Fatal(err)
	}

	return spec
}

// A BUILD OF COMMANDS ALONE STARTS NO DOCKERD AND RECORDS NO WARM STACK (#1588): the commit
// checked out, the warm-up run, the checkout emptied and the declaration recorded, in that
// order, the declaration recorded so the hold tells its barrier to carry no stack.
func TestABuildOfCommandsAloneStartsNoStack(t *testing.T) {
	t.Parallel()

	g := aStackGuest()

	if why := bringUp(t.Context(), aCommandsSpec(t), theCheckout, aCommit, g.steps()); why != "" {
		t.Fatalf("bringUp = %q, want built", why)
	}

	want := []string{"checkout " + aCommit + " in " + theCheckout, "warm-up npm ci in " + theCheckout,
		"empty " + theCheckout, "declaration"}
	if !slices.Equal(g.events, want) {
		t.Errorf("the build's steps were %q, want %q", g.events, want)
	}

	if g.record != nil {
		t.Errorf("a build of commands alone recorded a warm stack: %+v", g.record)
	}

	if g.declared == nil || !g.declared.Stackless() {
		t.Error("the declaration recorded is not the stackless one built")
	}
}

// ITS WARM-UP FAILING FAILS THE BUILD, and nothing is emptied or recorded after it.
func TestABuildOfCommandsWhoseWarmUpFailsIsNotBuilt(t *testing.T) {
	t.Parallel()

	g := aStackGuest()
	g.warmErr = errors.New("npm ci exited 1")

	if why := bringUp(t.Context(), aCommandsSpec(t), theCheckout, aCommit, g.steps()); why == "" {
		t.Fatal("a build whose warm-up failed was built")
	}

	if slices.Contains(g.events, "declaration") || slices.ContainsFunc(g.events, func(e string) bool {
		return strings.HasPrefix(e, "empty ")
	}) {
		t.Errorf("steps after a failed warm-up ran: %q", g.events)
	}
}

// A WORKSPACE OF COMMANDS ALONE STARTS ITS start.argv AND IS SAID HEALTHY ONCE IT STARTED,
// asking no dockerd; one with none to start is healthy at once; one that cannot start is
// failed, and one past its bound timed out.
func TestAWorkspaceOfCommandsAloneStartsItsCommand(t *testing.T) {
	t.Parallel()

	spec := aCommandsSpec(t)

	var ran [][]string

	steps := StartSteps{
		Docker: func(goldenspec.Compose, string) StartDocker {
			t.Error("a start of commands alone asked for dockerd")

			return nil
		},
		Run: func(_ context.Context, argv []string, _ string, watch bool) (StartUnit, error) {
			if watch {
				t.Error("a stackless start was watched; its unit is let go as it ends")
			}

			ran = append(ran, argv)

			return nil, nil
		},
	}

	if got := Start(t.Context(), spec, theCheckout, steps); got.State != StackHealthy {
		t.Errorf("started, it is %q", got.State)
	}

	if len(ran) != 1 || !slices.Equal(ran[0], []string{"npm", "run", "dev"}) {
		t.Errorf("ran %q, want start.argv once", ran)
	}

	none := spec
	none.Start.Argv = nil

	if got := Start(t.Context(), none, theCheckout, steps); got.State != StackHealthy || len(ran) != 1 {
		t.Errorf("with nothing to start it is %q, having run %d", got.State, len(ran))
	}

	steps.Run = func(context.Context, []string, string, bool) (StartUnit, error) {
		return nil, errors.New("no such file")
	}
	if got := Start(t.Context(), spec, theCheckout, steps); got.State != StackFailed {
		t.Errorf("a start that could not start is %q", got.State)
	}

	bounded := spec
	bounded.Start.Timeout = time.Millisecond
	steps.Run = func(ctx context.Context, _ []string, _ string, _ bool) (StartUnit, error) {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	if got := Start(t.Context(), bounded, theCheckout, steps); got.State != StackTimedOut {
		t.Errorf("a start past its bound is %q", got.State)
	}
}
