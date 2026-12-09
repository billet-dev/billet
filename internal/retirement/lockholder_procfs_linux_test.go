//go:build linux

package retirement

import (
	"errors"
	"strings"
	"testing"
)

// A LOCK'S HOLDER IS READ FROM /proc/locks BY ITS DEVICE AND INODE (#1776): the line that
// holds it, never a waiter's or another file's, names the pid, whose command is said; a pid
// whose command cannot be read, an unparsable pid and a lock no longer listed are each said
// as could-not-tell, never as nobody.
func TestALocksHolderIsNamedFromProcLocks(t *testing.T) {
	const key = "103:01:101574"

	locks := strings.Join([]string{
		"1: POSIX  ADVISORY  WRITE 77 103:01:101574 0 EOF",
		"2: FLOCK  ADVISORY  WRITE 88 103:01:999 0 EOF",
		"3: -> FLOCK  ADVISORY  WRITE 99 103:01:101574 0 EOF",
		"3: FLOCK  ADVISORY  WRITE 4242 103:01:101574 0 EOF",
		"",
	}, "\n")

	asked := 0
	cmdline := func(pid int) (string, error) {
		asked++
		if pid != 4242 {
			t.Errorf("the command of pid %d was read; only the holder's should be", pid)
		}

		return "billet local backup", nil
	}

	if got := describeHolder(locks, key, cmdline); got != "pid 4242 (billet local backup)" || asked != 1 {
		t.Errorf("the holder is %q (%d reads), want pid 4242 and its command", got, asked)
	}

	unreadable := func(int) (string, error) { return "", errors.New("no such process") }
	if got := describeHolder(locks, key, unreadable); !strings.Contains(got, "pid 4242") ||
		!strings.Contains(got, "could not be read: no such process") {
		t.Errorf("a holder whose command cannot be read is %q", got)
	}

	if got := describeHolder("1: FLOCK  ADVISORY  WRITE x 103:01:101574 0 EOF\n", key, cmdline); !strings.Contains(got, `"x"`) {
		t.Errorf("an unparsable pid is %q, want it quoted", got)
	}

	for name, listing := range map[string]string{
		"released": "2: FLOCK  ADVISORY  WRITE 88 103:01:999 0 EOF\n",
		"empty":    "",
		"waiter":   "3: -> FLOCK  ADVISORY  WRITE 99 103:01:101574 0 EOF\n",
	} {
		if got := describeHolder(listing, key, cmdline); !strings.Contains(got, "did not show") {
			t.Errorf("%s: a lock /proc/locks does not list as held is %q, want could-not-tell", name, got)
		}
	}
}

// A HOLDER'S COMMAND IS ONE BOUNDED LINE: its NUL separators spaces, control characters
// replaced, a long line cut, and an empty one said as such.
func TestAHoldersCommandIsOneBoundedLine(t *testing.T) {
	if got := sayCmdline([]byte("billet\x00local\x00backup\x00")); got != "billet local backup" {
		t.Errorf("a command line reads %q", got)
	}

	if got := sayCmdline([]byte("x\x1b[31my\x00")); got != "x?[31my" {
		t.Errorf("a control character reads %q", got)
	}

	if got := sayCmdline([]byte(strings.Repeat("a", 2*maxCmdlineBytes))); len(got) > maxCmdlineBytes+len("…") ||
		!strings.HasSuffix(got, "…") {
		t.Errorf("a long command line is %d bytes", len(got))
	}

	if got := sayCmdline(nil); !strings.Contains(got, "no command line") {
		t.Errorf("an empty command line reads %q", got)
	}
}
