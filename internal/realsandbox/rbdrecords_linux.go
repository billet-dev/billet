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

// rbdWrapperScript is the sandbox's rbd. It refuses a call whose cluster the
// environment could choose (CEPH_CONF, CEPH_ARGS, CEPH_KEYRING, CEPH_CLUSTER), which a
// record of its arguments would not show. It writes each call's arguments,
// NUL-separated, to a file of its own in records, named for the nanosecond it began so
// the records read in order, and runs no call it could not record. A child of its own,
// in the foreground with the caller's own input and signals, records its pid and start
// time, read and checked before anything runs, then becomes command (the host's rbd in
// the host's namespaces) under setpriv's death signal, so a caller that kills the
// wrapper kills the rbd too, as it would kill the host's rbd run directly. The wrapper
// records the status it answers with.
func rbdWrapperScript(records, setpriv, command string) string {
	return `#!/bin/sh
case "${CEPH_CONF-}${CEPH_ARGS-}${CEPH_KEYRING-}${CEPH_CLUSTER-}" in ?*) exit 125 ;; esac
umask 077
r=$(mktemp ` + records + `/call.$(date +%s%N).XXXXXXXX) || exit 125
printf '%s\0' "$@" >"$r" || { rm -f "$r"; exit 125; }
sh -c 'stat=$(cat /proc/$$/stat) || exit 125
rest=${stat##*) }
start=$(set -f; set -- $rest; [ $# -ge 20 ] && printf %s "${20}") || exit 125
case "$start" in "" | *[!0-9]*) exit 125 ;; esac
printf "%s %s\n" "$$" "$start" >"$1.pid" || exit 125
shift
exec ` + setpriv + ` --pdeathsig KILL ` + command + ` "$@"' rbd-call "$r" "$@"
status=$?
printf '%s\n' "$status" >"$r.done"
exit "$status"
`
}

// readRecordedCalls is every call recorded in dir, in the order the calls began, by its
// intent: a status or a pid with no intent is not a call, and is a problem. An intent
// not NUL-terminated whole, or a pid or status record that is not one line of what the
// wrapper writes, is a problem, and its call is not read, so nothing it named is undone.
func readRecordedCalls(dir string) ([]recordedCall, []string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}

	var (
		calls    []recordedCall
		problems []string
		intents  = map[string]bool{}
	)

	for _, e := range entries {
		if name := e.Name(); strings.HasPrefix(name, "call.") && !strings.HasSuffix(name, ".pid") &&
			!strings.HasSuffix(name, ".done") {
			intents[name] = true
		}
	}

	for _, e := range entries {
		name := e.Name()

		base, isRecord := strings.CutSuffix(name, ".pid")
		if !isRecord {
			base, isRecord = strings.CutSuffix(name, ".done")
		}

		if !intents[name] {
			if !isRecord || !intents[base] {
				problems = append(problems, name+": recorded beside no intent")
			}

			continue
		}

		c, problem := readRecordedCall(dir, name)
		if problem != "" {
			problems = append(problems, problem)
			c.call = rbdCall{}
		}

		calls = append(calls, c)
	}

	return calls, problems, nil
}

// readRecordedCall reads one call's intent, pid and status, and says what of it could
// not be read.
func readRecordedCall(dir, name string) (recordedCall, string) {
	c := recordedCall{name: name}

	raw, err := readRecord(dir, name, 1<<16)
	if err != nil {
		return c, fmt.Sprintf("%s: %v", name, err)
	}

	args, ok := splitIntent(raw)
	if !ok {
		return c, name + ": its arguments were not written whole"
	}

	c.call = parseRBDCall(args)

	switch line, err := readRecord(dir, name+".pid", 64); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return c, fmt.Sprintf("%s.pid: %v", name, err)
	default:
		pid, start, ok := parsePidRecord(line)
		if !ok {
			return c, fmt.Sprintf("%s.pid: %q is not a pid and a start time", name, line)
		}

		c.pid, c.start, c.ran = pid, start, true
	}

	switch line, err := readRecord(dir, name+".done", 16); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return c, fmt.Sprintf("%s.done: %v", name, err)
	default:
		status, ok := parseStatusRecord(line)
		if !ok {
			return c, fmt.Sprintf("%s.done: %q is not a status", name, line)
		}

		c.done, c.status = true, status
	}

	return c, ""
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

// digits says s is one or more ASCII digits and nothing else.
func digits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// parsePidRecord reads "PID START\n", as the wrapper's child writes it.
func parsePidRecord(line []byte) (int, uint64, bool) {
	text, ok := strings.CutSuffix(string(line), "\n")
	if !ok {
		return 0, 0, false
	}

	p, s, ok := strings.Cut(text, " ")
	if !ok || !digits(p) || !digits(s) {
		return 0, 0, false
	}

	pid, err := strconv.Atoi(p)
	if err != nil || pid <= 1 {
		return 0, 0, false
	}

	start, err := strconv.ParseUint(s, 10, 64)
	if err != nil || start == 0 {
		return 0, 0, false
	}

	return pid, start, true
}

// parseStatusRecord reads "STATUS\n", an exit status the wrapper's shell answered.
func parseStatusRecord(line []byte) (int, bool) {
	text, ok := strings.CutSuffix(string(line), "\n")
	if !ok || !digits(text) {
		return 0, false
	}

	status, err := strconv.Atoi(text)
	if err != nil || status > 255 {
		return 0, false
	}

	return status, true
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
// names, and answers the names of those not proved ended. Each is held by a pidfd
// opened before its start time is read again, so a pid reused since is never
// signalled; every one is signalled before any is waited for, so one that will not
// end holds no other up; and each is waited for, within ctx, until its whole thread
// group has gone.
func endRecordedCalls(ctx context.Context, t *testing.T, calls []recordedCall) []string {
	t.Helper()

	type held struct {
		c  *recordedCall
		fd int
	}

	var (
		waiting []held
		unended []string
	)

	defer func() {
		for _, h := range waiting {
			_ = unix.Close(h.fd)
		}
	}()

	for i := range calls {
		c := &calls[i]
		if !c.ran || c.done {
			continue
		}

		fd, err := unix.PidfdOpen(c.pid, 0)
		if errors.Is(err, unix.ESRCH) {
			continue
		}

		if err != nil {
			t.Errorf("realsandbox: open recorded rbd %d (%s): %v", c.pid, c.name, err)

			unended = append(unended, c.name)

			continue
		}

		switch start, _, err := startTime(c.pid); {
		case err != nil:
			t.Errorf("realsandbox: read recorded rbd %d's start (%s): %v", c.pid, c.name, err)

			unended = append(unended, c.name)
		case start != c.start:
			// ANOTHER PROCESS BY NOW, or none: the recorded one is gone.
		default:
			t.Logf("realsandbox: ending recorded rbd %d (%s), which its run left running", c.pid, c.name)

			if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
				t.Errorf("realsandbox: end recorded rbd %d (%s): %v", c.pid, c.name, err)

				unended = append(unended, c.name)
			} else {
				waiting = append(waiting, held{c: c, fd: fd})

				continue
			}
		}

		_ = unix.Close(fd)
	}

	for len(waiting) > 0 {
		fds := make([]unix.PollFd, len(waiting))
		for i, h := range waiting {
			fds[i] = unix.PollFd{Fd: int32(h.fd), Events: unix.POLLIN}
		}

		if _, err := unix.Poll(fds, 100); err != nil && !errors.Is(err, unix.EINTR) {
			t.Errorf("realsandbox: wait for recorded rbds to end: %v", err)

			break
		}

		var still []held

		for i, h := range waiting {
			switch {
			case fds[i].Revents&unix.POLLIN != 0:
				_ = unix.Close(h.fd)
			case fds[i].Revents&(unix.POLLERR|unix.POLLNVAL) != 0:
				t.Errorf("realsandbox: recorded rbd %d (%s) could not be waited for", h.c.pid, h.c.name)

				unended = append(unended, h.c.name)
				_ = unix.Close(h.fd)
			default:
				still = append(still, h)
			}
		}

		waiting = still

		if len(waiting) > 0 && ctx.Err() != nil {
			for _, h := range waiting {
				t.Errorf("realsandbox: recorded rbd %d (%s) did not end", h.c.pid, h.c.name)

				unended = append(unended, h.c.name)
			}

			break
		}
	}

	return unended
}

// undoRecordedMaps is the teardown's part for what the sandbox's rbd left: the recorded
// calls read, each still running ended by its record, read again (an ended call may
// have finished its record, or another begun) and ended again, and each image they made
// and mapped unmapped by its spec. A map whose rbd is not proved ended may map after any
// unmap, so its image is reported and left; so is what a record that cannot be read
// named, and, when the sweep could not end every process of the sandbox, the records
// are said to be possibly incomplete.
func undoRecordedMaps(t *testing.T, m *made, swept bool) {
	t.Helper()

	if !swept {
		t.Logf("realsandbox: not every process of the sandbox was ended, so the sandbox's rbd may have begun calls " +
			"after its records were read; what they map is left")
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), recordedCallBound)
	defer cancel()

	var (
		calls    []recordedCall
		problems []string
		unended  []string
	)

	for range 2 {
		var err error

		calls, problems, err = readRecordedCalls(m.records)
		if err != nil {
			t.Errorf("realsandbox: read what the sandbox's rbd recorded in %s: %v", m.records, err)

			return
		}

		unended = endRecordedCalls(ctx, t, calls)
	}

	for _, p := range problems {
		t.Logf("realsandbox: a record of the sandbox's rbd that is not read, so what its call mapped is left: %s", p)
	}

	plan := planUnmaps(calls)

	for i := range calls {
		c := &calls[i]
		if slices.Contains(unended, c.name) && c.call.mapped != "" {
			if _, due := plan.unmap[c.call.mapped]; due {
				plan.report = append(plan.report, c.call.mapped+": its map's rbd "+c.name+" was not proved ended, so it "+
					"may map after any unmap; left as it is")
				delete(plan.unmap, c.call.mapped)
			}
		}
	}

	if m.hostRBD == "" {
		return
	}

	for _, f := range unmapWhatTheRunsMade(t, m.hostRBD, plan, unmapBound) {
		t.Errorf("realsandbox: %s", f)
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

// judgeUnmap reads an unmap's status and its words.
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
// namespaces), each image plan names, by its spec and with its last map's identity,
// at most once for each map the runs made of it and until rbd says nothing maps it,
// all within bound; it reports what it was told to leave, and answers what it could
// not undo. An unmap that has not answered by the bound is left running and named, and
// nothing after it is asked.
func unmapWhatTheRunsMade(t *testing.T, rbd string, plan unmapPlan, bound time.Duration) []string {
	t.Helper()

	for _, r := range plan.report {
		t.Logf("realsandbox: left mapped, if it is: %s", r)
	}

	var failures []string

	if len(plan.unmap) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), bound)
	defer cancel()

	specs := make([]string, 0, len(plan.unmap))
	for spec := range plan.unmap {
		specs = append(specs, spec)
	}

	slices.Sort(specs)

	for _, spec := range specs {
		u := plan.unmap[spec]

		for attempt := 1; ; attempt++ {
			args := append(slices.Clone(u.identity), "device", "unmap", spec)

			// PAST THE BOUND, an answer or none, nothing more is asked: an unmap ended by the
			// bound proves nothing of its image, and nothing after it may hold the teardown.
			out, answered, err := runWithin(ctx, rbd, args...)
			if !answered || ctx.Err() != nil {
				return append(failures, fmt.Sprintf("the unmap of %s, which a run made and mapped, did not answer "+
					"within %s; it and every image after it are left: %v", spec, bound, specs))
			}

			answer := judgeUnmap(err, out)

			switch {
			case answer == notMapped:
			case answer == unmapped && attempt < u.maps:
				t.Logf("realsandbox: unmapped %s, which a run made and left mapped", spec)

				continue
			case answer == unmapped:
				t.Logf("realsandbox: unmapped %s, which a run made and left mapped, as many times as the runs mapped it",
					spec)
			default:
				failures = append(failures, fmt.Sprintf("%s, which a run made and mapped, could not be unmapped "+
					"(%v): %s", spec, err, strings.TrimSpace(out)))
			}

			break
		}
	}

	return failures
}

// runWithin runs a command and answers its combined output, whether it ended, and its
// error. One that has not ended when ctx ends is killed and left to end, never waited
// for, since a process in uninterruptible sleep would hold the teardown past its bound.
func runWithin(ctx context.Context, name string, args ...string) (string, bool, error) {
	type result struct {
		out []byte
		err error
	}

	done := make(chan result, 1)
	cmd := command(ctx, name, args...)

	go func() {
		out, err := cmd.CombinedOutput()
		done <- result{out, err}
	}()

	select {
	case r := <-done:
		return string(r.out), true, r.err
	case <-ctx.Done():
		grace := time.NewTimer(2 * time.Second)
		defer grace.Stop()

		select {
		case r := <-done:
			return string(r.out), true, r.err
		case <-grace.C:
			return "", false, ctx.Err()
		}
	}
}
