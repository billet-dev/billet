package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/provider"
)

// exited is what a command that ran script answered, as a runner here and the store's wrap it.
func exited(t *testing.T, script string) error {
	t.Helper()

	err := exec.CommandContext(t.Context(), "/bin/sh", "-c", script).Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit == nil {
		t.Fatalf("sh -c %q answered %v, want an exit error", script, err)
	}

	return fmt.Errorf("rbd: %w: what it said", err)
}

// cleanupFailed is a store's failure whose own cleanup failed too, as ceph's cloneFailed is.
type cleanupFailed struct{ cause, cleanup error }

func (e cleanupFailed) Error() string      { return e.cause.Error() + " (and " + e.cleanup.Error() + ")" }
func (e cleanupFailed) Unwrap() []error    { return []error{e.cause, e.cleanup} }
func (e cleanupFailed) LaunchCause() error { return e.cause }

// ONLY A FAILURE SOMETHING ANSWERED IS READ AS ONE (#2402): a command that exited, a VMM that refused, a root refused
// for good. Each kind that was cut off is could-not-tell alone and beside an answer, and what a store's own cleanup
// met says nothing either way.
func TestOnlyAnAnsweredLaunchFailureIsReadAsOne(t *testing.T) {
	t.Parallel()

	answer := exited(t, "exit 22")

	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"a command that exited":         {answer, true},
		"a VMM's refusal":               {fmt.Errorf("PUT /drives: %w: 400", errVMMRefused), true},
		"a root past its reservation":   {&provider.RootRefused{Reason: provider.RootOverReservation}, true},
		"a root in another store":       {&provider.RootRefused{Reason: provider.RootStoreMismatch}, true},
		"an answer whose cleanup hung":  {cleanupFailed{answer, context.DeadlineExceeded}, true},
		"a hang whose cleanup answered": {cleanupFailed{context.DeadlineExceeded, answer}, false},
		"nothing billet can name":       {errors.New("the api socket never answered"), false},
		"nothing at all":                {nil, false},
	} {
		if got := launchAnswered(t.Context(), tc.err, time.Now()); got != tc.want {
			t.Errorf("%s: read as a failure %t, want %t", name, got, tc.want)
		}
	}

	for name, unread := range map[string]error{
		"a deadline":                  context.DeadlineExceeded,
		"a socket's deadline":         os.ErrDeadlineExceeded,
		"a cancellation":              context.Canceled,
		"a killed command":            exited(t, "kill -9 $$"),
		"a command that timed out":    exited(t, "exit 110"),
		"a command never drained":     exec.ErrWaitDelay,
		"a root not measured":         &provider.RootRefused{Reason: provider.RootUnmeasured},
		"a VMM that failed part way":  errVMMFailed,
		"a root's device":             &deviceFailed{answer},
		"a root refused for a reason": &provider.RootRefused{Reason: "a reason of a later billet"},
	} {
		for how, err := range map[string]error{
			"alone":                    unread,
			"wrapped":                  fmt.Errorf("clone: %w", unread),
			"joined after an answer":   errors.Join(answer, unread),
			"wrapped beside an answer": fmt.Errorf("%w, and %w", unread, answer),
		} {
			if launchAnswered(t.Context(), err, time.Now()) {
				t.Errorf("%s, %s: read as a failure, want could-not-tell", name, how)
			}
		}
	}

	// A LAUNCH WHOSE BOUND HAD PASSED, whatever answered, and though its context was not told yet.
	bounded, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()

	if launchAnswered(bounded, answer, time.Now().Add(2*time.Hour)) {
		t.Error("an answer past the launch's bound was read as a failure")
	}

	if !launchAnswered(bounded, answer, time.Now()) {
		t.Error("an answer within the launch's bound was not read as a failure")
	}
}

// A GOLDEN BUILD'S LAUNCH SAYS ITS FAILURE WAS READ, THOUGH ITS UNWIND WAS THEN CUT OFF, AND NO OTHER LAUNCH SAYS SO
// (#2402): at the clone, before one, and at the VMM; a clone that was cut off itself is not.
func TestABuildsLaunchSaysItsFailureWasReadWhateverItsUnwindMet(t *testing.T) {
	t.Parallel()

	answer := exited(t, "exit 22")

	for name, tc := range map[string]struct {
		stage func(t *testing.T, h *harness, spec *provider.Spec)
		want  bool
	}{
		"its clone answered": {func(_ *testing.T, h *harness, _ *provider.Spec) { h.disk.cloneErr = answer }, true},
		"its clone cut off": {func(t *testing.T, h *harness, _ *provider.Spec) {
			t.Helper()

			h.disk.cloneErr = fmt.Errorf("rbd did not answer: %w", context.DeadlineExceeded)
		}, false},
		"its root refused before a clone": {func(t *testing.T, h *harness, spec *provider.Spec) {
			t.Helper()

			h.disk.generationBytes = map[string]int64{"ubuntu-2404-x64@g1": 30 << 30}
			spec.RootHeld, spec.RootReserved, spec.ExpectedStore = true, 20<<30, "ceph:fake/billet-cache"
		}, true},
		"its VMM refused": {func(t *testing.T, h *harness, _ *provider.Spec) {
			t.Helper()

			h.onJailer = func(id string) { h.serveVMM(t, id).refuse["/machine-config"] = "no such machine" }
		}, true},
		"its root's filesystem could not be grown": {func(_ *testing.T, h *harness, _ *provider.Spec) {
			h.refuse = func(bin string, _ []string) error {
				if bin == resize2fsBinary {
					return answer
				}

				return nil
			}
		}, false},
		"its VMM could not open its root": {func(t *testing.T, h *harness, _ *provider.Spec) {
			t.Helper()

			h.onJailer = func(id string) { h.serveVMM(t, id).refuse["/drives/rootfs"] = "os error 110" }
		}, false},
		"its Chrome's digest answered": {func(_ *testing.T, h *harness, spec *provider.Spec) {
			*spec = aBrowserGoldenBuild()
			h.disk.chromeErr = answer
		}, true},
		"a job's clone answered": {func(t *testing.T, h *harness, spec *provider.Spec) {
			t.Helper()

			h.disk.cloneErr = answer
			*spec = aSpec()
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.disk.discardErr = fmt.Errorf("the discard: %w", context.DeadlineExceeded)

			spec := aGoldenBuild()
			tc.stage(t, h, &spec)

			_, err := h.p.Launch(t.Context(), spec)
			if err == nil {
				t.Fatal("the launch succeeded, want it failed")
			}

			// EACH PAST ITS CLONE MET A DISCARD THAT WAS CUT OFF, or this proves nothing of the order.
			if name != "its root refused before a clone" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Launch = %v, want its unwind cut off too", err)
			}

			failed, ok := errors.AsType[*provider.BuildLaunchFailed](err)
			if ok != tc.want {
				t.Fatalf("Launch = %v, its failure read %t, want %t", err, ok, tc.want)
			}

			// WHAT IS REMEMBERED IS WHY IT FAILED, never what its cleanup met.
			if ok && errors.Is(failed, context.DeadlineExceeded) {
				t.Errorf("the failure read is %v, want it without its unwind's", failed)
			}
		})
	}
}
