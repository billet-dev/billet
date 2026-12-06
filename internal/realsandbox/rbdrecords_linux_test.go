//go:build linux

package realsandbox

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// writeExecutable writes an executable for a test under ForkLock.
func writeExecutable(t *testing.T, path, body string) {
	t.Helper()

	syscall.ForkLock.Lock()
	err := os.WriteFile(path, []byte(body), 0o755)
	syscall.ForkLock.Unlock()

	if err != nil {
		t.Fatal(err)
	}
}

// writeWrapper writes the sandbox's rbd wrapper into a directory of its own, records
// beside it, running fake in place of the host's rbd; it answers the wrapper's path
// and the records' directory.
func writeWrapper(t *testing.T, fake string) (string, string) {
	t.Helper()

	tools, err := lookWrapperTools()
	if err != nil {
		t.Skipf("the wrapper's tools are not all here: %v", err)
	}

	dir := t.TempDir()
	records := filepath.Join(dir, "records")

	if err := os.Mkdir(records, 0o700); err != nil {
		t.Fatal(err)
	}

	stub := filepath.Join(dir, "fake-rbd")
	writeExecutable(t, stub, fake)

	wrapper := filepath.Join(dir, "rbd")
	writeExecutable(t, wrapper, rbdWrapperScript(records, tools, stub))

	return wrapper, records
}

// waitRecorded waits, within ten seconds, until records holds one call that ran.
func waitRecorded(t *testing.T, records string) recordedCall {
	t.Helper()

	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		calls, _, err := readRecordedCalls(records)
		if err == nil && len(calls) == 1 && calls[0].ran {
			return calls[0]
		}

		if time.Now().After(deadline) {
			t.Fatalf("no call was recorded as running within 10s: %+v, %v", calls, err)
		}
	}
}

// THE WRAPPER RECORDS EACH CALL BEFORE IT RUNS IT, and is otherwise the rbd it runs: its
// arguments whole, NUL-separated, even one holding a newline, handed on unchanged; the
// pid of the rbd itself and its start time; its status, which the wrapper answers with;
// its standard input and output carried through.
func TestTheRBDWrapperRecordsEachCallAndRunsIt(t *testing.T) {
	t.Parallel()

	seen := filepath.Join(t.TempDir(), "seen")
	wrapper, records := writeWrapper(t, "#!/bin/sh\nread line\n{ echo \"$$\"; printf '%s\\n' \"$@\"; } > "+seen+
		"\necho \"$line /dev/rbd7\"\nexit 3\n")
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

	got, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}

	pid, handed, _ := strings.Cut(string(got), "\n")

	if want := strings.Join(args, "\n") + "\n"; handed != want {
		t.Errorf("the rbd was handed %q, want %q", handed, want)
	}

	c := calls[0]
	if !c.ran || strconv.Itoa(c.pid) != pid || c.start == 0 || !c.done || c.status != 3 {
		t.Errorf("the call was recorded as %+v, want run as the rbd's own pid %s, with a start, done with status 3", c, pid)
	}

	raw, err := os.ReadFile(filepath.Join(records, c.name))
	if err != nil || !bytes.Equal(raw, []byte(strings.Join(args, "\x00")+"\x00")) {
		t.Errorf("the intent holds %q, %v; want every argument NUL-terminated", raw, err)
	}

	// THE NEXT CALL IS NAMED AFTER IT, whatever the clock says: the count, under its lock.
	cmd = exec.CommandContext(t.Context(), wrapper, "device", "list")
	cmd.Stdin = strings.NewReader("in\n")

	if err := cmd.Run(); err == nil {
		t.Fatal("the fake's status 3 was not answered")
	}

	calls, problems, err = readRecordedCalls(records)
	if err != nil || len(problems) > 0 || len(calls) != 2 {
		t.Fatalf("records: %+v, %v, %v", calls, problems, err)
	}

	names := []string{calls[0].name, calls[1].name}
	slices.Sort(names)

	if !strings.HasPrefix(names[0], "call.000000000001.") || !strings.HasPrefix(names[1], "call.000000000002.") ||
		!recordName.MatchString(names[0]) || !recordName.MatchString(names[1]) {
		t.Errorf("the calls were named %q, want the first and second of the count", names)
	}
}

// A CALL THAT CANNOT BE RECORDED, OR WHOSE CLUSTER THE ENVIRONMENT COULD CHOOSE, IS NEVER
// RUN: the wrapper refuses it with 125.
func TestTheRBDWrapperRunsNoCallItCannotRecordWhole(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		env    string
		remove bool
	}{
		"nowhere to record": {remove: true},
		"CEPH_CONF":         {env: "CEPH_CONF=/tmp/other.conf"},
		"CEPH_ARGS":         {env: "CEPH_ARGS=--id other"},
		"CEPH_KEYRING":      {env: "CEPH_KEYRING=/tmp/other.keyring"},
		"CEPH_CLUSTER":      {env: "CEPH_CLUSTER=other"},
	} {
		ran := filepath.Join(t.TempDir(), "ran")
		wrapper, records := writeWrapper(t, "#!/bin/sh\n: > "+ran+"\n")

		if tc.remove {
			if err := os.Remove(records); err != nil {
				t.Fatal(err)
			}
		}

		cmd := exec.CommandContext(t.Context(), wrapper, "create", "a/b")
		if tc.env != "" {
			cmd.Env = append(os.Environ(), tc.env)
		}

		err := cmd.Run()

		exit, ok := errors.AsType[*exec.ExitError](err)
		if !ok || exit.ExitCode() != 125 {
			t.Errorf("%s: the wrapper answered %v, want 125", name, err)
		}

		if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the rbd ran though its call was refused: %v", name, err)
		}
	}
}

// A CALLER THAT KILLS THE WRAPPER KILLS THE rbd IT RUNS, as it would kill the host's rbd
// run itself: a timed-out map must not go on mapping beside the node after billet gave
// up on it.
func TestKillingTheRBDWrapperEndsItsRBD(t *testing.T) {
	t.Parallel()

	wrapper, records := writeWrapper(t, "#!/bin/sh\nexec sleep 600\n")

	cmd := exec.CommandContext(t.Context(), wrapper, "device", "map", "a/b")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	c := waitRecorded(t, records)

	t.Cleanup(func() {
		if start, gone, err := startTime(c.pid); err == nil && !gone && start == c.start {
			if err := syscall.Kill(c.pid, syscall.SIGKILL); err != nil {
				t.Logf("end the rbd %d the test left: %v", c.pid, err)
			}
		}
	})

	// THE RECORD NAMES THE rbd ITSELF, by its start: one that named another field would
	// never be ended by it.
	if start, gone, err := startTime(c.pid); err != nil || gone || start != c.start {
		t.Fatalf("the recorded start %d is not the running rbd %d's (%d, gone %v, %v)", c.start, c.pid, start, gone, err)
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}

	if err := cmd.Wait(); err == nil {
		t.Fatal("the wrapper ended cleanly though it was killed")
	}

	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		_, gone, err := startTime(c.pid)
		if err == nil && gone {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("the rbd %d its killed wrapper ran was still running 10s later (%v)", c.pid, err)
		}
	}
}

// AN rbd LEFT RUNNING is ended by its record, and only the process the record names: a
// pid the record names with another start time is another process's by now, and is
// never signalled.
func TestARecordedRBDLeftRunningIsEndedByItsRecordAlone(t *testing.T) {
	t.Parallel()

	left := exec.CommandContext(t.Context(), "sleep", "600")
	stranger := exec.CommandContext(t.Context(), "sleep", "600")

	for _, cmd := range []*exec.Cmd{left, stranger} {
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Errorf("end %d: %v", cmd.Process.Pid, err)
			}

			if err := cmd.Wait(); err == nil {
				t.Errorf("%d ended on its own before the test ended it", cmd.Process.Pid)
			}
		})
	}

	start, _, err := startTime(left.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}

	unended := endRecordedCalls(t.Context(), t, []recordedCall{
		{name: "call.left", pid: left.Process.Pid, start: start, ran: true},
		{name: "call.stranger", pid: stranger.Process.Pid, start: 1, ran: true},
	})
	if len(unended) > 0 {
		t.Fatalf("recorded rbds not proved ended: %v", unended)
	}

	if _, gone, err := startTime(left.Process.Pid); err != nil || !gone {
		t.Errorf("the recorded rbd %d is still running, or that could not be read (%v)", left.Process.Pid, err)
	}

	// RUNNING, NEVER A ZOMBIE: a killed stranger would still answer a signal 0.
	if _, gone, err := startTime(stranger.Process.Pid); err != nil || gone {
		t.Errorf("a process whose start the record does not name was ended (%v)", err)
	}
}

// fakeHostRBD is a host rbd that records each call's arguments in calls and answers
// unmaps with success until it has answered maps of them, then that nothing maps the
// spec.
func fakeHostRBD(t *testing.T, maps int) (string, string) {
	t.Helper()

	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	fake := filepath.Join(dir, "rbd")
	writeExecutable(t, fake, "#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+calls+"\n"+
		"if [ \"$(wc -l < "+calls+")\" -gt "+strconv.Itoa(maps)+" ]; then\n"+
		"\tfor a; do spec=$a; done\n\techo \"rbd: $spec: not a mapped image or snapshot\" >&2\n\texit 22\nfi\n")

	return fake, calls
}

// AN IMAGE THE RUNS MADE AND MAPPED IS UNMAPPED BY ITS SPEC, with its last map's
// identity, at most as often as the runs mapped it; nothing else is asked of rbd.
func TestOnlyTheRunsOwnImagesAreUnmappedByTheirSpec(t *testing.T) {
	t.Parallel()

	once := "--id billet device unmap cache/billet-a\n"

	for name, tc := range map[string]struct {
		mapped, answered int
		want             string
	}{
		"mapped once, unmapped once":   {mapped: 1, answered: 1, want: once},
		"mapped twice, unmapped twice": {mapped: 2, answered: 5, want: once + once},
		"mapped twice, found unmapped": {mapped: 2, answered: 0, want: once},
		"mapped once, mapped by more":  {mapped: 1, answered: 5, want: once},
	} {
		fake, log := fakeHostRBD(t, tc.answered)

		failures := unmapWhatTheRunsMade(t, fake, unmapPlan{
			unmap:  map[string]unmap{"cache/billet-a": {identity: []string{"--id", "billet"}, maps: tc.mapped}},
			report: []string{"call.3: a map of cache/prod-volume, which no call recorded here made, left as it is"},
		}, 10*time.Second)
		if len(failures) > 0 {
			t.Errorf("%s: %v", name, failures)
		}

		body, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}

		if string(body) != tc.want {
			t.Errorf("%s: rbd was asked\n%s\nwant\n%s", name, body, tc.want)
		}
	}
}

// AN UNMAP THAT DOES NOT ANSWER IS LEFT AT THE BOUND, and nothing after it is asked: the
// teardown's other steps are never held up by a device the kernel will not release.
func TestAnUnmapThatHangsIsLeftAtItsBound(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fake := filepath.Join(dir, "rbd")
	writeExecutable(t, fake, "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '"+dir+"/calls'\necho $$ > '"+dir+"/pid'\n"+
		"exec sleep 600\n")

	t.Cleanup(func() {
		if raw, err := os.ReadFile(filepath.Join(dir, "pid")); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
				if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
					t.Logf("end the unmap %d the test left: %v", pid, err)
				}
			}
		}
	})

	began := time.Now()
	failures := unmapWhatTheRunsMade(t, fake, unmapPlan{unmap: map[string]unmap{
		"cache/billet-a": {maps: 1}, "cache/billet-b": {maps: 1},
	}}, time.Second)

	if took := time.Since(began); took > 8*time.Second {
		t.Errorf("the unmaps took %s past a bound of 1s", took)
	}

	if len(failures) != 1 || !strings.Contains(failures[0], "did not answer") {
		t.Errorf("the hang was reported as %q", failures)
	}

	body, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil || string(body) != "device unmap cache/billet-a\n" {
		t.Errorf("rbd was asked %q (%v), want the first unmap alone", body, err)
	}

	// LEFT RUNNING, NEVER KILLED: an unmap interrupted in flight can blocklist the host.
	raw, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatal(err)
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}

	// STILL RUNNING A WHILE AFTER, so a kill sent as the bound passed has landed.
	for range 10 {
		if _, gone, err := startTime(pid); err != nil || gone {
			t.Fatalf("the unmap that did not answer was ended (%v), not left to end on its own", err)
		}

		time.Sleep(50 * time.Millisecond)
	}
}

// THE TEARDOWN'S PART READS WHAT THE WRAPPER RECORDED AND UNMAPS WHAT IT SAYS: a create and
// a map through the wrapper, then the host's rbd asked to unmap that image by its spec.
func TestTheRecordsTheWrapperWritesAreWhatIsUnmapped(t *testing.T) {
	t.Parallel()

	wrapper, records := writeWrapper(t, "#!/bin/sh\nexit 0\n")

	for _, args := range [][]string{
		{"--id", "billet", "create", "cache/billet-w", "--size", "1"},
		{"--id", "billet", "device", "map", "-o", "x=1", "cache/billet-w"},
	} {
		if err := exec.CommandContext(t.Context(), wrapper, args...).Run(); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}

	fake, log := fakeHostRBD(t, 1)
	undoRecordedMaps(t, &made{records: records, hostRBD: fake}, true)

	body, err := os.ReadFile(log)
	if err != nil || string(body) != "--id billet device unmap cache/billet-w\n" {
		t.Errorf("the host's rbd was asked %q (%v), want the image the records name unmapped by its spec", body, err)
	}
}
