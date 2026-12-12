package guest

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"

	"golang.org/x/sys/unix"
)

// procSet is the processes the agent started itself, each its exec.Cmd's to reap. A start holds
// its lock across the fork and the record, and the reaper holds it while it reaps, so a child that
// ends at once is never taken for an orphan before it is recorded.
type procSet struct {
	mu   sync.Mutex
	pids map[int]bool
}

// start starts cmd and records it.
func (p *procSet) start(cmd *exec.Cmd) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if err := cmd.Start(); err != nil {
		return err
	}

	if p.pids == nil {
		p.pids = map[int]bool{}
	}

	p.pids[cmd.Process.Pid] = true

	return nil
}

// wait waits for cmd, which start started, and forgets it once reaped: its pid may be another's
// after.
func (p *procSet) wait(cmd *exec.Cmd) error {
	err := cmd.Wait()

	p.mu.Lock()
	delete(p.pids, cmd.Process.Pid)
	p.mu.Unlock()

	return err
}

// reap reaps every orphan the kernel handed this process, never a process start recorded.
func (p *procSet) reap() (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return reapOrphans(func(pid int) bool { return p.pids[pid] })
}

// reapOrphans reaps, as PID 1 does, every zombie whose parent is this process and that owned does
// not name: the orphans the kernel hands PID 1. A process this process started itself is its
// exec.Cmd's to reap, whose Wait needs its status, so it is never taken here. It answers how many
// it reaped; a /proc it cannot read is an error, and a zombie gone before its reap is not one.
func reapOrphans(owned func(int) bool) (int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, fmt.Errorf("billet guest microvm: read /proc: %w", err)
	}

	self := os.Getpid()
	reaped := 0

	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self || owned(pid) {
			continue
		}

		raw, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue // GONE, or never one to read: nothing to reap.
		}

		state, ppid, ok := parseStat(raw)
		if !ok || state != 'Z' || ppid != self {
			continue
		}

		var ws unix.WaitStatus

		got, err := unix.Wait4(pid, &ws, unix.WNOHANG, nil)
		switch {
		case errors.Is(err, unix.ECHILD):
			continue
		case err != nil:
			return reaped, fmt.Errorf("billet guest microvm: reap %d: %w", pid, err)
		case got == pid:
			reaped++
		}
	}

	return reaped, nil
}

// parseStat reads a /proc/<pid>/stat's state and parent: the fields after the command's closing
// parenthesis, since the command itself may hold spaces and parentheses.
func parseStat(raw []byte) (byte, int, bool) {
	end := bytes.LastIndexByte(raw, ')')
	if end < 0 || end+4 > len(raw) {
		return 0, 0, false
	}

	fields := bytes.Fields(raw[end+1:])
	if len(fields) < 2 || len(fields[0]) != 1 {
		return 0, 0, false
	}

	ppid, err := strconv.Atoi(string(fields[1]))
	if err != nil {
		return 0, 0, false
	}

	return fields[0][0], ppid, true
}
