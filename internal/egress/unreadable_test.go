package egress

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// SCHEMAS 1 AND 2 ARE READ AS STRICTLY AS 3 (#1468): a key named twice, in another case, as null or not
// one the record has is a file no billet wrote, which encoding/json would read one way, so it is refused
// as unreadable; and every record billet writes for them still reads.
func TestEverySchemaIsReadStrictly(t *testing.T) {
	t.Parallel()

	written := map[string]string{
		"schema 1": `{"schema":1,"key":"` + guestKey + `","interface":"` + guestTap + `","kind":"bridge-port",` +
			`"network":"billet0","listed":true,"allow":["example.com"],"mark":2984706053}`,
		"schema 2": `{"schema":2,"key":"` + guestKey + `","interface":"bw-7","kind":"routed","network":"bw-7",` +
			`"listed":true,"allow":["example.com"],"mark":2984706053,"gateway":"10.200.0.1/30",` +
			`"upstream":"10.0.0.1:53"}`,
	}

	for schema, good := range written {
		if _, err := parseRecord([]byte(good), guestKey); err != nil {
			t.Fatalf("%s: a record billet writes was refused: %v", schema, err)
		}

		for name, c := range map[string]struct{ edit, want string }{
			"twice":        {`"listed":true,"listed":true`, `names "listed" twice`},
			"another case": {`"Listed":true`, `a field "Listed" it does not have`},
			"a null":       {`"listed":true,"allow":null`, `names "allow" as null`},
			"no such key":  {`"listed":true,"lsted":false`, `a field "lsted" it does not have`},
		} {
			bad := strings.Replace(good, `"listed":true`, c.edit, 1)
			if bad == good {
				t.Fatalf("%s, %s: the record has changed, so this edit tests nothing", schema, name)
			}

			_, err := parseRecord([]byte(bad), guestKey)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s, %s: answered %v, want refused saying %q", schema, name, err, c.want)
			}

			if _, err := readRecordBytes(t, bad); !errors.Is(err, errRecordUnparsable) {
				t.Errorf("%s, %s: read from a file answered %v, want a record this node does not write", schema,
					name, err)
			}
		}
	}

	// THE LAST OF TWO WOULD HAVE READ AS OPEN: refused, it is no permission to hand the guest's rules back.
	twice := strings.Replace(written["schema 1"], `"listed":true`, `"listed":true,"listed":false`, 1)
	if _, err := parseRecord([]byte(twice), guestKey); err == nil {
		t.Fatal("a schema 1 record naming listed true then false read as one")
	}
}

// readRecordBytes writes data as a guest's record in a directory of its own and reads it as recovery does.
func readRecordBytes(t *testing.T, data string) (attachmentFile, error) {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, guestKey+recordSuffix), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	return readRecord(dir, guestKey)
}

// A GONE GUEST WHOSE RULES AN EARLIER PROCESS LEFT, AND WHOSE RECORD IS THERE AND CANNOT BE READ, HAS BOTH
// TAKEN OFF (#1489): the record is this node's, which only it writes in its own state directory, so it is
// the proof found rules need; one that is not there waits for its name's reuse or its owner.
func TestAGoneGuestWhoseRecordCannotBeReadHasItsRulesTakenOff(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name    string
		record  bool
		removed bool
	}{
		{"its record there and unreadable", true, true},
		{"no record at all", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			aFoundGuest(f, 0xb1e70009)

			h := aHost(t, f)
			if c.record {
				if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
					t.Fatal(err)
				}

				if err := os.WriteFile(filepath.Join(h.stateDir, guestKey+recordSuffix), []byte("not a record"),
					0o600); err != nil {
					t.Fatal(err)
				}
			}

			h.Prepare(t.Context())

			before := len(f.allScripts())

			h.Reconcile(t.Context(), map[string]bool{})

			removed := slices.ContainsFunc(f.allScripts()[before:], func(s string) bool {
				return strings.Contains(s, "delete chain bridge billet_egress job_"+guestKey)
			})
			if removed != c.removed {
				t.Fatalf("its rules taken off %t, want %t", removed, c.removed)
			}

			_, statErr := os.Stat(filepath.Join(h.stateDir, guestKey+recordSuffix))
			if c.record && !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("the unreadable record of a guest that has gone stayed: %v", statErr)
			}

			if _, found := h.foundOnStart[guestKey]; found == c.removed {
				t.Fatalf("still booked as found: %t, want %t", found, !c.removed)
			}
		})
	}
}

// A RUNNING GUEST WITH NO RULES AND A RECORD THAT CANNOT BE READ IS CLOSED ON THE INTERFACE ITS INVENTORY
// NAMES (#1483): nothing can say it was not a list, a full workspace's among them. Booked first, its drop
// proved by its verdicts at the next sweep, its job owed no end since nothing says its rules were a
// list's, and its rules and record taken off once it has gone. Without a name, or on one another guest
// holds, nothing is written.
func TestARunningGuestWithNoRulesAndAnUnreadableRecordIsClosedWhereItsInventoryNames(t *testing.T) {
	t.Parallel()

	unreadable := func(t *testing.T, h *Host) {
		t.Helper()

		if err := os.WriteFile(filepath.Join(h.stateDir, guestKey+recordSuffix), []byte("not a record"),
			0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, c := range []struct {
		name  string
		named Running
		table string
	}{
		{"a bridge port", Running{Interface: guestTap, Kind: BridgePort}, bridgeTable},
		{"a workspace", Running{Interface: "bw-7", Kind: Routed}, routedTable},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := preparedHost(t, f)

			if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
				t.Fatal(err)
			}

			unreadable(t, h)
			closedTables(t, f, c.named.Interface)

			h.ReconcileNamed(t.Context(), map[string]bool{guestKey: true}, map[string]Running{guestKey: c.named})

			a := h.live[guestKey]
			if a == nil || !a.lost || !a.unknown || a.unproved {
				t.Fatalf("the guest is not lost, of unknown policy, on its own record: %+v", a)
			}

			if n := closesWritten(f, c.table, c.named.Interface); n != 1 {
				t.Fatalf("its drop was written %d times on %s, want once", n, c.named.Interface)
			}

			if got := h.Ending(); len(got) != 0 {
				t.Fatalf("Ending() = %v for a guest nothing says had a list", got)
			}

			// PROVED BY ITS VERDICTS, IT IS LEFT AS IT IS.
			h.ReconcileNamed(t.Context(), map[string]bool{guestKey: true}, map[string]Running{guestKey: c.named})

			if n := closesWritten(f, c.table, c.named.Interface); n != 1 {
				t.Fatalf("a drop its verdicts prove was written again: %d", n)
			}

			// GONE: its rules and its record come off.
			h.ReconcileNamed(t.Context(), map[string]bool{}, map[string]Running{})

			if _, held := h.live[guestKey]; held {
				t.Fatal("a closed guest that has gone is still booked")
			}

			if _, err := os.Stat(filepath.Join(h.stateDir, guestKey+recordSuffix)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the record of a guest that has gone stayed: %v", err)
			}

			if !slices.ContainsFunc(f.allScripts(), func(s string) bool {
				return strings.Contains(s, "delete chain "+c.table+" job_"+guestKey)
			}) {
				t.Fatal("the rules of a closed guest that has gone were not taken off")
			}
		})
	}

	t.Run("nothing names its interface", func(t *testing.T) {
		t.Parallel()

		f := newFakeNft()
		h := preparedHost(t, f)

		if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
			t.Fatal(err)
		}

		unreadable(t, h)

		before := len(f.allScripts())

		h.ReconcileNamed(t.Context(), map[string]bool{guestKey: true}, map[string]Running{})

		if got := f.allScripts()[before:]; len(got) != 0 {
			t.Fatalf("something was written for a guest nothing names an interface of: %q", got)
		}

		if _, held := h.live[guestKey]; held {
			t.Fatal("a guest nothing names an interface of was booked")
		}
	})

	t.Run("another guest holds the interface named", func(t *testing.T) {
		t.Parallel()

		f := newFakeNft()
		h := preparedHost(t, f)

		other := Attachment{Key: "billet-other", Interface: guestTap, Network: "billet0", Kind: BridgePort, Made: true}
		if err := h.Attach(t.Context(), other, listed(t, "example.com")); err != nil {
			t.Fatal(err)
		}

		unreadable(t, h)

		before := len(f.allScripts())

		h.ReconcileNamed(t.Context(), map[string]bool{guestKey: true, "billet-other": true},
			map[string]Running{guestKey: {Interface: guestTap, Kind: BridgePort}})

		if slices.ContainsFunc(f.allScripts()[before:], func(s string) bool {
			return strings.Contains(s, "job_"+guestKey+" drop")
		}) {
			t.Fatal("a guest was closed on an interface another guest holds")
		}

		if h.byIface[guestTap] != "billet-other" {
			t.Fatalf("the interface is booked to %q, want the guest that holds it", h.byIface[guestTap])
		}
	})
}
