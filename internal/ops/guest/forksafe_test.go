package guest

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// THIS PACKAGE'S TESTS READ AND HOLD THE SETTLE'S MARKER WITH NO CHILD PROCESS STARTED
// MEANWHILE: settleOf and holdStart are wrapped for the test binary in syscall.ForkLock,
// held for writing as every os/exec start holds it across its fork.
//
// A child copies every descriptor open when it is forked and keeps it until it execs, so a
// fork by a parallel test while the marker's lock is open would keep that flock held. The
// marker's lock waits for it within a bound of the clock it is given, and in a synctest bubble
// that bound passes in no real time at all while the bubble sleeps between polls: the
// supervisor's step then finds a settle it cannot read and judges nothing. With the lock held
// by another descriptor, TestAnAgentThatLeftAProcessRunningIsSeenToEnd's timeline reloaded
// nothing, its bubble having run 13.7 ms of real time (main's CI failed it, 2026-12-05).
//
// HELD FOR THE CALL ALONE, while the lock's descriptor is open, never a bubble's life: held for
// each bubble's life, as long as its records' fsyncs took, it held back the start of
// TestACommandTheStackRunsEndsAtItsBound past its 300 ms in race runs of the package on the
// shared Linux host, where main's did not.
//
// UNDER THE FORK LOCK ITSELF, held for writing in billetlint forksafe's plain shape (a top-level
// Lock and its deferred Unlock): no fork starts while it is held, and no other wrapped call
// either, so none ever polls a flock another wrapped call holds.
func init() {
	settle, hold := settleOf, holdStart

	settleOf = func(path string, now time.Time) (bool, bool, error) {
		syscall.ForkLock.Lock()
		defer syscall.ForkLock.Unlock()

		return settle(path, now)
	}

	holdStart = func(path string, now func() time.Time, owe bool) (time.Time, bool, error) {
		syscall.ForkLock.Lock()
		defer syscall.ForkLock.Unlock()

		return hold(path, now, owe)
	}
}

// THE TEST BINARY'S READS AND HOLDS OF THE MARKER WAIT FOR A FORK UNDER WAY: with the fork lock
// held, as a start holds it across its fork, a call begun meanwhile opens nothing of the
// marker's (its lock file is not even made) and returns only once it is let go.
//
// NOT PARALLEL: the fork lock it holds holds back every start of the binary.
func TestTheMarkerIsReadWithNoForkUnderWay(t *testing.T) {
	waitsForAFork(t, "settleOf", func(marker string) error {
		_, _, err := settleOf(marker, time.Now())

		return err
	})

	waitsForAFork(t, "holdStart", func(marker string) error {
		_, _, err := holdStart(marker, time.Now, false)

		return err
	})
}

// THE PROBE OF THE AGENT'S START LOCK WAITS FOR A FORK UNDER WAY, in production as in tests:
// with the fork lock held, as a start holds it across its fork, a probe begun meanwhile opens
// nothing of the lock's and answers only once it is let go, so no child keeps the probe's lock
// held and a settle never takes a start under way that is none (main's CI failed
// TestASettleReadsTheEndOfTheAttemptThatRuns so, 2026-12-06).
//
// NOT PARALLEL: the fork lock it holds holds back every start of the binary.
func TestTheStartLockIsProbedWithNoForkUnderWay(t *testing.T) {
	waitsForAFork(t, "agentStarting", func(attempt string) error {
		starting, err := agentStarting(attempt)
		if err == nil && starting {
			return errors.New("a probe with nobody holding the lock answered a start under way")
		}

		return err
	})
}

// TWO PROBES OF THE START LOCK NEVER ANSWER EACH OTHER A START UNDER WAY: a probe's own lock, held
// as an owner's start and a settle in one checkout service may hold it at once, is no start; a
// start's lock is one.
func TestProbesOfTheStartLockNeverAnswerEachOtherAStart(t *testing.T) {
	t.Parallel()

	attempt := filepath.Join(t.TempDir(), "agent-attempt")

	probe, err := os.OpenFile(attempt+".lock", os.O_CREATE|os.O_RDWR|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	if starting, err := agentStarting(attempt); err != nil || starting {
		t.Errorf("beside another probe's lock: starting %t (%v), want none", starting, err)
	}

	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}

	unlock, err := lockAgentStart(t.Context(), attempt)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	if starting, err := agentStarting(attempt); err != nil || !starting {
		t.Errorf("beside a start's lock: starting %t (%v), want a start under way", starting, err)
	}
}

// waitsForAFork holds the fork lock while call runs on a fresh marker, and fails t unless
// call neither returned nor opened the marker's lock until it was let go, nor failed after.
func waitsForAFork(t *testing.T, name string, call func(marker string) error) {
	t.Helper()

	marker := filepath.Join(t.TempDir(), "agent-settled")
	done := make(chan error, 1)

	var early error

	returned := false

	syscall.ForkLock.Lock()

	go func() { done <- call(marker) }()

	select {
	case early = <-done:
		returned = true
	case <-time.After(200 * time.Millisecond):
	}

	// NOTHING OPENED MEANWHILE: the marker's lock is made by its first open.
	_, statErr := os.Stat(marker + ".lock")

	syscall.ForkLock.Unlock()

	if returned {
		t.Fatalf("%s returned while a fork was under way (%v)", name, early)
	}

	if !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("%s opened the marker's lock while a fork was under way (%v)", name, statErr)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s failed once no fork was under way: %v", name, err)
		}
	case <-time.After(time.Minute):
		t.Fatalf("%s never returned once no fork was under way", name)
	}
}

var (
	// markerCallsRe is any reference to a guestcheckout function that takes the marker's lock,
	// by whatever name guestcheckout is imported as, called or taken as a value.
	markerCallsRe = regexp.MustCompile(`\.(SettleOf|HoldStart|MarkStartOwed)\b`)
	// seamDefinitions are the seam's own two lines, the only references allowed.
	seamDefinitions = regexp.MustCompile(`(?m)^\t(settleOf\s+= guestcheckout\.SettleOf|holdStart\s+= guestcheckout\.HoldStart)$`)
)

// EVERY HOLD OF THE MARKER OF THIS PACKAGE'S IS THE SEAM'S: a reference to a guestcheckout
// function that takes the marker's lock anywhere else would be called with forks under way in
// its tests. checkout serve's guestcheckout.SystemdAgent takes it within guestcheckout, which
// TestTheCheckoutsAgentNamesWhatItEnds runs on a marker of its own that nothing else locks, so a
// child's copy of its descriptor holds nobody back.
func TestEveryHoldOfTheMarkerIsTheSeams(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("this package's files were not found (%v)", err)
	}

	defined := 0

	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}

		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}

		defined += len(seamDefinitions.FindAll(raw, -1))

		for line := range strings.Lines(seamDefinitions.ReplaceAllString(string(raw), "")) {
			// A COMMENT NAMES THEM, and calls nothing.
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}

			if m := markerCallsRe.FindString(line); m != "" {
				t.Errorf("%s takes the settle's marker through %s, not this package's seam: %s", name,
					strings.TrimPrefix(m, "."), strings.TrimSpace(line))
			}
		}
	}

	// THE SEAM IS THERE, so a renamed one is not a guard that passes empty.
	if defined != 2 {
		t.Errorf("the package defines %d of the seam's 2 lines (settleOf, holdStart)", defined)
	}
}

// forkSafeWriteFile writes an executable a test is about to run.
//
// UNDER syscall.ForkLock, which every os/exec start holds while it creates its
// child: a fork by another parallel test while this file is open for writing
// inherits the descriptor, and exec of the file then fails with ETXTBSY ("text
// file busy") until that child execs (Go issue 22315). A shell that meets it on a
// shebang interpreter reports exit 126 and fails the test for nothing.
func forkSafeWriteFile(name string, data []byte, perm os.FileMode) error {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	return os.WriteFile(name, data, perm)
}
