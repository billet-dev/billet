//go:build linux

package retirement

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// maxLocksBytes bounds a read of /proc/locks; a longer table is said to be cut.
const maxLocksBytes = 4 << 20

// maxNamedHolders is how many of a lock's holders are named; the rest are counted.
const maxNamedHolders = 3

// locksKey is how /proc/locks writes a file's device and inode: major and minor in
// hex, at least two digits each, and the inode in decimal (the kernel's
// `%02x:%02x:%lu`; measured on billet-testenv, kernel 7.0, 2026-12-09).
func locksKey(major, minor uint32, ino uint64) string {
	return fmt.Sprintf("%02x:%02x:%d", major, minor, ino)
}

// holderPids are the pids /proc/locks lists as holding a flock on the file key
// names, never a waiter's (`N: -> FLOCK ...`), a POSIX or OFD lock's, or another
// file's. The pid is the process that took the lock, which may have handed its
// descriptor on or exited since, so it is said as the locker, not the holder.
func holderPids(locks, key string) []int {
	var pids []int

	for line := range strings.SplitSeq(locks, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 8 || fields[1] != "FLOCK" || fields[5] != key {
			continue
		}

		if pid, err := strconv.Atoi(fields[4]); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}

	return pids
}

// proc is what is read of one process to name it, each part could-not-tell when unread.
type proc struct {
	exe     string // the target of /proc/PID/exe, or "" when unread
	cmdline []byte // /proc/PID/cmdline, read only when exe is a billet
	comm    string // /proc/PID/comm, the kernel's task name
	uid     int    // the owner of /proc/PID, or -1
}

// billetWord is a word of billet's own command line that may be quoted: a subcommand,
// never a flag or a value, whose words are lowercase letters, digits and dashes.
var billetWord = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// nameProc names one locker in words nothing another program wrote can carry a
// secret through: a billet's subcommands, stopping at its first flag (billet puts no
// credential in an argument), and any other process by its kernel task name, reduced
// to letters, digits and a few marks, and its uid.
func nameProc(pid int, p proc) string {
	if strings.HasPrefix(filepath.Base(p.exe), "billet") && p.cmdline != nil {
		words := []string{"billet"}

		for i, w := range strings.Split(strings.TrimRight(string(p.cmdline), "\x00"), "\x00") {
			if i == 0 {
				continue
			}

			// A FAMILY AND A VERB AT MOST: `local backup`, `ca rotate`. A third word is
			// already an operand, which a later command might make a secret.
			if len(words) > 2 || !billetWord.MatchString(w) {
				break
			}

			words = append(words, w)
		}

		return fmt.Sprintf("pid %d (%s)", pid, strings.Join(words, " "))
	}

	comm := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune("-_./:", r):
			return r
		default:
			return -1
		}
	}, strings.TrimSpace(p.comm))
	if comm == "" {
		comm = "a process whose name could not be read"
	}

	uid := "uid could not be read"
	if p.uid >= 0 {
		uid = "uid " + strconv.Itoa(p.uid)
	}

	return fmt.Sprintf("pid %d (%s, %s)", pid, comm, uid)
}

// describeLockers says who /proc/locks lists as having locked the file key names,
// from the table's text (cut says it was longer than was read) and each pid's
// details read through read. Could-not-tell is said as such, never as nobody.
func describeLockers(locks string, cut bool, key string, read func(pid int) proc) string {
	pids := holderPids(locks, key)

	if len(pids) == 0 {
		why := "it may have been let go since; its locker may be in another pid namespace, which /proc/locks " +
			"does not list; or its filesystem (btrfs, some overlays) reports a device /proc/locks does not use"
		if cut {
			why = "/proc/locks was longer than " + strconv.Itoa(maxLocksBytes) + " bytes and was read only that far"
		}

		return "a process /proc/locks did not list under " + key + " (" + why + ")"
	}

	named := make([]string, 0, min(len(pids), maxNamedHolders))
	for _, pid := range pids[:min(len(pids), maxNamedHolders)] {
		named = append(named, nameProc(pid, read(pid)))
	}

	out := strings.Join(named, ", ")
	if len(pids) > maxNamedHolders {
		out += fmt.Sprintf(" and %d more", len(pids)-maxNamedHolders)
	}

	if cut {
		out += " (/proc/locks was longer than " + strconv.Itoa(maxLocksBytes) + " bytes and was read only that far)"
	}

	return out
}

// isBackup says whether p is a billet running `local backup`, from its executable and
// its own command line; anything unread is not one.
func isBackup(p proc) bool {
	if !strings.HasPrefix(filepath.Base(p.exe), "billet") || p.cmdline == nil {
		return false
	}

	words := strings.Split(strings.TrimRight(string(p.cmdline), "\x00"), "\x00")

	return len(words) >= 3 && words[1] == "local" && words[2] == "backup"
}

// lockedByBackups says whether /proc/locks lists the file key names as locked, and
// every locker it lists as a billet running `local backup`. A table read cut short,
// or no locker listed, is could-not-tell, and that is not a backup.
func lockedByBackups(locks string, cut bool, key string, read func(pid int) proc) bool {
	pids := holderPids(locks, key)
	if cut || len(pids) == 0 {
		return false
	}

	for _, pid := range pids {
		if !isBackup(read(pid)) {
			return false
		}
	}

	return true
}
