//go:build linux

package retirement

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// lockerWait bounds naming a lock's locker. Reading another process's command line
// takes its memory map's lock, which a process wedged on a hung mount holds, and a
// wait that ended at its bound must not hang on its own error.
const lockerWait = 2 * time.Second

// lockHolder says who locked the flock on f, as the kernel lists it in /proc/locks,
// within lockerWait or could-not-tell.
func lockHolder(f *os.File) string {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return fmt.Sprintf("another process (who could not be told: %v)", err)
	}

	key := locksKey(unix.Major(st.Dev), unix.Minor(st.Dev), st.Ino)
	said := make(chan string, 1)

	// ABANDONED IF IT OVERRUNS: a read stuck behind a wedged process is left to end
	// when it can, its answer dropped into the channel's one slot.
	go func() {
		locks, cut, err := readProc("/proc/locks", maxLocksBytes)
		if err != nil {
			said <- fmt.Sprintf("another process (who could not be told: %v)", err)

			return
		}

		said <- describeLockers(string(locks), cut, key, readLocker)
	}()

	timer := time.NewTimer(lockerWait)
	defer timer.Stop()

	select {
	case s := <-said:
		return s
	case <-timer.C:
		return "another process (who could not be told within " + lockerWait.String() + ")"
	}
}

// readLocker reads what names one process; anything unread is left at its could-not-tell.
func readLocker(pid int) proc {
	base := "/proc/" + strconv.Itoa(pid)
	p := proc{uid: -1}

	if info, err := os.Stat(base); err == nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			p.uid = int(st.Uid)
		}
	}

	if comm, _, err := readProc(base+"/comm", 64); err == nil {
		p.comm = string(comm)
	}

	if exe, err := os.Readlink(base + "/exe"); err == nil {
		p.exe = exe

		// THE SAME PROCESS'S, OR NONE: a pid reused between the two reads would lend
		// another program's arguments a billet's naming, so the executable is read again.
		if cmdline, _, err := readProc(base+"/cmdline", 4096); err == nil {
			if again, err := os.Readlink(base + "/exe"); err == nil && again == exe {
				p.cmdline = cmdline
			}
		}
	}

	return p
}

// readProc reads a procfs file up to limit bytes, saying whether it was longer:
// procfs reports no size, and regularfile refuses a pseudo-filesystem by design.
func readProc(path string, limit int64) ([]byte, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}

	defer func() { _ = f.Close() }()

	body, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, false, err
	}

	if int64(len(body)) > limit {
		return body[:limit], true, nil
	}

	return body, false, nil
}

// lockedByBackup says whether f's lock is held by `billet local backup` alone, as
// /proc/locks and each locker's own /proc say within lockerWait; anything that could not
// be told is not a backup.
func lockedByBackup(f *os.File) bool {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return false
	}

	key := locksKey(unix.Major(st.Dev), unix.Minor(st.Dev), st.Ino)
	said := make(chan bool, 1)

	go func() {
		locks, cut, err := readProc("/proc/locks", maxLocksBytes)
		said <- err == nil && lockedByBackups(string(locks), cut, key, readLocker)
	}()

	timer := time.NewTimer(lockerWait)
	defer timer.Stop()

	select {
	case backup := <-said:
		return backup
	case <-timer.C:
		return false
	}
}
