//go:build linux

package realsandbox

import (
	"bytes"
	"context"
	"encoding/json"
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

// unmapBound is what every unmap of a teardown shares, its device lists included, and
// recordedCallBound what the end of the calls a timed-out run left running may take.
// With the teardown's other bounded steps (dnsmasq's 10 s, the sweep's 30 s, four of
// 15 s and the uplink's 12 s) they add up to 152 s, inside the 170 s an inner run held
// to its deadline leaves it: the three minutes of the margin that are the teardown's,
// less the inner run's 10 s WaitDelay.
const (
	unmapBound        = 30 * time.Second
	recordedCallBound = 10 * time.Second
)

// rbdWrapperScript is the sandbox's rbd. It refuses a call whose cluster the
// environment could choose (CEPH_CONF, CEPH_ARGS, CEPH_KEYRING, CEPH_CLUSTER), which a
// record of its arguments would not show. It takes the next number of a count kept
// under flock in records, so the records read in the order the calls began whatever
// the clock does, and writes the call's arguments, NUL-separated, to a file named for
// it, running no call it could not record. Its child is started under setpriv's death
// signal, in the foreground with the caller's own input, and proves its
// parent is still the wrapper after the signal is armed: a caller that kills the
// wrapper then kills the rbd too, as it would kill the host's rbd run directly. AN
// UNMAP'S CHILD HAS NO DEATH SIGNAL, and its rbd is a session of its own, so it outlives
// a killed wrapper and a signal to the caller's process group to end on its own: an
// unmap killed in flight can leave the kernel client's lock behind, and a later break of
// it blocklists every device of the host (2026-10-03, measured by the Ceph store). Any
// call with an argument that is exactly unmap is taken for one, whatever rbd makes of
// it. setsid forks nothing here, since the child leads no process group. The
// child records its pid and start time, read and checked, before it becomes command
// (the host's rbd in the host's namespaces); the wrapper records the status it answers
// with. Both records are written whole or not at all, by a rename.
func rbdWrapperScript(records string, tools wrapperTools, command string) string {
	return rbdScript(records, tools, command, "")
}

// ownRBDScript is the same rbd for a test's own calls: whose a call is is said by the script
// that ran it, in its record's name, so the two are recorded in one rename and nothing a run
// inherits can say otherwise.
func ownRBDScript(records string, tools wrapperTools, command string) string {
	return rbdScript(records, tools, command, ownMark)
}

// ownMark is in the name of a record a test's own call made, after its count, so the records
// of both sort in the order the calls began.
const ownMark = "own."

func rbdScript(records string, tools wrapperTools, command, mark string) string {
	return `#!/bin/sh
case "${CEPH_CONF+x}${CEPH_ARGS+x}${CEPH_KEYRING+x}${CEPH_CLUSTER+x}" in ?*) exit 125 ;; esac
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
tmp=$(mktemp "$records/intent.XXXXXXXX") || exit 125
r="$records/call.$(printf '%012d' "$n").` + mark + `${tmp##*.}"
{ printf '%s\0' "$@" >"$tmp" && mv -f "$tmp" "$r"; } || { rm -f "$tmp"; exit 125; }
inner='stat=$(cat /proc/$$/stat) || exit 125
rest=${stat##*) }
fields=$(IFS=" "; set -f; set -- $rest; [ $# -ge 20 ] && printf "%s %s" "$2" "${20}") || exit 125
[ "${fields%% *}" = "$1" ] || exit 125
start=${fields#* }
case "$start" in "" | *[!0-9]*) exit 125 ;; esac
{ printf "%s %s\n" "$$" "$start" >"$2.pid.new" && mv -f "$2.pid.new" "$2.pid"; } || exit 125
if [ "$3" = unmap ]; then
	shift 3
	exec ` + tools.setsid + ` -- ` + command + ` "$@"
fi
shift 3
exec ` + command + ` "$@"'
unmap=
for a; do [ "$a" = unmap ] && unmap=unmap; done
if [ -n "$unmap" ]; then
	/bin/sh -c "$inner" rbd-call "$$" "$r" unmap "$@"
else
	` + tools.setpriv + ` --pdeathsig KILL -- /bin/sh -c "$inner" rbd-call "$$" "$r" call "$@"
fi
status=$?
{ printf '%s\n' "$status" >"$r.done.new" && mv -f "$r.done.new" "$r.done"; }
exit "$status"
`
}

// cephRecords is the directory, under the rbd's records, each call of the sandbox's ceph is
// recorded in: its arguments, NUL-separated, a file a call.
const cephRecords = "ceph"

// cephWrapperScript is the sandbox's ceph: it runs no call it could not record, and takes no
// cluster from the environment, as the sandbox's rbd takes none. A record is linked into
// place, so a name mktemp gives twice never replaces an earlier call's.
func cephWrapperScript(records, host string) string {
	return `#!/bin/sh
case "${CEPH_CONF+x}${CEPH_ARGS+x}${CEPH_KEYRING+x}${CEPH_CLUSTER+x}" in ?*) exit 125 ;; esac
tmp=$(mktemp ` + records + "/" + cephRecords + `/intent.XXXXXXXX) || exit 125
{ printf '%s\0' "$@" >"$tmp" && ln "$tmp" "${tmp%/*}/call.${tmp##*.}" && rm -f "$tmp"; } || { rm -f "$tmp"; exit 125; }
exec ` + host + ` "$@"
`
}

// wrapperTools are what the sandbox's rbd runs besides the shell's own builtins and
// coreutils: setpriv for its call's death signal, setsid for an unmap's session of its
// own, flock for its count, and nsenter for the host's namespaces.
type wrapperTools struct{ setpriv, setsid, flock, nsenter string }

// lookWrapperTools finds each wrapper tool where a script can name it as it is.
func lookWrapperTools() (wrapperTools, error) {
	var tools wrapperTools

	for name, at := range map[string]*string{
		"setpriv": &tools.setpriv, "setsid": &tools.setsid, "flock": &tools.flock, "nsenter": &tools.nsenter,
	} {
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

// workingRecord says name is an intent, or a pid or status record, not yet renamed into
// place.
func workingRecord(name string) bool {
	if intentWorking.MatchString(name) {
		return true
	}

	for _, suffix := range []string{".pid.new", ".done.new"} {
		if base, ok := strings.CutSuffix(name, suffix); ok && recordName.MatchString(base) {
			return true
		}
	}

	return false
}

// intentWorking is an intent mktemp made, before its arguments are whole in it.
var intentWorking = regexp.MustCompile(`^intent\.[A-Za-z0-9]{8}$`)

// gone says nothing is at path any more, proved by its absence; a path that cannot be
// read is not.
func gone(path string) bool {
	_, err := os.Lstat(path)

	return errors.Is(err, os.ErrNotExist)
}

// recordName is an intent's name as the wrapper makes it: its count, twelve digits, ownMark
// for a test's own call, and mktemp's eight characters.
var recordName = regexp.MustCompile(`^call\.\d{12}\.(own\.)?[A-Za-z0-9]{8}$`)

// cephRecordName is a ceph call's.
var cephRecordName = regexp.MustCompile(`^call\.[A-Za-z0-9]{8}$`)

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
		case name == cephRecords && e.IsDir():
		case name == "seq" || name == "seq.lock" || name == "seq.new" || workingRecord(name):
		case recordName.MatchString(name):
			c, problem := readRecordedCall(dir, name)
			if problem != "" {
				// NAMED BY ITS RECORD ALONE: its problem is said where it is found, and its
				// arguments would read as a shape the grammar lacks.
				problems = append(problems, problem)
				c.call, c.args = rbdCall{}, nil
			}

			calls = append(calls, c)
		case strings.HasSuffix(name, ".pid") && recordName.MatchString(strings.TrimSuffix(name, ".pid")),
			strings.HasSuffix(name, ".done") && recordName.MatchString(strings.TrimSuffix(name, ".done")):
			if _, err := os.Lstat(filepath.Join(dir, strings.TrimSuffix(name, filepath.Ext(name)))); err != nil {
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
	c := recordedCall{name: name, own: strings.Contains(name, "."+ownMark)}

	raw, err := readRecord(dir, name, 1<<16)
	if err != nil {
		return c, fmt.Sprintf("%s: %v", name, err)
	}

	args, ok := splitIntent(raw)
	if !ok {
		return c, name + ": its arguments were not written whole"
	}

	c.call, c.args = parseRBDCall(args), args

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
// names, but an unmap or a call not read, which it only waits for, and answers the names
// of those not proved ended. Each is held by a pidfd
// opened before its start time is read again, so a pid reused since is never
// signalled; every one is signalled before any is waited for, so one that will not
// end holds no other up; and each is waited for, within ctx, until its whole thread
// group has gone. What it could not prove is said in the log and answered; the caller
// refuses on it.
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
			t.Logf("realsandbox: open recorded rbd %d (%s): %v", c.pid, c.name, err)

			unended = append(unended, c.name)

			continue
		}

		switch start, _, err := startTime(c.pid); {
		case err != nil:
			t.Logf("realsandbox: read recorded rbd %d's start (%s): %v", c.pid, c.name, err)

			unended = append(unended, c.name)
		case start != c.start:
			// ANOTHER PROCESS BY NOW, or none: the recorded one is gone.
		case c.call.unmaps || !c.call.understood:
			// NEVER AN UNMAP, NOR WHAT MAY BE ONE: an unmap killed in flight can blocklist
			// the host's kernel client. It is waited for, and one that does not end in time
			// is not proved ended.
			t.Logf("realsandbox: waiting for recorded rbd %d (%s), which is never killed", c.pid, c.name)

			waiting = append(waiting, held{c: c, fd: fd})

			continue
		default:
			t.Logf("realsandbox: ending recorded rbd %d (%s), which its run left running", c.pid, c.name)

			if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
				t.Logf("realsandbox: end recorded rbd %d (%s): %v", c.pid, c.name, err)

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
			t.Logf("realsandbox: wait for recorded rbds to end: %v", err)

			for _, h := range waiting {
				unended = append(unended, h.c.name)
			}

			break
		}

		var still []held

		for i, h := range waiting {
			switch {
			case fds[i].Revents&unix.POLLIN != 0:
				_ = unix.Close(h.fd)
			case fds[i].Revents&(unix.POLLERR|unix.POLLNVAL) != 0:
				t.Logf("realsandbox: recorded rbd %d (%s) could not be waited for", h.c.pid, h.c.name)

				unended = append(unended, h.c.name)
				_ = unix.Close(h.fd)
			default:
				still = append(still, h)
			}
		}

		waiting = still

		if len(waiting) > 0 && ctx.Err() != nil {
			for _, h := range waiting {
				t.Logf("realsandbox: recorded rbd %d (%s) did not end", h.c.pid, h.c.name)

				unended = append(unended, h.c.name)
			}

			break
		}
	}

	return unended
}

// decideUnmaps is what the teardown may undo of what the sandbox's rbd recorded, and why
// it may undo nothing: once the sweep has proved every process of the sandbox ended, so
// no call can begin or record anything more, the recorded calls are read once, each rbd
// still running is ended by its record (an unmap only waited for), and the calls are
// planned. Where the sweep proved nothing, a record or a call cannot be read, or an rbd
// is not proved ended, any of which may hide a map or a removal, the answer is a refusal
// and a plan of what is left; the plan is made all the same, so what it would have
// unmapped can be named.
func decideUnmaps(t *testing.T, records string, swept bool, bound time.Duration) (unmapPlan, string) {
	t.Helper()

	calls, problems, err := readRecordedCalls(records)

	switch {
	case !swept:
		// READ ONLY TO NAME WHAT IS LEFT: records that cannot be read name nothing.
		if err != nil {
			calls = nil
		}

		return planUnmaps(calls), "not every process of the sandbox was proved ended, so its rbd may still begin calls"
	case err != nil:
		return unmapPlan{}, fmt.Sprintf("what the sandbox's rbd recorded in %s could not be read: %v", records, err)
	}

	for _, p := range problems {
		t.Logf("realsandbox: a record of the sandbox's rbd that is not read: %s", p)
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), bound)
	defer cancel()

	plan := planUnmaps(calls)

	if unended := endRecordedCalls(ctx, t, calls); len(unended) > 0 {
		return plan, fmt.Sprintf("the recorded rbds %s were not proved ended, and may map or remove after any unmap",
			strings.Join(unended, ", "))
	}

	return plan, plan.refused
}

// holdToOneCluster fails the test on any call billet's client made that is not proved to
// have reached the one cluster the others did (judgePins), and logs the reads that named
// none. A record that cannot be read fails it: could-not-tell is never one cluster. ceph says
// the sandbox had one, whose records must then be there.
func holdToOneCluster(t *testing.T, records string, ceph bool) {
	t.Helper()

	calls, problems, err := readRecordedCalls(records)
	if err != nil || len(problems) > 0 {
		t.Errorf("realsandbox: whether the runs' rbd calls held to one cluster could not be told: %v %s", err,
			strings.Join(problems, "; "))
	}

	var asked [][]string

	if ceph {
		if asked, err = readCephCalls(filepath.Join(records, cephRecords)); err != nil {
			t.Errorf("realsandbox: whether the runs' ceph calls held to one cluster could not be told: %v", err)
		}
	}

	v := judgePins(calls, asked)

	for _, f := range v.failures {
		t.Errorf("realsandbox: %s", f)
	}

	for _, u := range v.unpinned {
		t.Logf("realsandbox: named no monitors: %s", u)
	}

	if v.pinned > 0 {
		t.Logf("realsandbox: %d of billet's rbd and ceph calls named the monitors %s", v.pinned,
			strings.Join(v.monitors, " and "))
	}
}

// readCephCalls is each call's arguments recorded in dir. A record not yet renamed into place
// is of a call that never ran.
func readCephCalls(dir string) ([][]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	calls := make([][]string, 0, len(entries))

	for _, e := range entries {
		if intentWorking.MatchString(e.Name()) {
			continue
		}

		if !cephRecordName.MatchString(e.Name()) {
			return calls, fmt.Errorf("%s: not a record the sandbox's ceph writes", e.Name())
		}

		raw, err := readRecord(dir, e.Name(), 1<<16)
		if err != nil {
			return calls, fmt.Errorf("%s: %w", e.Name(), err)
		}

		args, ok := splitIntent(raw)
		if !ok {
			return calls, fmt.Errorf("%s: its arguments were not written whole", e.Name())
		}

		calls = append(calls, args)
	}

	return calls, nil
}

// undoRecordedMaps is the teardown's part for what the sandbox's rbd left: what
// decideUnmaps allows is unmapped by its spec. A refusal fails the test, since it may
// leave a map of the runs' own beside a production node, and names what it leaves.
func undoRecordedMaps(t *testing.T, m *made, swept bool) {
	t.Helper()

	holdToOneCluster(t, m.records, m.ceph)

	plan, refused := decideUnmaps(t, m.records, swept, recordedCallBound)

	for _, r := range plan.report {
		t.Logf("realsandbox: left mapped, if it is: %s", r)
	}

	if refused != "" {
		left := "nothing the records name"
		if specs := slices.Sorted(maps.Keys(plan.unmap)); len(specs) > 0 {
			left = strings.Join(specs, ", ")
		}

		t.Errorf("realsandbox: %s, so nothing the runs mapped is unmapped; left mapped, if it is: %s", refused, left)

		return
	}

	if m.hostRBD == "" {
		return
	}

	for _, f := range unmapWhatTheRunsMade(t, m.hostRBD, plan, unmapBound) {
		t.Errorf("realsandbox: %s", f)
	}
}

// mappedDevices is how many of the kernel's mappings `rbd device list`, asked with the
// identity the runs mapped spec with, says are of spec, a pool's image in its default
// namespace and not a snapshot, read from its output alone, whole or not at all. Each
// row says its pool, namespace ("" for the default), name and snap ("-" for the head,
// the snapshot's name otherwise), and `rbd device unmap <spec>` releases one of the
// head's devices at a time, the first listed ("mapped more than once, unmapping
// /dev/rbdN only"), and exits 22 once none is left (Ceph 20.2.0, kernel 7.0, ubuntu-01,
// 2026-12-06).
func mappedDevices(ctx context.Context, rbd string, identity []string, spec string) (int, error) {
	r, answered := runWithin(ctx, rbd, append(slices.Clone(identity), "--format", "json", "device", "list")...)

	switch {
	case !answered:
		return 0, fmt.Errorf("the device list did not answer: %w", r.err)
	case r.err != nil:
		return 0, fmt.Errorf("the device list failed: %w (%s)", r.err, strings.TrimSpace(r.stderr))
	}

	var rows []struct {
		Pool      *string `json:"pool"`
		Namespace *string `json:"namespace"`
		Name      *string `json:"name"`
		Snap      *string `json:"snap"`
	}

	// A LIST, EVEN AN EMPTY ONE: null, or anything else, is could-not-tell, never none.
	if err := json.Unmarshal([]byte(r.stdout), &rows); err != nil {
		return 0, fmt.Errorf("the device list is not rbd's JSON: %w", err)
	}

	if rows == nil {
		return 0, errors.New("the device list is not a list")
	}

	pool, image, _ := strings.Cut(spec, "/")
	n := 0

	for _, r := range rows {
		// A ROW THAT DOES NOT SAY WHAT IT MAPS is could-not-tell, never another's.
		if r.Pool == nil || *r.Pool == "" || r.Name == nil || *r.Name == "" || r.Snap == nil || *r.Snap == "" {
			return 0, errors.New("a row of the device list does not say what it maps")
		}

		if *r.Pool == pool && *r.Name == image && (r.Namespace == nil || *r.Namespace == "") && *r.Snap == "-" {
			n++
		}
	}

	return n, nil
}

// unmapWhatTheRunsMade unmaps, through rbd (the host's, run here in the host's own
// namespaces), each image plan names, by its spec and with its last map's identity, as
// often as the kernel's table maps it and never more often than the runs mapped it: an
// unmap by spec takes whichever of its devices the kernel lists first, so a table that
// holds more of the spec than the runs mapped may hold another's, and the spec is left.
// It answers what it could not undo, and says a spec unmapped only once the table holds
// none of it. An unmap that has not answered by the bound is left running and named,
// never killed, and nothing after it is asked.
func unmapWhatTheRunsMade(t *testing.T, rbd string, plan unmapPlan, bound time.Duration) []string {
	t.Helper()

	var failures []string

	if len(plan.unmap) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), bound)
	defer cancel()

	specs := slices.Sorted(maps.Keys(plan.unmap))

	for i, spec := range specs {
		u := plan.unmap[spec]

		held, err := mappedDevices(ctx, rbd, u.identity, spec)

		switch {
		case err != nil:
			failures = append(failures, fmt.Sprintf("%s, which a run made and mapped, is left: how many devices "+
				"map it could not be told: %v", spec, err))

			continue
		case held > u.maps:
			failures = append(failures, fmt.Sprintf("%s, which the runs mapped %d times, is left: the kernel maps it "+
				"%d times, so a device of it may be another's", spec, u.maps, held))

			continue
		case held == 0:
			t.Logf("realsandbox: nothing maps %s any more, which a run made and mapped", spec)

			continue
		}

		var refused string

		for range held {
			args := append(slices.Clone(u.identity), "device", "unmap", spec)

			// PAST THE BOUND, nothing more is asked, and an unmap still running is left to end
			// on its own, never killed: nothing after it may hold the teardown.
			r, answered := runWithin(ctx, rbd, args...)
			if !answered {
				return append(failures, fmt.Sprintf("the unmap of %s, which a run made and mapped, did not answer "+
					"within %s and is left running; these are left as they are: %s", spec, bound,
					strings.Join(specs[i:], ", ")))
			}

			// A REFUSAL IS THE TABLE'S TO JUDGE: another unmapper of the same spec may have
			// taken the device since it was listed.
			if r.err != nil {
				refused = fmt.Sprintf("%v: %s", r.err, strings.TrimSpace(r.stderr))

				break
			}
		}

		// UNMAPPED ONLY ON THE TABLE'S WORD.
		switch left, err := mappedDevices(ctx, rbd, u.identity, spec); {
		case err != nil && refused != "":
			failures = append(failures, fmt.Sprintf("%s, which a run made and mapped, could not be unmapped (%s), "+
				"and whether any device of it is left could not be told: %v", spec, refused, err))
		case err != nil:
			failures = append(failures, fmt.Sprintf("%s, which a run made and mapped, was unmapped, and whether any "+
				"device of it is left could not be told: %v", spec, err))
		case left > 0 && refused != "":
			failures = append(failures, fmt.Sprintf("%s, which a run made and mapped, could not be unmapped, and is "+
				"still mapped %d times (%s)", spec, left, refused))
		case left > 0:
			failures = append(failures, fmt.Sprintf("%s, which a run made and mapped, is still mapped %d times after "+
				"%d unmaps", spec, left, held))
		default:
			t.Logf("realsandbox: unmapped %s, which a run made and left mapped %d times", spec, held)
		}
	}

	return failures
}

// commandResult is what one command a teardown ran answered: its output, and its error.
type commandResult struct {
	stdout, stderr string
	err            error
}

// runWithin runs a command and answers what it said and whether it ended within ctx.
// It never kills the command: an unmap interrupted in flight can leave the kernel
// client's lock behind, and a later break of that lock blocklists every device of the
// host (2026-10-03, measured by the Ceph store). So the command runs in a session of
// its own, out of reach of a signal to this run's process group (a person's Ctrl-C, or
// GNU timeout's), and writes into files of its own, never a pipe whose reader may be
// gone; one that has not ended when ctx ends is left to end on its own, not waited for,
// and none is started once ctx has ended.
func runWithin(ctx context.Context, name string, args ...string) (commandResult, bool) {
	if err := ctx.Err(); err != nil {
		return commandResult{err: err}, false
	}

	// UNNAMED AT ONCE, so a command left running holds the only names of them.
	output := func() (*os.File, error) {
		f, err := os.CreateTemp("", "realsandbox-rbd-")
		if err != nil {
			return nil, err
		}

		if err := os.Remove(f.Name()); err != nil {
			_ = f.Close()

			return nil, err
		}

		return f, nil
	}

	stdout, err := output()
	if err != nil {
		return commandResult{err: err}, true
	}

	stderr, err := output()
	if err != nil {
		_ = stdout.Close()

		return commandResult{err: err}, true
	}

	cmd := command(context.WithoutCancel(ctx), name, args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr

	// NO CLUSTER THE ENVIRONMENT CHOOSES, as the sandbox's rbd refuses one; an empty
	// environment is one, never the parent's.
	cmd.Env = []string{}

	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "CEPH_CONF=") && !strings.HasPrefix(kv, "CEPH_ARGS=") &&
			!strings.HasPrefix(kv, "CEPH_KEYRING=") && !strings.HasPrefix(kv, "CEPH_CLUSTER=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	done := make(chan error, 1)

	if err := cmd.Start(); err != nil {
		_ = stdout.Close()
		_ = stderr.Close()

		return commandResult{err: err}, true
	}

	go func() { done <- cmd.Wait() }()

	read := func(f *os.File) string {
		defer f.Close()

		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return ""
		}

		raw, err := io.ReadAll(io.LimitReader(f, 1<<20))
		if err != nil {
			return ""
		}

		return string(raw)
	}

	select {
	case err := <-done:
		return commandResult{stdout: read(stdout), stderr: read(stderr), err: err}, true
	case <-ctx.Done():
		// AN ANSWER THAT CAME AS THE BOUND PASSED is still an answer.
		select {
		case err := <-done:
			return commandResult{stdout: read(stdout), stderr: read(stderr), err: err}, true
		default:
		}

		_ = stdout.Close()
		_ = stderr.Close()

		return commandResult{err: ctx.Err()}, false
	}
}
