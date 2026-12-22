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
		"a change under none":                 {calls: []recordedCall{call(false, "trash", "rm", "c/1")}, failed: `rbd "trash" "rm"`},
		"a snapshot under none":               {calls: []recordedCall{call(false, "snap", "create", "c/x@s")}, failed: `rbd "snap" "create"`},
		"a ceph change under none":            {ceph: [][]string{{"osd", "blocklist", "rm", "x"}}, failed: `ceph "osd" "blocklist"`},
		"a copy under none":                   {calls: []recordedCall{call(false, "copy", "p/x", "c/y")}, failed: `rbd "copy"`},
		"a rollback under none":               {calls: []recordedCall{call(false, "snap", "rollback", "c/x@s")}, failed: `rbd "snap" "rollback"`},
		"two pins in one call":                {ceph: [][]string{{"-m", "a:1", "-m", "b:1", "df"}}, failed: "cannot be read"},
		"a long spelling":                     {ceph: [][]string{{"--mon-host", "b:1", "df"}}, failed: "cannot be read"},
		"monitors that are none":              {ceph: [][]string{{"-m", "secret=x", "df"}}, failed: "cannot be read"},
		"a read by a user named for a change": {ceph: [][]string{{"--id", "map", "fsid"}}, reads: 1},
		"a read under none":                   {calls: []recordedCall{call(false, "ls", "c")}, reads: 1},
		"an unmap under none":                 {calls: []recordedCall{call(false, "device", "unmap", "/dev/rbd1")}, reads: 1},
		"the test's own change":               {calls: []recordedCall{call(true, "rm", "c/x")}},
		"the test's own other pin":            {calls: []recordedCall{call(false, pinned("a:1", "ls", "c")...), call(true, pinned("b:1", "ls", "c")...)}, pinned: 1},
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
	writeExecutable(t, rbd+ownSuffix, ownRBDScript(records, tools, "/bin/echo"))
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

// teardownCaseEnv names the case of teardownCases TestTheTeardownOfACase tears down.
const teardownCaseEnv = "REALSANDBOX_TEST_TEARDOWN_CASE"

// teardownCases are records a run left, and what its teardown must say to fail it, "" for a
// run that ends well.
var teardownCases = map[string]struct {
	rbd, ceph []string
	says      string
}{
	"one cluster":      {rbd: []string{"-m", "a:1", "ls", "c"}, ceph: []string{"-m", "a:1", "df"}},
	"ceph of another":  {rbd: []string{"-m", "a:1", "ls", "c"}, ceph: []string{"-m", "b:1", "df"}, says: "more than one set of monitors"},
	"a change of none": {rbd: []string{"rm", "c/x"}, ceph: []string{"mon", "dump"}, says: "names no monitors"},
	"a ceph not whole": {rbd: []string{"-m", "a:1", "ls", "c"}, says: "could not be told"},
}

// TestTheTeardownOfACase is the run TestATeardownFailsARunThatLeftItsCluster starts and judges from outside,
// since a test cannot assert its own failure. The records are its own, so no other run's calls are ended.
func TestTheTeardownOfACase(t *testing.T) {
	t.Parallel()

	tc, ok := teardownCases[os.Getenv(teardownCaseEnv)]
	if !ok {
		t.Skip("run by TestATeardownFailsARunThatLeftItsCluster alone")
	}

	records := t.TempDir()
	writeRecord(t, records, 1, tc.rbd, 0, 0, 0)

	if err := os.Mkdir(filepath.Join(records, cephRecords), 0o700); err != nil {
		t.Fatal(err)
	}

	body := ""
	for _, a := range tc.ceph {
		body += a + "\x00"
	}

	hookFile(t, filepath.Join(records, cephRecords), "call.AbCd0001", body)
	undoRecordedMaps(t, &made{records: records, ceph: true}, true)
}

// THE TEARDOWN FAILS THE RUN (#2397), not only judges it: a run of this binary whose records hold calls of two
// clusters, or a change naming none, ends failed and says so, and one of a single cluster ends well.
func TestATeardownFailsARunThatLeftItsCluster(t *testing.T) {
	t.Parallel()

	for name, tc := range teardownCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run", "^TestTheTeardownOfACase$", "-test.v")
			cmd.Env = append(os.Environ(), teardownCaseEnv+"="+name)

			out, err := cmd.CombinedOutput()

			if failed := err != nil; failed != (tc.says != "") || !strings.Contains(string(out), tc.says) ||
				!strings.Contains(string(out), "realsandbox:") {
				t.Errorf("the run ended %v, want it failed=%t saying %q:\n%s", err, tc.says != "", tc.says, out)
			}
		})
	}
}

// NO CALL OF EITHER rbd BEGINS ONCE THE TEARDOWN HAS: the tests' own is an executable of its own beside billet's.
func TestTheTeardownNamesBothRBDs(t *testing.T) {
	t.Parallel()

	m := &made{wrapper: "/t/rbd"}
	if got, want := m.rbds(), []string{"/t/rbd", (Sandbox{RBD: "/t/rbd"}).OwnRBD()}; !slices.Equal(got, want) {
		t.Errorf("the teardown removes %q, want %q", got, want)
	}

	if got := (&made{}).rbds(); len(got) != 0 {
		t.Errorf("a sandbox with no rbd has %q removed", got)
	}
}
