//go:build linux

package retirement

import (
	"fmt"
	"strconv"
	"strings"
)

// maxLocksBytes bounds a read of /proc/locks.
const maxLocksBytes = 4 << 20

// maxCmdlineBytes bounds a holder's command line as it is said.
const maxCmdlineBytes = 512

// describeHolder says who holds the flock whose device and inode the key names
// (`MAJOR:MINOR:INODE`, as /proc/locks writes it: major and minor in hex, the
// inode in decimal), from the text of /proc/locks and the holder's command line
// read through cmdline. Could-not-tell is said as such, never as nobody: a lock
// the listing does not show was released, or taken again, between the wait's last
// try and this read (#1776).
func describeHolder(locks, key string, cmdline func(pid int) (string, error)) string {
	for line := range strings.SplitSeq(locks, "\n") {
		fields := strings.Fields(line)
		// `N: FLOCK  ADVISORY  WRITE PID DEV:INODE START END`; a waiter's line is
		// `N: -> FLOCK ...` and holds nothing.
		if len(fields) < 8 || fields[1] != "FLOCK" || fields[5] != key {
			continue
		}

		pid, err := strconv.Atoi(fields[4])
		if err != nil || pid <= 0 {
			return "a process /proc/locks names as " + strconv.Quote(fields[4])
		}

		args, err := cmdline(pid)
		if err != nil {
			return fmt.Sprintf("pid %d (its command could not be read: %v)", pid, err)
		}

		return fmt.Sprintf("pid %d (%s)", pid, args)
	}

	return "another process, which /proc/locks did not show when it was read (it may have let go since)"
}

// sayCmdline renders a process's NUL-separated command line as one bounded line.
func sayCmdline(raw []byte) string {
	args := strings.TrimRight(string(raw), "\x00")
	args = strings.ReplaceAll(args, "\x00", " ")
	args = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}

		return r
	}, args)

	if len(args) > maxCmdlineBytes {
		args = args[:maxCmdlineBytes] + "…"
	}

	if args == "" {
		return "no command line: a kernel thread, or a process exiting"
	}

	return args
}
