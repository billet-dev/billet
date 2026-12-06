//go:build linux

package realsandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
// record of its arguments would not show. It takes the next number of a count kept
// under flock in records, so the records read in the order the calls began whatever
// the clock does, and writes the call's arguments, NUL-separated, to a file named for
// it, running no call it could not record. Its child is started under setpriv's death
// signal, in the foreground with the caller's own input and signals, and proves its
// parent is still the wrapper after the signal is armed: a caller that kills the
// wrapper then kills the rbd too, as it would kill the host's rbd run directly. The
// child records its pid and start time, read and checked, before it becomes command
// (the host's rbd in the host's namespaces); the wrapper records the status it answers
// with. Both records are written whole or not at all, by a rename.
func rbdWrapperScript(records string, tools wrapperTools, command string) string {
	return `#!/bin/sh
case "${CEPH_CONF-}${CEPH_ARGS-}${CEPH_KEYRING-}${CEPH_CLUSTER-}" in ?*) exit 125 ;; esac
records=` + records + `
{
	` + tools.flock + ` 9 || exit 125
	n=0
	if [ -e "$records/seq" ]; then
		n=$(cat "$records/seq") || exit 125
	fi
	case "$n" in "" | *[!0-9]*) exit 125 ;; esac
	n=$((n + 1))
	{ printf '%s\n' "$n" >"$records/seq.new" && mv -f "$records/seq.new" "$records/seq"; } || exit 125
} 9>>"$records/seq.lock" || exit 125
r=$(mktemp "$records/call.$(printf '%012d' "$n").XXXXXXXX") || exit 125
printf '%s\0' "$@" >"$r" || { rm -f "$r"; exit 125; }
` + tools.setpriv + ` --pdeathsig KILL -- /bin/sh -c 'stat=$(cat /proc/$$/stat) || exit 125
rest=${stat##*) }
fields=$(IFS=" "; set -f; set -- $rest; [ $# -ge 20 ] && printf "%s %s" "$2" "${20}") || exit 125
[ "${fields%% *}" = "$1" ] || exit 125
start=${fields#* }
case "$start" in "" | *[!0-9]*) exit 125 ;; esac
{ printf "%s %s\n" "$$" "$start" >"$2.pid.new" && mv -f "$2.pid.new" "$2.pid"; } || exit 125
shift 2
exec ` + command + ` "$@"' rbd-call "$$" "$r" "$@"
status=$?
{ printf '%s\n' "$status" >"$r.done.new" && mv -f "$r.done.new" "$r.done"; }
exit "$status"
`
}

// wrapperTools are what the sandbox's rbd runs besides the shell's own builtins and
// coreutils: setpriv for its call's death signal, flock for its count, and nsenter for
// the host's namespaces.
type wrapperTools struct{ setpriv, flock, nsenter string }

// lookWrapperTools finds each wrapper tool where a script can name it as it is.
func lookWrapperTools() (wrapperTools, error) {
	var tools wrapperTools

	for name, at := range map[string]*string{"setpriv": &tools.setpriv, "flock": &tools.flock, "nsenter": &tools.nsenter} {
		path, err := exec.LookPath(name)
		if err != nil {
			return wrapperTools{}, fmt.Errorf("no %s on this host: %w", name, err)
		}

		if !plainPath.MatchString(path) {
			return wrapperTools{}, fmt.Errorf("%s at %q cannot be written into a script as it is", name, path)
		}

		*at = path
	}

	return tools, nil
}

// gone says nothing is at path any more, proved by its absence; a path that cannot be
// read is not.
func gone(path string) bool {
	_, err := os.Lstat(path)

	return errors.Is(err, os.ErrNotExist)
}

// recordName is an intent's name as the wrapper makes it: its count, twelve digits,
// and mktemp's eight characters.
var recordName = regexp.MustCompile(`^call\.\d{12}\.[A-Za-z0-9]{8}$`)

// readRecordedCalls is every call recorded in dir, by its intent, with every problem
// found: an intent not NUL-terminated whole, a pid or status record that is not one
// line of what the wrapper writes, a record beside no intent, or a file the wrapper
// never names so. A call with a problem, or a file that is one, is answered as a call
// not read, so a plan of these calls undoes nothing. The count, its lock and a record
// not yet renamed into place are the wrapper's working files, and not read.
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

		switch {
		case name == "seq" || name == "seq.lock" || strings.HasSuffix(name, ".new"):
		case recordName.MatchString(name):
			c, problem := readRecordedCall(dir, name)
			if problem != "" {
				problems = append(problems, problem)
				c.call = rbdCall{}
			}

			calls = append(calls, c)
		case strings.HasSuffix(name, ".pid") && recordName.MatchString(strings.TrimSuffix(name, ".pid")),
			strings.HasSuffix(name, ".done") && recordName.MatchString(strings.TrimSuffix(name, ".done")):
			if _, err := os.Lstat(filepath.Join(dir, strings.TrimSuffix(strings.TrimSuffix(name, ".pid"),
				".done"))); err != nil {
				problems = append(problems, name+": recorded beside no intent")
				calls = append(calls, recordedCall{name: name})
			}
		default:
			problems = append(problems, name+": not a record the sandbox's rbd writes")
			calls = append(calls, recordedCall{name: name})
		}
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

// undoRecordedMaps is the teardown's part for what the sandbox's rbd left: once the
// sweep has proved every process of the sandbox ended, so no call can begin or record
// anything more, the recorded calls are read once, each rbd still running is ended by
// its record, and each image the runs made and mapped is unmapped by its spec. It
// unmaps nothing, and says why, when the sweep proved nothing, a record cannot be read,
// or an rbd is not proved ended, since any of those may hide a map or a removal; an
// image the runs made and mapped is then left mapped, and that fails the test.
func undoRecordedMaps(t *testing.T, m *made, swept bool) {
	t.Helper()

	refuse := func(why string, calls []recordedCall) {
		left := slices.Sorted(maps.Keys(planUnmaps(calls).unmap))
		if len(left) > 0 {
			t.Errorf("realsandbox: %s, so nothing the runs mapped is unmapped, and %s may be left mapped", why,
				strings.Join(left, ", "))

			return
		}

		t.Logf("realsandbox: %s, so nothing the runs mapped is unmapped", why)
	}

	if !swept {
		// READ ONLY TO NAME WHAT IS LEFT: records that cannot be read name nothing.
		calls, _, err := readRecordedCalls(m.records)
		if err != nil {
			calls = nil
		}

		refuse("not every process of the sandbox was proved ended, so its rbd may still begin calls", calls)

		return
	}

	calls, problems, err := readRecordedCalls(m.records)
	if err != nil {
		t.Errorf("realsandbox: read what the sandbox's rbd recorded in %s: %v", m.records, err)

		return
	}

	for _, p := range problems {
		t.Logf("realsandbox: a record of the sandbox's rbd that is not read: %s", p)
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), recordedCallBound)
	defer cancel()

	if unended := endRecordedCalls(ctx, t, calls); len(unended) > 0 {
		refuse(fmt.Sprintf("the recorded rbds %s were not proved ended, and may map or remove after any unmap",
			strings.Join(unended, ", ")), calls)

		return
	}

	plan := planUnmaps(calls)
	if plan.refused != "" {
		refuse(plan.refused, calls)

		return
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

	for i, spec := range specs {
		u := plan.unmap[spec]

		for attempt := 1; ; attempt++ {
			args := append(slices.Clone(u.identity), "device", "unmap", spec)

			// PAST THE BOUND, nothing more is asked, and an unmap still running is left to end
			// on its own, never killed: nothing after it may hold the teardown.
			out, answered, err := runWithin(ctx, rbd, args...)
			if !answered {
				return append(failures, fmt.Sprintf("the unmap of %s, which a run made and mapped, did not answer "+
					"within %s and is left running; these are left as they are: %s", spec, bound,
					strings.Join(specs[i:], ", ")))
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

// runWithin runs a command and answers its combined output, whether it ended within
// ctx, and its error. It never kills the command: an unmap interrupted in flight can
// leave the kernel client's lock behind, and a later break of that lock blocklists
// every device of the host (2026-10-03, measured by the Ceph store). One that has not
// ended when ctx ends is left to end on its own, and not waited for.
func runWithin(ctx context.Context, name string, args ...string) (string, bool, error) {
	type result struct {
		out []byte
		err error
	}

	done := make(chan result, 1)
	cmd := command(context.WithoutCancel(ctx), name, args...)

	go func() {
		out, err := cmd.CombinedOutput()
		done <- result{out, err}
	}()

	select {
	case r := <-done:
		return string(r.out), true, r.err
	case <-ctx.Done():
		return "", false, ctx.Err()
	}
}
