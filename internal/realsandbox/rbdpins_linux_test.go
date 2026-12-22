package realsandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// EVERY CALL OF BILLET'S IN A RUN IS OF ONE CLUSTER (#2397), and a run where one is not, or where a change names
// none, is failed; a test's own calls are never taken for billet's.
func TestARunsCallsAreHeldToOneClustersMonitors(t *testing.T) {
	t.Parallel()

	call := func(own bool, args ...string) recordedCall {
		return recordedCall{name: "call.01", done: true, own: own, args: args, call: parseRBDCall(args)}
	}
	pinned := func(mons string, args ...string) []string { return append([]string{"-m", mons, "--id", "b"}, args...) }

	for name, tc := range map[string]struct {
		calls  []recordedCall
		ceph   [][]string
		failed string
		pinned int
		reads  int
	}{
		"one pin": {
			calls:  []recordedCall{call(false, pinned("a:1", "clone", "p/g@1", "c/x")...)},
			ceph:   [][]string{{"--id", "b", "mon", "dump"}, pinned("a:1", "df")},
			pinned: 2,
		},
		"two pins": {
			calls:  []recordedCall{call(false, pinned("a:1", "info", "p/g")...), call(false, pinned("b:1", "info", "p/g")...)},
			failed: "more than one set of monitors: a:1 and b:1", pinned: 2,
		},
		"rbd's pin and ceph's": {
			calls:  []recordedCall{call(false, pinned("a:1", "info", "p/g")...)},
			ceph:   [][]string{pinned("b:1", "df")},
			failed: "more than one set of monitors: a:1 and b:1", pinned: 2,
		},
		"a change under none":      {calls: []recordedCall{call(false, "trash", "rm", "c/1")}, failed: `rbd "trash" "rm"`},
		"a snapshot under none":    {calls: []recordedCall{call(false, "snap", "create", "c/x@s")}, failed: `rbd "snap" "create"`},
		"a ceph change under none": {ceph: [][]string{{"osd", "blocklist", "rm", "x"}}, failed: `ceph "osd" "blocklist"`},
		"a read under none":        {calls: []recordedCall{call(false, "ls", "c")}, reads: 1},
		"an unmap under none":      {calls: []recordedCall{call(false, "device", "unmap", "/dev/rbd1")}, reads: 1},
		"the test's own change":    {calls: []recordedCall{call(true, "rm", "c/x")}},
		"the test's own other pin": {calls: []recordedCall{call(false, pinned("a:1", "ls", "c")...), call(true, pinned("b:1", "ls", "c")...)}, pinned: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			v := judgePins(tc.calls, tc.ceph)

			if tc.failed == "" && len(v.failures) != 0 || tc.failed != "" && (len(v.failures) != 1 ||
				!strings.Contains(v.failures[0], tc.failed)) {
				t.Errorf("failures = %q, want one naming %q", v.failures, tc.failed)
			}

			if v.pinned != tc.pinned || len(v.unpinned) != tc.reads {
				t.Errorf("%d pinned and %q unpinned, want %d and %d", v.pinned, v.unpinned, tc.pinned, tc.reads)
			}
		})
	}
}

// THE TEST'S OWN RBD IS RECORDED AS THE TEST'S, AND BILLET'S AND THE CEPH'S ARE NOT: the marker comes from which
// executable ran, through the wrapper and its record.
func TestOnlyATestsOwnCallsAreMarkedItsOwn(t *testing.T) {
	t.Parallel()

	tools, err := lookWrapperTools()
	if err != nil {
		t.Skipf("the wrapper's tools: %v", err)
	}

	records, dir := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(records, cephRecords), 0o700); err != nil {
		t.Fatal(err)
	}

	rbd, ceph := filepath.Join(dir, "rbd"), filepath.Join(dir, "ceph")
	writeExecutable(t, rbd, rbdWrapperScript(records, tools, "/bin/echo"))
	writeExecutable(t, rbd+ownSuffix, ownRBDScript(rbd))
	writeExecutable(t, ceph, cephWrapperScript(records, "/bin/echo"))

	for _, argv := range [][]string{
		{rbd, "-m", "a:1", "ls", "billets"}, {Sandbox{RBD: rbd}.OwnRBD(), "ls", "the tests"}, {ceph, "-m", "a:1", "df"},
	} {
		out, err := exec.CommandContext(t.Context(), argv[0], argv[1:]...).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != strings.Join(argv[1:], " ") {
			t.Fatalf("%v answered %q, %v", argv, out, err)
		}
	}

	calls, problems, err := readRecordedCalls(records)
	if err != nil || len(problems) != 0 || len(calls) != 2 {
		t.Fatalf("records: %+v, %v, %v", calls, problems, err)
	}

	for _, c := range calls {
		if want := slices.Contains(c.args, "the tests"); c.own != want {
			t.Errorf("%q is recorded own=%t, want %t", c.args, c.own, want)
		}
	}

	asked, err := readCephCalls(filepath.Join(records, cephRecords))
	if err != nil || len(asked) != 1 || !slices.Equal(asked[0], []string{"-m", "a:1", "df"}) {
		t.Errorf("the ceph's records are %q, %v", asked, err)
	}
}

// teardownRecordsEnv names the records TestTheTeardownOfNamedRecords tears down.
const teardownRecordsEnv = "REALSANDBOX_TEST_TEARDOWN_RECORDS"

// TestTheTeardownOfNamedRecords is the run TestATeardownFailsARunThatLeftItsCluster starts and judges from
// outside, since a test cannot assert its own failure.
func TestTheTeardownOfNamedRecords(t *testing.T) {
	t.Parallel()

	records := os.Getenv(teardownRecordsEnv)
	if records == "" {
		t.Skip("run by TestATeardownFailsARunThatLeftItsCluster alone")
	}

	undoRecordedMaps(t, &made{records: records}, true)
}

// THE TEARDOWN FAILS THE RUN (#2397), not only judges it: a run of this binary whose records hold calls of two
// clusters, or a change naming none, ends failed and says so, and one of a single cluster ends well.
func TestATeardownFailsARunThatLeftItsCluster(t *testing.T) {
	t.Parallel()

	one := []string{"-m", "a:1", "ls", "c"}

	for name, tc := range map[string]struct {
		rbd, ceph []string
		says      string
	}{
		"one cluster":      {rbd: one, ceph: []string{"-m", "a:1", "df"}},
		"ceph of another":  {rbd: one, ceph: []string{"-m", "b:1", "df"}, says: "more than one set of monitors"},
		"a change of none": {rbd: []string{"rm", "c/x"}, ceph: []string{"mon", "dump"}, says: "names no monitors"},
		"a ceph not whole": {rbd: one, says: "could not be told"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			records := t.TempDir()
			writeRecord(t, records, 1, tc.rbd, 0, 0, 0)

			if err := os.Mkdir(filepath.Join(records, cephRecords), 0o700); err != nil {
				t.Fatal(err)
			}

			body := strings.Join(tc.ceph, "\x00")
			if tc.ceph != nil {
				body += "\x00"
			}

			hookFile(t, filepath.Join(records, cephRecords), "call.AbCd0001", body)

			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run", "^TestTheTeardownOfNamedRecords$")
			cmd.Env = append(os.Environ(), teardownRecordsEnv+"="+records)

			out, err := cmd.CombinedOutput()

			if failed := err != nil; failed != (tc.says != "") || !strings.Contains(string(out), tc.says) {
				t.Errorf("the run ended %v, want it failed=%t saying %q:\n%s", err, tc.says != "", tc.says, out)
			}
		})
	}
}
