//go:build linux

package retirement

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// /proc/locks WRITES A DEVICE AS THE KERNEL'S %02x:%02x:%lu: at least two hex digits each,
// wider when the number is.
func TestTheLocksKeyIsTheKernels(t *testing.T) {
	for _, c := range []struct {
		major, minor uint32
		ino          uint64
		want         string
	}{
		{259, 1, 101574, "103:01:101574"},
		{8, 1, 42, "08:01:42"},
		{0, 300, 7, "00:12c:7"},
	} {
		if got := locksKey(c.major, c.minor, c.ino); got != c.want {
			t.Errorf("locksKey(%d, %d, %d) = %q, want %q", c.major, c.minor, c.ino, got, c.want)
		}
	}
}

// A LOCK'S LOCKERS ARE THE FLOCK LINES UNDER ITS KEY EXACTLY (#1776): never a waiter's line,
// a POSIX lock's, a key that only begins or ends the same, or a pid that is not one.
func TestALocksLockersAreItsFlockLinesExactly(t *testing.T) {
	const key = "103:01:101574"

	locks := strings.Join([]string{
		"1: POSIX  ADVISORY  WRITE 77 103:01:101574 0 EOF",
		"2: FLOCK  ADVISORY  WRITE 88 103:01:1015740 0 EOF",
		"3: FLOCK  ADVISORY  WRITE 89 103:011:101574 0 EOF",
		"4: -> FLOCK  ADVISORY  WRITE 99 103:01:101574 0 EOF",
		"5: FLOCK  ADVISORY  WRITE 0 103:01:101574 0 EOF",
		"6: FLOCK  ADVISORY  WRITE -1 103:01:101574 0 EOF",
		"7: FLOCK  ADVISORY  READ  4242 103:01:101574 0 EOF",
		"8: FLOCK  ADVISORY  READ  4243 103:01:101574 0 EOF",
		"",
	}, "\n")

	got := holderPids(locks, key)
	if len(got) != 2 || got[0] != 4242 || got[1] != 4243 {
		t.Fatalf("the lockers are %v, want 4242 and 4243", got)
	}
}

// A LOCKER IS NAMED IN WORDS NO OTHER PROGRAM CAN CARRY A SECRET THROUGH: a billet by its
// subcommands up to its first flag, anything else by its task name and uid.
func TestALockerIsNamedWithoutItsArguments(t *testing.T) {
	billet := proc{exe: "/usr/bin/billet", cmdline: []byte("/usr/bin/billet\x00local\x00backup\x00--config\x00/etc/billet/billet.yaml\x00"), comm: "billet\n", uid: 0}
	if got := nameProc(7, billet); got != "pid 7 (billet local backup)" {
		t.Errorf("a billet locker is %q", got)
	}

	// A FAMILY AND A VERB AT MOST: a third bare word is an operand.
	operand := proc{exe: "/usr/bin/billet", cmdline: []byte("billet\x00sealing\x00key\x00retire\x00k1\x00"), uid: 0}
	if got := nameProc(6, operand); got != "pid 6 (billet sealing key)" {
		t.Errorf("a billet locker with operands is %q", got)
	}

	// A FLAG ENDS THE WORDS QUOTED, wherever it comes.
	flagged := proc{exe: "/usr/bin/billet", cmdline: []byte("billet\x00--token\x00abc\x00"), uid: 0}
	if got := nameProc(5, flagged); got != "pid 5 (billet)" {
		t.Errorf("a billet locker whose first word is a flag is %q", got)
	}

	other := proc{exe: "/usr/bin/some-tool", cmdline: []byte("some-tool\x00--token=s3cret\x00"), comm: "some-tool\x1b[2J\n", uid: 1000}
	got := nameProc(8, other)
	if got != "pid 8 (some-tool2J, uid 1000)" || strings.Contains(got, "s3cret") {
		t.Errorf("another program's locker is %q, want its task name and uid and none of its arguments", got)
	}

	if got := nameProc(9, proc{uid: -1}); !strings.Contains(got, "could not be read") || !strings.Contains(got, "uid could not be read") {
		t.Errorf("a locker nothing was read of is %q", got)
	}

	// A BILLET WHOSE ARGUMENTS COULD NOT BE READ is named by its task name, as any other.
	if got := nameProc(10, proc{exe: "/usr/bin/billet", comm: "billet", uid: 0}); got != "pid 10 (billet, uid 0)" {
		t.Errorf("a billet whose arguments were not read is %q", got)
	}
}

// LOCKERS ARE NAMED UP TO A FEW AND COUNTED; A LOCK NOT LISTED IS COULD-NOT-TELL WITH ITS
// CAUSES, AND A TABLE THAT WAS CUT SAYS SO.
func TestLockersAreNamedOrSaidAsCouldNotTell(t *testing.T) {
	const key = "08:01:42"

	var lines []string
	for _, pid := range []string{"11", "12", "13", "14", "15"} {
		lines = append(lines, "1: FLOCK  ADVISORY  READ  "+pid+" 08:01:42 0 EOF")
	}

	read := func(int) proc { return proc{comm: "holder", uid: 0} }

	got := describeLockers(strings.Join(lines, "\n"), false, key, read)
	if !strings.HasPrefix(got, "pid 11 (holder, uid 0), pid 12") || !strings.HasSuffix(got, "and 2 more") ||
		strings.Count(got, "pid ") != maxNamedHolders {
		t.Errorf("five lockers read %q", got)
	}

	if got := describeLockers("", false, key, read); !strings.Contains(got, "did not list under 08:01:42") ||
		!strings.Contains(got, "another pid namespace") {
		t.Errorf("a lock not listed reads %q", got)
	}

	if got := describeLockers("", true, key, read); !strings.Contains(got, "was read only that far") {
		t.Errorf("a cut table reads %q", got)
	}

	if got := describeLockers(lines[0], true, key, read); !strings.HasPrefix(got, "pid 11") ||
		!strings.Contains(got, "was read only that far") {
		t.Errorf("lockers found in a cut table read %q, want them and the cut", got)
	}
}

// A PROCFS READ SAYS WHETHER IT WAS CUT, AT EXACTLY ITS LIMIT: a file of the limit is whole,
// one byte more is cut to the limit.
func TestAProcReadSaysWhetherItWasCut(t *testing.T) {
	dir := t.TempDir()

	for _, c := range []struct {
		size int
		cut  bool
	}{{8, false}, {9, true}} {
		path := filepath.Join(dir, strconv.Itoa(c.size))
		if err := os.WriteFile(path, []byte(strings.Repeat("x", c.size)), 0o600); err != nil {
			t.Fatal(err)
		}

		body, cut, err := readProc(path, 8)
		if err != nil || cut != c.cut || len(body) != 8 {
			t.Errorf("a %d-byte file read under 8 is %d bytes, cut %t (%v); want 8, cut %t", c.size, len(body), cut, err, c.cut)
		}
	}
}

// A BACKUP IS TOLD BY ITS OWN COMMAND LINE, AND ANY DOUBT IS NO BACKUP (#1776): only a lock
// every listed locker of is a billet running `local backup` is one a converge waits out
// longer. Another billet, another program, an unread command line, a table read cut
// short and a lock nobody is listed as holding are all the ordinary wait's.
func TestOnlyALockHeldByABackupIsABackups(t *testing.T) {
	const key = "103:01:101574"

	backup := proc{exe: "/usr/bin/billet", cmdline: []byte("/usr/bin/billet\x00local\x00backup\x00--config\x00/etc/billet/billet.yaml\x00")}
	procs := map[int]proc{
		10: backup,
		11: {exe: "/usr/bin/billet", cmdline: []byte("/usr/bin/billet\x00local\x00restore\x00")},
		12: {exe: "/usr/bin/flock", cmdline: []byte("flock\x00local\x00backup\x00")},
		13: {exe: "/usr/bin/billet"},
		14: {exe: "/usr/bin/billet", cmdline: []byte("/usr/bin/billet\x00local\x00")},
		15: backup,
	}
	read := func(pid int) proc { return procs[pid] }
	line := func(n, pid int) string {
		return strconv.Itoa(n) + ": FLOCK  ADVISORY  WRITE " + strconv.Itoa(pid) + " " + key + " 0 EOF"
	}

	for _, c := range []struct {
		name  string
		locks string
		cut   bool
		want  bool
	}{
		{"a backup alone", line(1, 10), false, true},
		{"two backups", line(1, 10) + "\n" + line(2, 15), false, true},
		{"a backup and a restore", line(1, 10) + "\n" + line(2, 11), false, false},
		{"another billet", line(1, 11), false, false},
		{"another program with a backup's words", line(1, 12), false, false},
		{"a billet whose command line was not read", line(1, 13), false, false},
		{"a billet with no verb", line(1, 14), false, false},
		{"a table read cut short", line(1, 10), true, false},
		{"nobody listed", "", false, false},
	} {
		if got := lockedByBackups(c.locks, c.cut, key, read); got != c.want {
			t.Errorf("%s: a backup's is %v, want %v", c.name, got, c.want)
		}
	}
}
