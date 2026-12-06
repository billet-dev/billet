//go:build linux

package realsandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// unmapBound is what every unmap of a teardown shares, and recordedCallBound what the
// end of the calls a timed-out run left running may take: together inside the three
// minutes of the margin that are the teardown's.
const (
	unmapBound        = 45 * time.Second
	recordedCallBound = 10 * time.Second
)

// rbdWrapperScript is the sandbox's rbd. It writes each call's arguments, NUL-separated,
// to a file of its own in records before anything else, and runs no call it could not
// record. A child of its own records its pid and start time, then becomes command (the
// host's rbd in the host's namespaces); the record is written before it execs, so a
// running rbd always has one. The wrapper waits for it and records its status. Standard
// input reaches the child through descriptor 3, since an asynchronous list's is
// /dev/null.
func rbdWrapperScript(records, command string) string {
	return `#!/bin/sh
umask 077
r=$(mktemp ` + records + `/call.XXXXXXXX) || exit 125
printf '%s\0' "$@" >"$r" || exit 125
exec 3<&0
sh -c 'printf "%s %s\n" "$$" "$(cut -d" " -f22 /proc/$$/stat)" >"$1.pid" || exit 125
shift
exec ` + command + ` "$@"' rbd-call "$r" "$@" <&3 3<&- &
child=$!
exec 3<&-
wait "$child"
status=$?
printf '%s\n' "$status" >"$r.done"
exit "$status"
`
}

// readRecordedCalls is every call recorded in dir, by its intent: a status or a pid with
// no intent is not a call. An intent that is not NUL-terminated whole, or a record that
// is not one line of what the wrapper writes, is a problem, and its call is not read.
func readRecordedCalls(dir string) ([]recordedCall, []string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}

	var (
		calls    []recordedCall
		problems []string
	)

	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "call.") || strings.Contains(strings.TrimPrefix(name, "call."), ".") {
			continue
		}

		raw, err := readRecord(dir, name, 1<<16)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", name, err))

			continue
		}

		args, ok := splitIntent(raw)
		if !ok {
			problems = append(problems, name+": its arguments were not written whole")

			continue
		}

		c := recordedCall{name: name, call: parseRBDCall(args)}

		switch line, err := readRecord(dir, name+".pid", 64); {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			problems = append(problems, fmt.Sprintf("%s.pid: %v", name, err))
		default:
			pid, start, ok := parsePidRecord(line)
			if !ok {
				problems = append(problems, fmt.Sprintf("%s.pid: %q is not a pid and a start time", name, line))
			}

			c.pid, c.start, c.ran = pid, start, ok
		}

		switch line, err := readRecord(dir, name+".done", 16); {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			problems = append(problems, fmt.Sprintf("%s.done: %v", name, err))
		default:
			text, whole := strings.CutSuffix(string(line), "\n")

			status, err := strconv.Atoi(text)
			if err != nil || !whole {
				problems = append(problems, fmt.Sprintf("%s.done: %q is not a status", name, line))
			} else {
				c.done, c.status = true, status
			}
		}

		calls = append(calls, c)
	}

	return calls, problems, nil
}

// readRecord reads the regular file name in dir, following no link and waiting on no
// FIFO, at most limit bytes.
func readRecord(dir, name string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return nil, err
	}

	if !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}

	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}

	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("longer than %d bytes", limit)
	}

	return raw, nil
}

// parsePidRecord reads "PID START\n", as the wrapper's child writes it.
func parsePidRecord(line []byte) (int, uint64, bool) {
	text, ok := strings.CutSuffix(string(line), "\n")
	if !ok {
		return 0, 0, false
	}

	p, s, ok := strings.Cut(text, " ")
	if !ok {
		return 0, 0, false
	}

	pid, err := strconv.Atoi(p)
	if err != nil || pid <= 1 {
		return 0, 0, false
	}

	start, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, 0, false
	}

	return pid, start, true
}

// startTime is a process's start time, field 22 of its stat, read after the comm field
// whatever the comm holds; and whether it has ended (a zombie, or gone).
func startTime(pid int) (uint64, bool, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return 0, true, nil
	}

	if err != nil {
		return 0, false, err
	}

	i := bytes.LastIndexByte(raw, ')')
	if i < 0 {
		return 0, false, errors.New("no comm field")
	}

	// State is field 3, so the start, field 22, is the 20th after the comm.
	fields := strings.Fields(string(raw[i+1:]))
	if len(fields) < 20 {
		return 0, false, errors.New("too few fields")
	}

	start, err := strconv.ParseUint(fields[19], 10, 64)

	return start, fields[0] == "Z", err
}

// endRecordedCalls ends every recorded rbd still running that is the process its record
// names, through a pidfd opened before its start time is read again, so a pid reused
// since is never signalled, and waits within ctx until each has ended. It answers
// whether every one is proved ended.
func endRecordedCalls(ctx context.Context, t *testing.T, calls []recordedCall) bool {
	t.Helper()

	ended := true

	for _, c := range calls {
		if !c.ran || c.done {
			continue
		}

		if !endRecordedCall(ctx, t, c) {
			ended = false
		}
	}

	return ended
}

// endRecordedCall ends one recorded rbd, if it is still the process its record names.
func endRecordedCall(ctx context.Context, t *testing.T, c recordedCall) bool {
	t.Helper()

	fd, err := unix.PidfdOpen(c.pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return true
	}

	if err != nil {
		t.Errorf("realsandbox: open recorded rbd %d (%s): %v", c.pid, c.name, err)

		return false
	}
	defer unix.Close(fd)

	start, gone, err := startTime(c.pid)

	switch {
	case err != nil:
		t.Errorf("realsandbox: read recorded rbd %d's start (%s): %v", c.pid, c.name, err)

		return false
	case gone, start != c.start:
		// ENDED, OR ANOTHER PROCESS BY NOW: the recorded one is gone either way.
		return true
	}

	t.Logf("realsandbox: ending recorded rbd %d (%s), which its run left running", c.pid, c.name)

	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		t.Errorf("realsandbox: end recorded rbd %d (%s): %v", c.pid, c.name, err)

		return false
	}

	for {
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		if n, err := unix.Poll(fds, 100); err == nil && n > 0 {
			return true
		}

		if ctx.Err() != nil {
			t.Errorf("realsandbox: recorded rbd %d (%s) did not end", c.pid, c.name)

			return false
		}
	}
}

// undoRecordedMaps is the teardown's part for what the sandbox's rbd left: the recorded
// calls read, each still running ended by its record, then read again, since an ended
// call may have finished its record meanwhile, and each image they made and mapped
// unmapped by its spec. A record that cannot be read is reported, and its call's maps
// are left.
func undoRecordedMaps(t *testing.T, m *made) {
	t.Helper()

	calls, problems, err := readRecordedCalls(m.records)
	if err != nil {
		t.Errorf("realsandbox: read what the sandbox's rbd recorded in %s: %v", m.records, err)

		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), recordedCallBound)
	endRecordedCalls(ctx, t, calls)
	cancel()

	if calls, problems, err = readRecordedCalls(m.records); err != nil {
		t.Errorf("realsandbox: read what the sandbox's rbd recorded in %s: %v", m.records, err)

		return
	}

	for _, p := range problems {
		t.Logf("realsandbox: a record of the sandbox's rbd that is not read, so what its call mapped is left: %s", p)
	}

	if m.hostRBD != "" {
		unmapWhatTheRunsMade(t, m.hostRBD, planUnmaps(calls))
	}
}

// unmapAnswer is what one `rbd device unmap SPEC` answered: the spec unmapped and maybe
// mapped again (unmapped), nothing maps it any more (notMapped), or anything else.
type unmapAnswer int

const (
	unmapOther unmapAnswer = iota
	unmapped
	notMapped
)

// judgeUnmap reads an unmap's status and its words. The words were measured on the
// reference node (MEASURED below), never read from rbd's source alone.
func judgeUnmap(err error, out string) unmapAnswer {
	switch {
	case err == nil:
		return unmapped
	case strings.Contains(out, "not a mapped image or snapshot"):
		return notMapped
	}

	return unmapOther
}

// unmapWhatTheRunsMade unmaps, through rbd (the host's, run here in the host's own
// namespaces), each image plan names, by its spec, until rbd says nothing maps it, all
// within one bound; and reports what it was told to leave. A spec rbd will not say is
// gone within the bound is reported with the devices the kernel's table still shows for
// it.
func unmapWhatTheRunsMade(t *testing.T, rbd string, plan unmapPlan) {
	t.Helper()

	for _, r := range plan.report {
		t.Logf("realsandbox: left mapped, if it is: %s", r)
	}

	if len(plan.unmap) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), unmapBound)
	defer cancel()

	specs := make([]string, 0, len(plan.unmap))
	for spec := range plan.unmap {
		specs = append(specs, spec)
	}

	slices.Sort(specs)

	for _, spec := range specs {
		// AT MOST AS MANY UNMAPS AS ONE RUN COULD HAVE MADE MAPS, each by the spec, so a
		// number the kernel gave another image since is never touched.
		for attempt := 0; ; attempt++ {
			args := append(slices.Clone(plan.unmap[spec]), "device", "unmap", spec)
			out, err := command(ctx, rbd, args...).CombinedOutput()

			answer := judgeUnmap(err, string(out))
			if answer == notMapped {
				break
			}

			if answer == unmapped && attempt < 8 && ctx.Err() == nil {
				t.Logf("realsandbox: unmapped %s, which a run made and left mapped", spec)

				continue
			}

			t.Errorf("realsandbox: %s, which a run made and mapped, could not be unmapped (%v): %s", spec, err,
				strings.TrimSpace(string(out)))

			break
		}
	}
}
