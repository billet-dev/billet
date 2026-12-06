//go:build linux

package realsandbox

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// writeWrapper writes the sandbox's rbd wrapper into a directory of its own, records
// beside it, running fake in place of the host's rbd; it answers the wrapper's path
// and the records' directory.
func writeWrapper(t *testing.T, fake string) (string, string) {
	t.Helper()

	dir := t.TempDir()
	records := filepath.Join(dir, "records")

	if err := os.Mkdir(records, 0o700); err != nil {
		t.Fatal(err)
	}

	wrapper := filepath.Join(dir, "rbd")
	stub := filepath.Join(dir, "fake-rbd")

	syscall.ForkLock.Lock()
	err := errors.Join(os.WriteFile(stub, []byte(fake), 0o755),
		os.WriteFile(wrapper, []byte(rbdWrapperScript(records, stub)), 0o755))
	syscall.ForkLock.Unlock()

	if err != nil {
		t.Fatal(err)
	}

	return wrapper, records
}

// THE WRAPPER RECORDS EACH CALL BEFORE IT RUNS IT, and is otherwise the rbd it runs:
// its arguments whole, NUL-separated, even one holding a newline; the rbd's own pid
// and start time; its status, which the wrapper answers with; its standard input and
// output carried through.
func TestTheRBDWrapperRecordsEachCallAndRunsIt(t *testing.T) {
	t.Parallel()

	wrapper, records := writeWrapper(t, "#!/bin/sh\nread line\necho \"$line /dev/rbd7\"\nexit 3\n")
	args := []string{"--id", "billet", "device", "map", "-o", "a=1", "cache/billet-x", "a\nb"}

	cmd := exec.CommandContext(t.Context(), wrapper, args...)
	cmd.Stdin = strings.NewReader("in\n")

	out, err := cmd.Output()

	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exit.ExitCode() != 3 || string(out) != "in /dev/rbd7\n" {
		t.Fatalf("the wrapper answered %q, %v; want the rbd's own output and status 3", out, err)
	}

	calls, problems, err := readRecordedCalls(records)
	if err != nil || len(problems) > 0 || len(calls) != 1 {
		t.Fatalf("records: %+v, %v, %v", calls, problems, err)
	}

	c := calls[0]
	if !c.ran || c.pid <= 1 || c.start == 0 || !c.done || c.status != 3 {
		t.Errorf("the call was recorded as %+v, want it run, with a pid and start, done with status 3", c)
	}

	raw, err := os.ReadFile(filepath.Join(records, c.name))
	if err != nil || !bytes.Equal(raw, []byte(strings.Join(args, "\x00")+"\x00")) {
		t.Errorf("the intent holds %q, %v; want every argument NUL-terminated", raw, err)
	}
}

// AN IMAGE THE RUNS MADE AND MAPPED IS UNMAPPED BY ITS SPEC, with its map's identity,
// until rbd says nothing maps it; nothing else is asked of rbd at all.
func TestOnlyTheRunsOwnImagesAreUnmappedByTheirSpec(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	fake := filepath.Join(dir, "rbd")

	// ONE MAP LEFT OF cache/billet-a: its first unmap succeeds, its next finds none.
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + log + "\n" +
		"if [ -e " + dir + "/unmapped ]; then echo \"rbd: $4: not a mapped image or snapshot\" >&2; exit 22; fi\n" +
		": > " + dir + "/unmapped\n"

	syscall.ForkLock.Lock()
	err := os.WriteFile(fake, []byte(script), 0o755)
	syscall.ForkLock.Unlock()

	if err != nil {
		t.Fatal(err)
	}

	plan := planUnmaps([]recordedCall{
		{name: "call.1", done: true, call: rbdCall{understood: true, created: "cache/billet-a"}},
		{name: "call.2", call: rbdCall{understood: true, mapped: "cache/billet-a", identity: []string{"--id", "billet"}}},
		{name: "call.3", call: rbdCall{understood: true, mapped: "cache/prod-volume"}},
		{name: "call.4", call: rbdCall{understood: true, mapped: "images/g@1"}},
	})

	unmapWhatTheRunsMade(t, fake, plan)

	body, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}

	if want := "--id billet device unmap cache/billet-a\n--id billet device unmap cache/billet-a\n"; string(body) != want {
		t.Errorf("rbd was asked\n%s\nwant\n%s", body, want)
	}
}

// A CALL THAT CANNOT BE RECORDED IS NEVER RUN: the wrapper refuses it with 125.
func TestTheRBDWrapperRunsNoCallItCouldNotRecord(t *testing.T) {
	t.Parallel()

	ran := filepath.Join(t.TempDir(), "ran")
	wrapper, records := writeWrapper(t, "#!/bin/sh\n: > "+ran+"\n")

	if err := os.Remove(records); err != nil {
		t.Fatal(err)
	}

	err := exec.CommandContext(t.Context(), wrapper, "create", "a/b").Run()

	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exit.ExitCode() != 125 {
		t.Errorf("the wrapper with nowhere to record answered %v, want 125", err)
	}

	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the rbd ran though its call was never recorded: %v", err)
	}
}

// AN rbd LEFT RUNNING BY A WRAPPER THAT WAS KILLED is ended by its record, and only
// the process the record names: a pid the record names with another start time is
// another process's by now, and is never signalled.
func TestARecordedRBDLeftRunningIsEndedByItsRecordAlone(t *testing.T) {
	t.Parallel()

	wrapper, records := writeWrapper(t, "#!/bin/sh\nexec sleep 600\n")

	cmd := exec.CommandContext(t.Context(), wrapper, "device", "map", "a/b")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	// THE CHILD'S RECORD, waited for from a baseline taken before the wrapper started.
	var calls []recordedCall

	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		got, _, err := readRecordedCalls(records)
		if err == nil && len(got) == 1 && got[0].ran {
			calls = got

			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("the wrapper's child recorded no pid within 10s: %+v, %v", got, err)
		}
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}

	if err := cmd.Wait(); err == nil {
		t.Fatal("the wrapper ended cleanly though it was killed")
	}

	// ANOTHER PROCESS AT A RECORDED PID, its start not the record's.
	other := exec.CommandContext(t.Context(), "sleep", "600")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := other.Process.Kill(); err != nil {
			t.Errorf("end the stranger: %v", err)
		}

		if err := other.Wait(); err == nil {
			t.Error("the stranger ended on its own before the test ended it")
		}
	})

	stranger := recordedCall{name: "call.stranger", pid: other.Process.Pid, start: 1, ran: true,
		call: rbdCall{understood: true}}

	if !endRecordedCalls(t.Context(), t, append(slices.Clone(calls), stranger)) {
		t.Fatal("the recorded rbd was not proved ended")
	}

	// ENDED: gone, a zombie its new parent has yet to reap, or its pid another's by now.
	if start, gone, err := startTime(calls[0].pid); err != nil || (!gone && start == calls[0].start) {
		t.Errorf("the recorded rbd %d is still running, or that could not be read (%v)", calls[0].pid, err)
	}

	if err := other.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("a process whose start the record does not name was signalled: %v", err)
	}
}
