package guestcheckout

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ownJournal is a FileJournal in a directory of its own, owned by this test's user.
func ownJournal(t *testing.T) FileJournal {
	t.Helper()

	return FileJournal{Dir: filepath.Join(t.TempDir(), "barrier"), UID: uint32(os.Getuid())}
}

// A JOURNAL IS KEPT WHOLE: one never written reads idle, one stored reads back as it was, and
// one replaced leaves no staged file behind.
func TestAFileJournalReadsBackWhatItStored(t *testing.T) {
	t.Parallel()

	f := ownJournal(t)

	if j, err := f.Load(); err != nil || !reflect.DeepEqual(j, Journal{Phase: PhaseIdle}) {
		t.Fatalf("a journal never written = %+v, %v", j, err)
	}

	want := Journal{Phase: PhaseUnmounting, Attempt: attemptA, Frozen: threeCgroups, AgentEnded: true,
		HomeKnown: true, HadHome: true, HomeMount: 41,
		Ended:  []Holder{{PID: 7, User: "runner", Command: "bash", Path: "/var/lib/billet/home"}},
		HomeOp: homeOpUnmount}

	if err := f.Store(want); err != nil {
		t.Fatal(err)
	}

	if err := f.Store(want); err != nil {
		t.Fatal(err)
	}

	if j, err := f.Load(); err != nil || !reflect.DeepEqual(j, want) {
		t.Fatalf("a journal read back = %+v, %v; want %+v", j, err, want)
	}

	entries, err := os.ReadDir(f.Dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 1 || entries[0].Name() != journalFile {
		t.Errorf("a journal's directory holds %v, want the journal alone", entries)
	}

	// THE LARGEST JOURNAL ITS BOUNDS ADMIT IS ONE ITS READER READS: every cgroup at its longest
	// and doubled by JSON's escapes, every holder and every attempt beside them, so no recorded
	// freeze ever needs a write its reader would refuse. One cgroup more is refused.
	big := Journal{Phase: PhaseFrozen, Attempt: attemptA, HomeKnown: true, HadHome: true, HomeMount: 9,
		AgentEnded: true, AgentOwedKnown: true, AgentOwed: true, EndedMore: MaxCount, HomeOp: "",
		Outcome: &Report{State: Unsettled, Why: WhyHolders}}

	// EVERY OTHER PATH OF A CHARACTER HTML ESCAPING WOULD WRITE SIX TIMES OVER: the journal is
	// written with none, so its worst is a quote's two.
	for i := range maxFrozen {
		prefix := "s/" + strconv.Itoa(i) + "/"
		fill := []string{`"`, "<"}[i%2]
		big.Frozen = append(big.Frozen, Cgroup{Path: prefix + strings.Repeat(fill, maxCgroupPath-len(prefix)),
			Inode: ^uint64(0) - uint64(i)})
	}

	for i := range MaxHolders {
		long := strings.Repeat(`\`, MaxName/2)
		big.Ended = append(big.Ended, Holder{PID: maxPID - i, User: long, Command: long, Path: long})
	}

	for i := range maxDone {
		big.Done = append(big.Done, Ended{Attempt: strings.Repeat(strconv.Itoa(i%10), 32), By: EndedUnsuspended})
	}

	if err := f.Store(big); err != nil {
		t.Fatalf("the largest journal its bounds admit could not be written: %v", err)
	}

	if j, err := f.Load(); err != nil || !reflect.DeepEqual(j, big) {
		t.Fatalf("the largest journal its bounds admit read back as %v", err)
	}

	big.Frozen = append(big.Frozen, Cgroup{Path: "one/more", Inode: 1})

	if err := f.Store(big); err == nil {
		t.Error("a journal past its bounds was written")
	}

	if err := f.Store(want); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(f.Dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("a journal's directory is %v, %v; want 0700", info.Mode(), err)
	}
}

// A JOURNAL THAT IS NOT ONE THE BARRIER WRITES IS COULD-NOT-TELL, never idle: a directory
// another may enter, or that is another's, a link where the journal should be, bytes that are
// not one journal, or one naming what the barrier never would.
func TestAJournalTheBarrierWouldNotWriteIsRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f FileJournal)
	}{
		{"a directory another may enter", func(t *testing.T, f FileJournal) {
			t.Helper()

			if err := os.Chmod(f.Dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{"a directory of another owner", func(t *testing.T, f FileJournal) { t.Helper() }},
		{"a link", func(t *testing.T, f FileJournal) {
			t.Helper()

			mustRemove(t, filepath.Join(f.Dir, journalFile))

			if err := os.Symlink(filepath.Join(t.TempDir(), "elsewhere"), filepath.Join(f.Dir, journalFile)); err != nil {
				t.Fatal(err)
			}
		}},
		{"not JSON", func(t *testing.T, f FileJournal) {
			t.Helper()

			writeJournal(t, f, "phase: idle")
		}},
		{"two values", func(t *testing.T, f FileJournal) {
			t.Helper()

			writeJournal(t, f, `{"phase":"idle"}{"phase":"idle"}`)
		}},
		// GO'S DECODER MATCHES A MEMBER IN ANY CASE, and only the canonical bytes refuse it.
		{"a member named in another case", func(t *testing.T, f FileJournal) {
			t.Helper()

			writeJournal(t, f, `{"Phase":"idle"}`)
		}},
		{"a member it does not have", func(t *testing.T, f FileJournal) {
			t.Helper()

			writeJournal(t, f, `{"phase":"idle","thawed":true}`)
		}},
		// THE LAST OF EACH WOULD PASS ON ITS OWN, so only the repeat refuses these.
		{"a phase named twice", func(t *testing.T, f FileJournal) {
			t.Helper()

			writeJournal(t, f, `{"phase":"frozen","attempt":"`+attemptA+`","phase":"idle"}`)
		}},
		{"a member named twice in a cgroup", func(t *testing.T, f FileJournal) {
			t.Helper()

			writeJournal(t, f, `{"phase":"frozen","attempt":"`+attemptA+`","frozen":[{"path":"a","inode":3,"inode":4}]}`)
		}},
		{"a journal others may write", func(t *testing.T, f FileJournal) {
			t.Helper()

			if err := os.Chmod(filepath.Join(f.Dir, journalFile), 0o666); err != nil {
				t.Fatal(err)
			}
		}},
		{"a FIFO", func(t *testing.T, f FileJournal) {
			t.Helper()

			mustRemove(t, filepath.Join(f.Dir, journalFile))

			if err := syscall.Mkfifo(filepath.Join(f.Dir, journalFile), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"a phase outside the set", func(t *testing.T, f FileJournal) {
			t.Helper()

			writeJournal(t, f, `{"phase":"asleep"}`)
		}},
		{"a held guest of no attempt", func(t *testing.T, f FileJournal) {
			t.Helper()

			writeJournal(t, f, `{"phase":"frozen"}`)
		}},
		{"a cgroup above the root", func(t *testing.T, f FileJournal) {
			t.Helper()

			writeJournal(t, f, `{"phase":"frozen","attempt":"`+attemptA+`","frozen":[{"path":"../x","inode":3}]}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := ownJournal(t)
			if err := f.Store(Journal{Phase: PhaseIdle}); err != nil {
				t.Fatal(err)
			}

			tc.setup(t, f)

			if tc.name == "a directory of another owner" {
				f.UID++
			}

			if j, err := f.Load(); err == nil {
				t.Errorf("%s read as %+v", tc.name, j)
			}
		})
	}
}

func writeJournal(t *testing.T, f FileJournal, raw string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(f.Dir, journalFile), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustRemove(t *testing.T, path string) {
	t.Helper()

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

// A CGROUP'S PATH IS A PLAIN PATH BENEATH THE ROOT.
func TestACgroupsPathIsBeneathTheRoot(t *testing.T) {
	t.Parallel()

	for path, ok := range map[string]bool{
		"user.slice": true, "system.slice/docker-1.scope": true, "": false, "/user.slice": false,
		"user.slice/": false, "a//b": false, "a/../b": false, "./a": false, "..": false, "a/\x00": false,
	} {
		if cgroupPath(path) != ok {
			t.Errorf("cgroupPath(%q) = %t, want %t", path, !ok, ok)
		}
	}
}

// A BARRIER REQUEST IS ITS WORD, ITS ATTEMPT AND NOTHING ELSE but a suspend's end-holders or a
// wake's time, written as the typed calls write them.
func TestABarrierRequestIsReadExactly(t *testing.T) {
	t.Parallel()

	for line, ok := range map[string]bool{
		"suspend " + attemptA:                            true,
		"suspend " + attemptA + " end-holders":           true,
		"wake " + attemptA + " 1764849600000000000":      true,
		"unsuspend " + attemptA + " 1764849600000000000": true,
		"suspend":                                   false,
		"suspend " + strings.ToUpper(attemptA):      false,
		"suspend " + attemptA[:31]:                  false,
		"suspend " + attemptA + " end":              false,
		"suspend " + attemptA + "  end-holders":     false,
		"wake " + attemptA:                          false,
		"wake " + attemptA + " 0":                   false,
		"wake " + attemptA + " 01764849600":         false,
		"wake " + attemptA + " 1764849600 x":        false,
		"unsuspend " + attemptA + " end-holders":    false,
		"settle " + attemptA:                        false,
		"suspend " + attemptA + " end-holders more": false,
	} {
		if _, got := parseBarrierRequest(line); got != ok {
			t.Errorf("parseBarrierRequest(%q) = %t, want %t", line, got, ok)
		}
	}
}

// THE TYPED CALLS REACH THE BARRIER AS WRITTEN: a suspend's end-holders and a wake's time
// arrive as they were asked, over the service's own exchange.
func TestTheTypedCallsReachTheBarrier(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	g.home.holders = []Holder{{PID: 9, User: "runner", Command: "sleep", Path: "/var/lib/billet/home"}}

	exchange := func(fn func(io.ReadWriter) (Report, error)) Report {
		t.Helper()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		conn, _ := serve(t, ctx, g.srv)
		defer conn.Close()

		got, err := fn(conn)
		if err != nil {
			t.Fatal(err)
		}

		return got
	}

	got := exchange(func(c io.ReadWriter) (Report, error) { return Suspend(c, attemptA, true, false) })
	if got.State != Suspended || len(got.Holders) != 1 || got.Holders[0].PID != 9 ||
		!strings.Contains(g.agent.acts(), "end-holders") {
		t.Fatalf("Suspend with end-holders = %+v, did %s", got, g.agent.acts())
	}

	late := guestNow.Add(time.Hour)

	g.home.mounted = true

	got = exchange(func(c io.ReadWriter) (Report, error) { return Wake(c, attemptA, late) })
	// THE NODE'S TIME ADVANCED BY WHAT PASSED IN THE GUEST SINCE THE REQUEST WAS READ.
	if got.State != Woken || len(g.clocked) != 1 || !g.clocked[0].After(late) || g.clocked[0].Sub(late) > time.Second {
		t.Fatalf("Wake = %+v, set the clock to %v", got, g.clocked)
	}

	// AN UNSUSPEND OF AN ATTEMPT ITS WAKE RELEASED is not its to answer.
	got = exchange(func(c io.ReadWriter) (Report, error) { return Unsuspend(c, attemptA, late) })
	if !reflect.DeepEqual(got, unsettled(WhyBarrier)) {
		t.Fatalf("Unsuspend of an attempt a wake released = %+v", got)
	}

	if _, err := Suspend(nil, "not-an-attempt", false, false); err == nil {
		t.Error("Suspend wrote an attempt the guest would not read")
	}
}

// A PRIVATE DIRECTORY CLOSES ITSELF ALONE: a missing directory above it is made open to
// traverse, as /run/billet must stay for the workspace's account, and an existing one is
// left as it is.
func TestAPrivateDirectoryClosesItselfAlone(t *testing.T) {
	t.Parallel()

	run := filepath.Join(t.TempDir(), "run", "billet")
	dir := filepath.Join(run, "barrier")

	if err := PrivateDir(dir); err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]os.FileMode{run: 0o755, dir: 0o700} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Errorf("%s = %v, %v; want %v", path, info.Mode().Perm(), err, want)
		}
	}

	if err := PrivateDir(dir); err != nil {
		t.Errorf("a private directory made again: %v", err)
	}

	// A TRAILING SLASH NAMES THE SAME DIRECTORY, never one open to traverse.
	other := filepath.Join(t.TempDir(), "barrier") + "/"
	if err := PrivateDir(other); err != nil {
		t.Fatal(err)
	}

	if info, err := os.Stat(other); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("a private directory named with a trailing slash is %v, %v", info.Mode().Perm(), err)
	}
}
