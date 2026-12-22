package firecracker

import (
	"context"
	"errors"
	"os/exec"
	"time"

	"github.com/billet-dev/billet/internal/deadline"
	"github.com/billet-dev/billet/internal/provider"
)

// CausedError is a store's failure that carries, beside why it failed, what then became of its own cleanup:
// LaunchCause is the first alone.
type CausedError interface {
	Error() string
	LaunchCause() error
}

// deviceFailed is a failure of what read or opened a root's mapped device: could-not-tell however it was said. A
// store that hangs fails the device's I/O at the mapping's own request timeout, and what met it then answers as it
// does any failure: resize2fs exits 1, and a VMM refuses the drive.
type deviceFailed struct{ err error }

func (e *deviceFailed) Error() string { return e.err.Error() }

// Unwrap is what the device's reader said.
func (e *deviceFailed) Unwrap() error { return e.err }

// buildFailure is err, a launch's failure under ctx, said as a golden build's failed launch where it was read as
// one (provider.BuildLaunchFailed, #2402), and err itself for any other launch or where it could not be told.
// Judged before the launch is unwound, whose own failures say nothing of why the launch failed.
func buildFailure(ctx context.Context, spec provider.Spec, err error) error {
	if spec.Workload != provider.WorkloadGoldenBuild || !launchAnswered(ctx, err, time.Now()) {
		return err
	}

	return &provider.BuildLaunchFailed{Err: err}
}

// launchAnswered says whether err is a launch's failure that something answered: a command that exited saying so, a
// VMM that refused what it was asked, or a root refused for good. A launch whose bound had passed at now, and one
// holding anywhere in its cause something that was cut off, are could-not-tell whatever else they hold.
func launchAnswered(ctx context.Context, err error, now time.Time) bool {
	if err == nil || deadline.Passed(ctx, now) != nil {
		return false
	}

	answered, unread := readLaunchError(err)

	return answered && !unread
}

// readLaunchError walks err's whole tree and says whether anything in it answered, then whether anything in it could
// not be told, each cause apart from the cleanup that followed it.
func readLaunchError(err error) (bool, bool) {
	if err == nil {
		return false, false
	}

	//nolint:errorlint // each node of the tree is judged itself, and its children are walked below
	switch e := err.(type) {
	case CausedError:
		return readLaunchError(e.LaunchCause())
	case *deviceFailed:
		return false, true
	case *exec.ExitError:
		// KILLED IS NO ANSWER (its code is -1), and nor is a command that says its own request timed out: rbd
		// exits with the errno its cluster gave it.
		if code := e.ExitCode(); code < 0 || code == etimedout {
			return false, true
		}

		return true, false
	case *provider.RootRefused:
		known := e.Reason == provider.RootOverReservation || e.Reason == provider.RootStoreMismatch

		return known, !known
	}

	//nolint:errorlint // as above
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		answered, unread := false, false

		for _, child := range e.Unwrap() {
			a, u := readLaunchError(child)
			answered, unread = answered || a, unread || u
		}

		return answered, unread
	case interface{ Unwrap() error }:
		return readLaunchError(e.Unwrap())
	}

	// A LEAF, judged alone: asked of a node above, errors.Is would look into the cleanup kept apart above.
	return errors.Is(err, errVMMRefused),
		deadline.Timeout(err) || errors.Is(err, context.Canceled) || errors.Is(err, exec.ErrWaitDelay) ||
			errors.Is(err, errVMMFailed)
}

// etimedout is Linux's ETIMEDOUT, a constant since it is another number elsewhere. MEASURED 2026-12-21 on rbd 19.2.3 and
// 20.2.0 with no monitor answering: clone, info, resize, device map, ls and trash mv each exit 110, never 1.
const etimedout = 110
