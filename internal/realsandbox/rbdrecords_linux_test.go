//go:build linux

package realsandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
		"CEPH_CONF, empty":  {env: "CEPH_CONF="},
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
		start, gone, err := startTime(c.pid)
		if err == nil && (gone || start != c.start) {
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
		{name: "call.left", pid: left.Process.Pid, start: start, ran: true,
			call: rbdCall{understood: true, mapped: "cache/billet-a"}},
		{name: "call.stranger", pid: stranger.Process.Pid, start: 1, ran: true,
			call: rbdCall{understood: true, mapped: "cache/billet-a"}},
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

// sessionOf is a process's session, field 6 of its stat.
func sessionOf(t *testing.T, pid int) int {
	t.Helper()

	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		t.Fatal(err)
	}

	fields := strings.Fields(string(raw[bytes.LastIndexByte(raw, ')')+1:]))
	if len(fields) < 4 {
		t.Fatalf("the stat of %d is cut short: %q", pid, raw)
	}

	session, err := strconv.Atoi(fields[3])
	if err != nil {
		t.Fatal(err)
	}

	return session
}

// A CALLER THAT KILLS THE WRAPPER OF AN UNMAP, OR SIGNALS ITS WHOLE PROCESS GROUP, LEAVES
// THE UNMAP RUNNING: an unmap killed in flight can blocklist the host's kernel client, so
// its rbd has no death signal and is a session of its own, whatever way the call spells
// its unmap.
func TestKillingTheRBDWrapperLeavesItsUnmapRunning(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"--id", "billet", "device", "unmap", "a/b"},
		{"device", "--id", "billet", "unmap", "a/b"},
		{"unmap", "a/b"},
	} {
		wrapper, records := writeWrapper(t, "#!/bin/sh\nexec sleep 600\n")

		cmd := exec.CommandContext(t.Context(), wrapper, args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}

		c := waitRecorded(t, records)

		t.Cleanup(func() {
			if start, gone, err := startTime(c.pid); err == nil && !gone && start == c.start {
				if err := syscall.Kill(c.pid, syscall.SIGKILL); err != nil {
					t.Logf("end the unmap %d the test left: %v", c.pid, err)
				}
			}
		})

		// THE PID THE RECORD NAMES BECOMES A SESSION'S LEADER, setsid forking nothing: the
		// record is written before the exec of setsid, so the test waits for its setsid().
		for deadline := time.Now().Add(10 * time.Second); sessionOf(t, c.pid) != c.pid; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%q: the unmap %d never became a session of its own (it is in %d)", args, c.pid,
					sessionOf(t, c.pid))
			}
		}

		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}

		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Fatal(err)
		}

		if err := cmd.Wait(); err == nil {
			t.Fatalf("%q: the wrapper ended cleanly though it was killed", args)
		}

		// STILL RUNNING A WHILE AFTER, so a signal or a death signal would have landed.
		for range 10 {
			if start, gone, err := startTime(c.pid); err != nil || gone || start != c.start {
				t.Fatalf("%q: the unmap %d its killed wrapper ran was ended (%v)", args, c.pid, err)
			}

			time.Sleep(50 * time.Millisecond)
		}
	}
}

// fakeHostRBD is a host rbd whose kernel table holds held devices of spec and other
// devices of another's: `device list` lists them as rbd's JSON, and an unmap of spec
// takes one of them while any is left and fails as rbd does when none is. Its mode makes
// an unmap answer success and take none ("stuck"), fail and take none ("refuses"), or
// fail as another unmapper takes the device meanwhile ("raced"). Every call is a line of
// the log it answers.
func fakeHostRBD(t *testing.T, spec string, held, other int, mode string) (string, string) {
	t.Helper()

	dir := t.TempDir()
	log, state := filepath.Join(dir, "calls"), filepath.Join(dir, "held")
	pool, image, _ := strings.Cut(spec, "/")

	if err := os.WriteFile(state, []byte(strconv.Itoa(held)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	take := map[string]string{
		"":        "echo $((n - 1)) > '" + state + "'",
		"stuck":   ":",
		"refuses": "echo 'rbd: sysfs write failed' >&2; exit 16",
		"raced":   "echo $((n - 1)) > '" + state + "'; echo 'rbd: " + spec + ": not a mapped image or snapshot' >&2; exit 22",
	}[mode]

	fake := filepath.Join(dir, "rbd")
	writeExecutable(t, fake, `#!/bin/sh
printf '%s\n' "$*" >> '`+log+`'
n=$(cat '`+state+`')
case " $* " in
*" device list "*)
	echo 'rbd: a warning only on standard error' >&2
	printf '['
	sep=
	i=0
	while [ "$i" -lt "$n" ]; do
		printf '%s{"id":"1","pool":"`+pool+`","namespace":"","name":"`+image+`","snap":"-","device":"/dev/rbd%d"}' "$sep" "$i"
		sep=,
		i=$((i + 1))
	done
	i=0
	while [ "$i" -lt `+strconv.Itoa(other)+` ]; do
		printf '%s{"id":"2","pool":"`+pool+`","namespace":"","name":"other","snap":"-","device":"/dev/rbd9%d"}' "$sep" "$i"
		printf ',{"id":"3","pool":"`+pool+`","namespace":"","name":"`+image+`","snap":"g1","device":"/dev/rbd8%d"}' "$i"
		sep=,
		i=$((i + 1))
	done
	echo ']'
	;;
*" device unmap "*)
	if [ "$n" -gt 0 ]; then
		`+take+`
	else
		echo "rbd: `+spec+`: not a mapped image or snapshot" >&2
		exit 22
	fi
	;;
*) exit 1 ;;
esac
`)

	return fake, log
}

// AN IMAGE THE RUNS MADE AND MAPPED IS UNMAPPED BY ITS SPEC, with its last map's
// identity, as often as the kernel's table maps it and never more than the runs mapped
// it; one the table maps more often than the runs did may be another's, and is left;
// and it is said unmapped only once the table holds none of it, whatever an unmap said.
func TestOnlyTheRunsOwnImagesAreUnmappedByTheirSpec(t *testing.T) {
	t.Parallel()

	const (
		list = "--id billet --format json device list\n"
		once = "--id billet device unmap cache/billet-a\n"
	)

	for name, tc := range map[string]struct {
		mapped, held, other int
		mode                string
		want                string
		fails               string
	}{
		"mapped once, held once":       {mapped: 1, held: 1, want: list + once + list},
		"mapped twice, held twice":     {mapped: 2, held: 2, want: list + once + once + list},
		"mapped twice, held once":      {mapped: 2, held: 1, want: list + once + list},
		"mapped twice, held by none":   {mapped: 2, held: 0, want: list},
		"beside others' devices":       {mapped: 1, held: 1, other: 2, want: list + once + list},
		"held more often than mapped":  {mapped: 1, held: 2, want: list, fails: "the kernel maps it 2 times"},
		"an unmap that unmaps nothing": {mapped: 1, held: 1, mode: "stuck", want: list + once + list, fails: "still mapped 1 times after"},
		"an unmap refused":             {mapped: 2, held: 2, mode: "refuses", want: list + once + list, fails: "could not be unmapped"},
		"an unmap raced to the device": {mapped: 1, held: 1, mode: "raced", want: list + once + list},
	} {
		fake, log := fakeHostRBD(t, "cache/billet-a", tc.held, tc.other, tc.mode)

		failures := unmapWhatTheRunsMade(t, fake, unmapPlan{
			unmap: map[string]unmap{"cache/billet-a": {identity: []string{"--id", "billet"}, maps: tc.mapped}},
		}, 10*time.Second)

		switch {
		case tc.fails == "" && len(failures) > 0:
			t.Errorf("%s: %v", name, failures)
		case tc.fails != "" && (len(failures) != 1 || !strings.Contains(failures[0], tc.fails)):
			t.Errorf("%s: failures %q, want one saying %q", name, failures, tc.fails)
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

// A DEVICE LIST THAT CANNOT BE READ WHOLE leaves the spec: a row that does not say what
// it maps, an answer that is not JSON, or one that is no list is could-not-tell.
func TestADeviceListNotReadWholeLeavesTheSpec(t *testing.T) {
	t.Parallel()

	for name, answer := range map[string]string{
		"a row with no snap":       `[{"pool":"cache","name":"billet-a"}]`,
		"not JSON":                 `pool name snap`,
		"null":                     `null`,
		"a row with no snap named": `[{"pool":"cache","name":"billet-a","snap":""}]`,
	} {
		dir := t.TempDir()
		fake := filepath.Join(dir, "rbd")
		writeExecutable(t, fake, "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '"+dir+"/calls'\necho '"+answer+"'\n")

		failures := unmapWhatTheRunsMade(t, fake, unmapPlan{unmap: map[string]unmap{"cache/billet-a": {maps: 1}}},
			10*time.Second)
		if len(failures) != 1 || !strings.Contains(failures[0], "could not be told") {
			t.Errorf("%s: failures %q", name, failures)
		}

		if body, err := os.ReadFile(filepath.Join(dir, "calls")); err != nil || string(body) != "--format json device list\n" {
			t.Errorf("%s: rbd was asked %q (%v), want the list alone", name, body, err)
		}
	}
}

// AN UNMAP THAT DOES NOT ANSWER IS LEFT AT THE BOUND, running, never killed, and nothing
// after it is asked: the teardown's other steps are never held up by a device the kernel
// will not release, and an unmap killed in flight can blocklist the host.
func TestAnUnmapThatHangsIsLeftAtItsBound(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fake := filepath.Join(dir, "rbd")
	writeExecutable(t, fake, `#!/bin/sh
printf '%s\n' "$*" >> '`+dir+`/calls'
case " $* " in
*" device list "*) echo '[{"pool":"cache","namespace":"","name":"billet-a","snap":"-"},{"pool":"cache","namespace":"","name":"billet-b","snap":"-"}]' ;;
*) printf '%s\n' "$$" > '`+dir+`/pid.new' && mv -f '`+dir+`/pid.new' '`+dir+`/pid'; exec sleep 600 ;;
esac
`)

	// THE FAKE'S OWN PID AND START, read once it said them, so the cleanup ends it and
	// nothing that has its pid by then.
	var (
		pid   int
		start uint64
	)

	t.Cleanup(func() {
		if pid == 0 {
			return
		}

		if now, gone, err := startTime(pid); err == nil && !gone && now == start {
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
				t.Logf("end the unmap %d the test left: %v", pid, err)
			}
		}
	})

	began := time.Now()
	failures := unmapWhatTheRunsMade(t, fake, unmapPlan{unmap: map[string]unmap{
		"cache/billet-a": {maps: 1}, "cache/billet-b": {maps: 1},
	}}, 2*time.Second)

	if took := time.Since(began); took > 8*time.Second {
		t.Errorf("the unmaps took %s past a bound of 2s", took)
	}

	if len(failures) != 1 || !strings.Contains(failures[0], "did not answer") ||
		!strings.Contains(failures[0], "cache/billet-a, cache/billet-b") {
		t.Errorf("the hang was reported as %q", failures)
	}

	// THE FAKE IS GIVEN ITS TIME to say its pid, whatever the host's load; it says it whole,
	// by a rename.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		raw, err := os.ReadFile(filepath.Join(dir, "pid"))
		if text, whole := strings.CutSuffix(string(raw), "\n"); err == nil && whole {
			if p, err := strconv.Atoi(text); err == nil {
				if s, gone, err := startTime(p); err == nil && !gone {
					pid, start = p, s

					break
				}
			}
		}

		if time.Now().After(deadline) {
			t.Fatalf("the hanging unmap never said its pid: %v", err)
		}
	}

	body, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil || string(body) != "--format json device list\ndevice unmap cache/billet-a\n" {
		t.Errorf("rbd was asked %q (%v), want the list and the first unmap alone", body, err)
	}

	// STILL RUNNING A WHILE AFTER, so a kill sent as the bound passed has landed.
	for range 10 {
		if now, gone, err := startTime(pid); err != nil || gone || now != start {
			t.Fatalf("the unmap that did not answer was ended (%v), not left to end on its own", err)
		}

		time.Sleep(50 * time.Millisecond)
	}

	// OUT OF REACH OF A SIGNAL TO THIS RUN'S PROCESS GROUP.
	if session := sessionOf(t, pid); session != pid {
		t.Errorf("the unmap left running is in session %d, not one of its own", session)
	}
}

// AN UNMAP, OR A CALL NOT READ, IS NEVER KILLED: it is waited for, and one still running
// at the bound is not proved ended, and is left running.
func TestARecordedUnmapIsNeverKilled(t *testing.T) {
	t.Parallel()

	for name, call := range map[string]rbdCall{
		"an unmap":        {understood: true, unmaps: true},
		"a call not read": {},
	} {
		cmd := exec.CommandContext(t.Context(), "sleep", "600")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Errorf("end %d: %v", cmd.Process.Pid, err)
			}

			_ = cmd.Wait() //nolint:errcheck // killed by the cleanup itself
		})

		start, _, err := startTime(cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		unended := endRecordedCalls(ctx, t, []recordedCall{
			{name: "call.unmap", pid: cmd.Process.Pid, start: start, ran: true, call: call},
		})

		cancel()

		if !slices.Equal(unended, []string{"call.unmap"}) {
			t.Errorf("%s: not proved ended %q, want the call", name, unended)
		}

		if _, gone, err := startTime(cmd.Process.Pid); err != nil || gone {
			t.Errorf("%s: the recorded rbd was ended (%v)", name, err)
		}
	}
}

// writeRecord writes call n as the wrapper would: its intent, its pid record when pid is
// not zero, and its status when status is not negative.
func writeRecord(t *testing.T, dir string, n int, args []string, pid int, start uint64, status int) {
	t.Helper()

	name := fmt.Sprintf("call.%012d.AbCd%04d", n, n)

	write := func(file, body string) {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write(name, strings.Join(args, "\x00")+"\x00")

	if pid != 0 {
		write(name+".pid", fmt.Sprintf("%d %d\n", pid, start))
	}

	if status >= 0 {
		write(name+".done", fmt.Sprintf("%d\n", status))
	}
}

// THE TEARDOWN DECIDES FROM RECORDS IT READS WHOLE, AND REFUSES OTHERWISE: a stray file, a
// record beside no intent, a pid record or an intent that is not whole, a sweep that
// proved nothing, and an rbd not proved ended each refuse every unmap, and the plan still
// names what is left.
func TestTheTeardownRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()

	created := []string{"--id", "billet", "create", "cache/billet-a", "--size", "1"}
	mapped := []string{"--id", "billet", "device", "map", "cache/billet-a"}

	// leftRunning is the map the success case leaves running, which its record must end.
	var leftRunning int

	for name, tc := range map[string]struct {
		swept bool
		spoil func(t *testing.T, dir string)
		says  string
		maps  int
	}{
		"records read whole": {swept: true},
		"a map left running, ended by its record": {swept: true, maps: 2, spoil: func(t *testing.T, dir string) {
			t.Helper()

			cmd := exec.CommandContext(t.Context(), "sleep", "600")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() {
				if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
					t.Errorf("end %d: %v", cmd.Process.Pid, err)
				}

				_ = cmd.Wait() //nolint:errcheck // ended by its record or by the cleanup
			})

			start, _, err := startTime(cmd.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}

			leftRunning = cmd.Process.Pid

			writeRecord(t, dir, 3, mapped, cmd.Process.Pid, start, -1)
		}},
		"a sweep that proved nothing": {says: "not every process of the sandbox was proved ended"},
		"a stray file": {swept: true, says: "recorded calls are not read", spoil: func(t *testing.T, dir string) {
			t.Helper()
			hookFile(t, dir, "notes", "x")
		}},
		"a status beside no intent": {swept: true, says: "recorded calls are not read", spoil: func(t *testing.T, dir string) {
			t.Helper()
			hookFile(t, dir, "call.000000000009.AbCd0009.done", "0\n")
		}},
		"a pid record cut short": {swept: true, says: "recorded calls are not read (call.000000000003.AbCd0003)",
			spoil: func(t *testing.T, dir string) {
				t.Helper()
				hookFile(t, dir, "call.000000000003.AbCd0003", "--id\x00billet\x00info\x00cache/billet-a\x00")
				hookFile(t, dir, "call.000000000003.AbCd0003.pid", "12")
			}},
		"a shape the grammar lacks, named by its arguments (#1664)": {swept: true,
			says: `call.000000000003.AbCd0003: rbd "--id" "billet" "sparsify" "cache/billet-a"`,
			spoil: func(t *testing.T, dir string) {
				t.Helper()
				writeRecord(t, dir, 3, []string{"--id", "billet", "sparsify", "cache/billet-a"}, 0, 0, 0)
			}},
		"an intent cut short": {swept: true, says: "recorded calls are not read", spoil: func(t *testing.T, dir string) {
			t.Helper()
			hookFile(t, dir, "call.000000000003.AbCd0003", "--id\x00billet\x00device\x00ma")
		}},
		"an rbd not proved ended": {swept: true, says: "were not proved ended", spoil: func(t *testing.T, dir string) {
			t.Helper()

			cmd := exec.CommandContext(t.Context(), "sleep", "600")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() {
				if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
					t.Errorf("end %d: %v", cmd.Process.Pid, err)
				}

				_ = cmd.Wait() //nolint:errcheck // killed by the cleanup itself
			})

			start, _, err := startTime(cmd.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}

			writeRecord(t, dir, 3, []string{"--id", "billet", "device", "unmap", "cache/other"}, cmd.Process.Pid, start, -1)
		}},
	} {
		dir := t.TempDir()
		writeRecord(t, dir, 1, created, 0, 0, 0)
		writeRecord(t, dir, 2, mapped, 0, 0, 0)

		if tc.spoil != nil {
			tc.spoil(t, dir)
		}

		plan, refused := decideUnmaps(t, dir, tc.swept, 500*time.Millisecond)

		switch {
		case tc.says == "" && refused != "":
			t.Errorf("%s: refused %q", name, refused)
		case tc.says != "" && !strings.Contains(refused, tc.says):
			t.Errorf("%s: refused %q, want it saying %q", name, refused, tc.says)
		}

		if tc.maps == 0 {
			tc.maps = 1
		}

		if tc.maps == 2 {
			if _, gone, err := startTime(leftRunning); err != nil || !gone {
				t.Errorf("%s: the map %d left running was not ended by its record (%v)", name, leftRunning, err)
			}
		}

		if u, ok := plan.unmap["cache/billet-a"]; !ok || u.maps != tc.maps {
			t.Errorf("%s: the plan names %+v, want cache/billet-a %d times, as what is left or unmapped", name,
				plan.unmap, tc.maps)
		}
	}
}

// hookFile writes a file of the test's own into dir.
func hookFile(t *testing.T, dir, name, body string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// THE TEARDOWN'S PART READS WHAT THE WRAPPER RECORDED AND UNMAPS WHAT IT SAYS: a create and
// a map through the wrapper, then the host's rbd asked to unmap that image by its spec.
func TestTheRecordsTheWrapperWritesAreWhatIsUnmapped(t *testing.T) {
	t.Parallel()

	wrapper, records := writeWrapper(t, "#!/bin/sh\nexit 0\n")

	for _, args := range [][]string{
		{"-m", monA, "--id", "billet", "create", "cache/billet-w", "--size", "1"},
		{"-m", monA, "--id", "billet", "device", "map", "-o", "x=1", "cache/billet-w"},
	} {
		if err := exec.CommandContext(t.Context(), wrapper, args...).Run(); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}

	fake, log := fakeHostRBD(t, "cache/billet-w", 1, 0, "")
	undoRecordedMaps(t, &made{records: records, hostRBD: fake}, true)

	body, err := os.ReadFile(log)
	if want := "-m " + monA + " --id billet --format json device list\n-m " + monA + " --id billet device unmap cache/billet-w\n" +
		"-m " + monA + " --id billet --format json device list\n"; err != nil ||
		string(body) != want {
		t.Errorf("the host's rbd was asked %q (%v), want the image the records name unmapped by its spec", body, err)
	}
}

// THE TEARDOWN'S rbd IS GIVEN NO CLUSTER BY THE ENVIRONMENT: CEPH_CONF and its kin are
// dropped from what it runs, as the sandbox's rbd refuses them.
func TestTheTeardownsRBDTakesNoClusterFromTheEnvironment(t *testing.T) {
	t.Setenv("CEPH_CONF", "/tmp/other.conf")
	t.Setenv("CEPH_ARGS", "--id other")
	t.Setenv("CEPH_KEYRING", "/tmp/other.keyring")
	t.Setenv("CEPH_CLUSTER", "other")

	dir := t.TempDir()
	fake := filepath.Join(dir, "rbd")
	writeExecutable(t, fake, "#!/bin/sh\nenv | grep '^CEPH_' > '"+dir+"/env'\necho '[]'\n")

	if failures := unmapWhatTheRunsMade(t, fake, unmapPlan{unmap: map[string]unmap{"cache/billet-a": {maps: 1}}},
		10*time.Second); len(failures) > 0 {
		t.Fatal(failures)
	}

	if body, err := os.ReadFile(filepath.Join(dir, "env")); err != nil || len(body) > 0 {
		t.Errorf("the teardown's rbd saw %q (%v), want no CEPH_ variable", body, err)
	}
}

// AN INTENT THE WRAPPER HAS NOT YET RENAMED INTO PLACE IS ITS WORKING FILE, never a call:
// its rbd never ran. A file merely named like one is a problem.
func TestAnIntentNotYetInPlaceIsNoCall(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	hookFile(t, dir, "intent.AbCdEfGh", "--id\x00bil")

	calls, problems, err := readRecordedCalls(dir)
	if err != nil || len(calls) > 0 || len(problems) > 0 {
		t.Errorf("a working intent was read as %+v, %q, %v; want nothing", calls, problems, err)
	}

	for _, name := range []string{"intent.x", "intent.AbCdEfGh.pid"} {
		dir := t.TempDir()
		hookFile(t, dir, name, "")

		if _, problems, err := readRecordedCalls(dir); err != nil || len(problems) != 1 {
			t.Errorf("%s was read as %q, %v; want it a problem", name, problems, err)
		}
	}
}
