package host

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
)

// The inventory a host last applied (#1651). These tests set the guard's package seams
// (upgradeRoot, guardNow) through newGuardFixture and are NOT parallel.

const (
	commitA = "0123456789abcdef0123456789abcdef01234567"
	commitB = "fedcba9876543210fedcba9876543210fedcba98"
)

// inventoryRun runs `billet converge-guard inventory` with args, answering what it
// printed, decoded, and its error.
func inventoryRun(t *testing.T, args ...string) (inventoryAnswer, error) {
	t.Helper()

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out, Stdin: strings.NewReader(""), Getenv: os.Getenv}
	err := ConvergeGuard(t.Context(), env, append([]string{"inventory"}, args...))

	var answer inventoryAnswer
	if out.Len() > 0 {
		if decodeErr := json.Unmarshal(out.Bytes(), &answer); decodeErr != nil {
			t.Fatalf("inventory %v printed %q, which is not its answer: %v", args, out.String(), decodeErr)
		}
	}

	return answer, err
}

func (f *guardFixture) inventoryPath() string { return filepath.Join(f.root, inventoryRecordName) }

// A CONVERGE IS JUDGED AGAINST THE INVENTORY THE HOST LAST APPLIED: none recorded and a
// newer or an equal revision go on, a strictly older one is refused naming both, unless
// the operator says so; none supplied goes on and is said.
func TestAnInventoryIsJudgedAgainstTheLastOneApplied(t *testing.T) {
	f := newGuardFixture(t)

	// NO ROOT AT ALL is no record, never could-not-tell.
	if a, err := inventoryRun(t, "judge", "--revision", "100"); err != nil || a.Verdict != inventoryNone {
		t.Fatalf("a host with no upgrade root answered %+v, %v; want none", a, err)
	}

	mustHold(t, "ci-1")

	id := f.record(t).ID
	if a, err := inventoryRun(t, "record", "--revision", "100", "--commit", commitA, "--expect-id", id); err != nil ||
		a.Verdict != inventoryRecorded {
		t.Fatalf("recording answered %+v, %v", a, err)
	}

	rec, ok, err := readInventory()
	if err != nil || !ok || rec.Revision != 100 || rec.Commit != commitA || rec.Holder != "ci-1" ||
		rec.RecordedAt != "2026-09-09T12:00:00Z" {
		t.Fatalf("the record is %+v, %v, %v", rec, ok, err)
	}

	for _, c := range []struct {
		args    []string
		verdict string
		refused bool
	}{
		{[]string{"--revision", "101"}, inventoryNewer, false},
		{[]string{"--revision", "100"}, inventoryEqual, false},
		{[]string{"--revision", "99", "--commit", commitB}, inventoryOlder, true},
		{[]string{"--revision", "99", "--allow-older"}, inventoryOlderAllowed, false},
		{nil, inventoryUnsupplied, false},
	} {
		a, err := inventoryRun(t, append([]string{"judge"}, c.args...)...)
		if a.Verdict != c.verdict || (err != nil) != c.refused || (c.refused && !errors.Is(err, errInventoryRefused)) {
			t.Errorf("judge %v answered %+v, %v; want %s, refused %v", c.args, a, err, c.verdict, c.refused)
		}

		if c.refused && (!strings.Contains(a.Reason, "revision 99") || !strings.Contains(a.Reason, "revision 100") ||
			!strings.Contains(a.Reason, commitA)) {
			t.Errorf("a refusal does not name both inventories: %q", a.Reason)
		}

		if a.Recorded == nil || a.Recorded.Revision != 100 {
			t.Errorf("judge %v did not answer the record: %+v", c.args, a.Recorded)
		}
	}
}

// A RECORD THAT CANNOT BE READ REFUSES THE CONVERGE, WHATEVER IT SUPPLIED, AND IS NEVER
// WRITTEN OVER BUT ON THE OPERATOR'S WORD: one that is not a record, names a member billet
// never writes, holds a second value, can be written by another account, or is a link.
func TestAnUnreadableInventoryRecordRefusesAndIsWrittenOverOnlyOnTheOperatorsWord(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, path string)
	}{
		{"not a record", func(t *testing.T, path string) {
			t.Helper()
			writeInventoryFixture(t, path, "{", 0o600)
		}},
		{"a member billet never writes", func(t *testing.T, path string) {
			t.Helper()

			writeInventoryFixture(t, path, `{"schema":1,"revision":100,"recorded_at":"2026-09-09T12:00:00Z","holder":"ci-1",`+
				`"extra":true}`, 0o600)
		}},
		{"a second value", func(t *testing.T, path string) {
			t.Helper()

			writeInventoryFixture(t, path, `{"schema":1,"revision":100,"recorded_at":"2026-09-09T12:00:00Z","holder":"ci-1"}{}`, 0o600)
		}},
		{"no revision", func(t *testing.T, path string) {
			t.Helper()

			writeInventoryFixture(t, path, `{"schema":1,"revision":0,"recorded_at":"2026-09-09T12:00:00Z","holder":"ci-1"}`, 0o600)
		}},
		{"writable by others", func(t *testing.T, path string) {
			t.Helper()

			writeInventoryFixture(t, path, `{"schema":1,"revision":100,"recorded_at":"2026-09-09T12:00:00Z","holder":"ci-1"}`, 0o600)

			if err := os.Chmod(path, 0o666); err != nil {
				t.Fatal(err)
			}
		}},
		{"a link", func(t *testing.T, path string) {
			t.Helper()

			target := filepath.Join(t.TempDir(), "elsewhere.json")
			writeInventoryFixture(t, target, `{"schema":1,"revision":100,"recorded_at":"2026-09-09T12:00:00Z","holder":"ci-1"}`, 0o600)

			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newGuardFixture(t)
			mustHold(t, "ci-1")
			c.setup(t, f.inventoryPath())

			before := fileIdentityOf(t, f.inventoryPath())

			for _, args := range [][]string{{"judge", "--revision", "200"}, {"judge"}} {
				if a, err := inventoryRun(t, args...); a.Verdict != inventoryUnreadable ||
					!errors.Is(err, errInventoryRefused) {
					t.Errorf("%v over a record that cannot be read answered %+v, %v", args, a, err)
				}
			}

			if a, err := inventoryRun(t, "judge", "--revision", "200", "--allow-older"); err != nil ||
				a.Verdict != inventoryUnreadableAllowed {
				t.Errorf("the override answered %+v, %v", a, err)
			}

			id := f.record(t).ID
			if _, err := inventoryRun(t, "record", "--revision", "200", "--expect-id", id); !errors.Is(err,
				errInventoryRefused) {
				t.Errorf("recording over a record that cannot be read answered %v", err)
			}

			if after := fileIdentityOf(t, f.inventoryPath()); after != before {
				t.Error("a record that cannot be read was written over without the override")
			}

			if a, err := inventoryRun(t, "record", "--revision", "200", "--expect-id", id, "--allow-older"); err != nil ||
				a.Verdict != inventoryRecorded {
				t.Fatalf("recording with the override answered %+v, %v", a, err)
			}

			if rec, ok, err := readInventory(); err != nil || !ok || rec.Revision != 200 {
				t.Errorf("after the override the record is %+v, %v, %v", rec, ok, err)
			}
		})
	}
}

// ONLY THE CONVERGE HOLDING THE GUARD RECORDS, and never an older inventory than the one
// recorded but on the operator's word: no guard, another guard's id, an older revision,
// none, and an id that is not one each record nothing.
func TestOnlyTheConvergeHoldingTheGuardRecordsAndNeverBackwards(t *testing.T) {
	f := newGuardFixture(t)

	if _, err := inventoryRun(t, "record", "--revision", "100", "--expect-id", strings.Repeat("a", 32)); err == nil ||
		!strings.Contains(err.Error(), "only by the converge holding this host's guard") {
		t.Fatalf("an inventory with no guard held answered %v, want the refusal that names the guard", err)
	}

	if _, err := os.Lstat(f.inventoryPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused record left %s: %v", f.inventoryPath(), err)
	}

	mustHold(t, "ci-1")

	id := f.record(t).ID

	if _, err := inventoryRun(t, "record", "--revision", "100", "--expect-id", strings.Repeat("b", 32)); err == nil ||
		!strings.Contains(err.Error(), "not this converge's") {
		t.Fatalf("another guard's id recorded: %v", err)
	}

	if _, err := inventoryRun(t, "record", "--revision", "100", "--expect-id", id); err != nil {
		t.Fatal(err)
	}

	before := fileIdentityOf(t, f.inventoryPath())

	for _, c := range []struct {
		args []string
		why  string
	}{
		{[]string{"--revision", "99", "--expect-id", id}, "older than the one this host last applied"},
		{[]string{"--expect-id", id}, "--revision is required"},
		{[]string{"--revision", "101", "--expect-id", "nothex"}, "--expect-id is required"},
		{[]string{"--revision", "101"}, "--expect-id is required"},
		{[]string{"--revision", "-1", "--expect-id", id}, "is no revision"},
		{[]string{"--revision", "101", "--commit", "ABC", "--expect-id", id}, "not a commit id"},
	} {
		if _, err := inventoryRun(t, append([]string{"record"}, c.args...)...); err == nil ||
			!strings.Contains(err.Error(), c.why) {
			t.Errorf("record %v answered %v, want the refusal %q", c.args, err, c.why)
		}
	}

	// THE SAME INVENTORY AGAIN leaves the record as it is, and so does one naming no commit
	// over a record that names one, which keeps it.
	for _, args := range [][]string{{"--revision", "100", "--expect-id", id}} {
		if a, err := inventoryRun(t, append([]string{"record"}, args...)...); err != nil ||
			a.Verdict != inventoryUnchanged {
			t.Errorf("the same inventory again answered %+v, %v; want unchanged", a, err)
		}
	}

	if after := fileIdentityOf(t, f.inventoryPath()); after != before {
		t.Error("the same inventory again rewrote the record")
	}

	if _, err := inventoryRun(t, "record", "--revision", "150", "--commit", commitA, "--expect-id", id); err != nil {
		t.Fatal(err)
	}

	if a, err := inventoryRun(t, "record", "--revision", "150", "--expect-id", id); err != nil ||
		a.Verdict != inventoryUnchanged || a.Recorded.Commit != commitA {
		t.Errorf("the same revision naming no commit answered %+v, %v; want unchanged, its commit kept", a, err)
	}

	before = fileIdentityOf(t, f.inventoryPath())

	if after := fileIdentityOf(t, f.inventoryPath()); after != before {
		t.Error("a refused record changed the one recorded")
	}

	if a, err := inventoryRun(t, "record", "--revision", "99", "--expect-id", id, "--allow-older"); err != nil ||
		a.Verdict != inventoryRecorded || a.Recorded.Revision != 99 {
		t.Errorf("an older inventory on the operator's word answered %+v, %v", a, err)
	}
}

// A GUARD A RETIREMENT HOLDS DEFERS THE RECORD, and one whose record cannot be read
// records nothing: whether this converge holds it cannot be told.
func TestARetirementsOrAnUnreadableGuardRecordsNothing(t *testing.T) {
	f := newGuardFixture(t)
	mustHold(t, "ci-1")

	rec := f.record(t)
	rec.Transition = &guardTransition{Kind: transitionRetirement, ID: strings.Repeat("c", 32)}

	body, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}

	guard := filepath.Join(f.active(), guardRecordName)
	writeInventoryFixture(t, guard, string(body), 0o600)

	if a, err := inventoryRun(t, "record", "--revision", "100", "--expect-id", rec.ID); err != nil ||
		a.Verdict != inventoryDeferred {
		t.Errorf("a retirement's guard answered %+v, %v; want deferred", a, err)
	}

	if _, err := os.Lstat(f.inventoryPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a retirement's guard left a record: %v", err)
	}

	writeInventoryFixture(t, guard, "{", 0o600)

	if _, err := inventoryRun(t, "record", "--revision", "100", "--expect-id", rec.ID); err == nil ||
		!strings.Contains(err.Error(), "cannot be told") {
		t.Errorf("a guard whose record cannot be read answered %v", err)
	}

	if _, err := os.Lstat(f.inventoryPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a guard whose record cannot be read left a record: %v", err)
	}
}

// A JUDGE CREATES NOTHING, and its flags are held as a record's are.
func TestAJudgeCreatesNothingAndRefusesWhatIsNoRevision(t *testing.T) {
	f := newGuardFixture(t)

	if _, err := inventoryRun(t, "judge", "--revision", "100"); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Lstat(f.root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a judge made the upgrade root: %v", err)
	}

	for _, c := range []struct {
		args []string
		why  string
	}{
		{[]string{"--commit", commitA}, "there is none"},
		{[]string{"--revision", "-5"}, "is no revision"},
		{[]string{"--revision", "100", "--commit", "abc"}, "not a commit id"},
	} {
		if _, err := inventoryRun(t, append([]string{"judge"}, c.args...)...); err == nil ||
			!strings.Contains(err.Error(), c.why) {
			t.Errorf("judge %v answered %v, want %q", c.args, err, c.why)
		}
	}
}

// A TEMPORARY A CRASH LEFT IS REPLACED ONLY WHEN IT IS INSIDE THE TRUST BOUNDARY WITH ONE
// NAME: a second name is another file's inode, never truncated or written through.
func TestAnInventoryTemporaryACrashLeftIsJudgedBeforeItIsReplaced(t *testing.T) {
	f := newGuardFixture(t)
	mustHold(t, "ci-1")

	id := f.record(t).ID
	tmp := filepath.Join(f.root, inventoryTmpName)

	writeInventoryFixture(t, tmp, "half a record", 0o600)

	if _, err := inventoryRun(t, "record", "--revision", "100", "--expect-id", id); err != nil {
		t.Fatalf("a temporary a crash left stopped the record: %v", err)
	}

	if _, err := os.Lstat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the temporary is still there after the record: %v", err)
	}

	other := filepath.Join(f.root, "other")
	writeInventoryFixture(t, other, "someone else's", 0o600)

	if err := os.Link(other, tmp); err != nil {
		t.Fatal(err)
	}

	if _, err := inventoryRun(t, "record", "--revision", "101", "--expect-id", id); !errors.Is(err, errTrustBoundary) {
		t.Errorf("a temporary with a second name answered %v", err)
	}

	if body, err := os.ReadFile(other); err != nil || string(body) != "someone else's" {
		t.Errorf("the other name's file is %q, %v", body, err)
	}

	// ONE ANOTHER ACCOUNT COULD WRITE is outside the trust boundary, and left as it is.
	if err := os.Remove(tmp); err != nil {
		t.Fatal(err)
	}

	writeInventoryFixture(t, tmp, "anyone's", 0o666)

	if _, err := inventoryRun(t, "record", "--revision", "101", "--expect-id", id); !errors.Is(err, errTrustBoundary) {
		t.Errorf("a temporary another account could write answered %v", err)
	}

	if body, err := os.ReadFile(tmp); err != nil || string(body) != "anyone's" {
		t.Errorf("a temporary another account could write is now %q, %v", body, err)
	}
}

// BILLET CHECK AND RELEASE INSPECT SAY THE RECORD: none says nothing and is null, a
// record is its revision and commit, and one that cannot be read is a warning and an
// unknown with its reason, never none.
func TestTheInventoryRecordIsShownByCheckAndInspect(t *testing.T) {
	f := newGuardFixture(t)

	show := func() (string, string) {
		var out bytes.Buffer

		checkInventory(cli.Env{Stdout: &out, Stderr: &out, Getenv: os.Getenv})

		body, err := json.Marshal(inspectInventory())
		if err != nil {
			t.Fatal(err)
		}

		return out.String(), string(body)
	}

	if line, inspect := show(); line != "" || inspect != "null" {
		t.Errorf("no record shows %q and %s", line, inspect)
	}

	mustHold(t, "ci-1")

	if _, err := inventoryRun(t, "record", "--revision", "100", "--commit", commitA, "--expect-id",
		f.record(t).ID); err != nil {
		t.Fatal(err)
	}

	if line, inspect := show(); !strings.Contains(line, "inventory revision 100, commit "+commitA+" applied") ||
		!strings.Contains(inspect, `"revision":100`) {
		t.Errorf("a record shows %q and %s", line, inspect)
	}

	writeInventoryFixture(t, f.inventoryPath(), "{", 0o600)

	if line, inspect := show(); !strings.Contains(line, "WARNING") || !strings.Contains(inspect, `"unknown"`) {
		t.Errorf("a record that cannot be read shows %q and %s", line, inspect)
	}
}

// writeInventoryFixture replaces path with body at mode, as an account other than billet's commands could
// have left it.
func writeInventoryFixture(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()

	_ = os.Remove(path)

	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}
