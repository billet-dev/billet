package uplink

import (
	"context"
	"log/slog"
	"os"
	"syscall"
	"time"
)

// exeEvery is how often a shaper looks for a billet installed over its own: often
// enough that it has moved onto the new one before an upgrade's transaction comes
// to restart it.
const exeEvery = time.Second

// executable is the installed billet as this process found it at start.
type executable struct {
	path string
	info os.FileInfo
}

// currentExecutable records the file this process runs and the path it was
// installed at, or nothing when it cannot say, in which case it is never
// thought replaced.
//
// THE RUNNING FILE FROM /proc/self/exe, NOT FROM THE PATH. A shaper that starts
// while an upgrade has the path empty, or after the new file is already there,
// would otherwise record the wrong file, or none, and never notice it runs the
// old release (internal/lifeops/exe_linux.go has the same distinction). The link
// resolves to the running inode whether or not its name still exists; where
// there is no /proc, the path is all there is.
func currentExecutable() executable {
	path, err := os.Executable()
	if err != nil {
		return executable{}
	}

	info, err := os.Stat("/proc/self/exe")
	if err != nil {
		if info, err = os.Stat(path); err != nil {
			return executable{}
		}
	}

	return executable{path: path, info: info}
}

// replaced reports whether another file now stands at the executable's path.
// EVERY UPGRADE PATH REPLACES IT, the host role's transaction, `billet
// host-upgrade` under a rollout and a package alike, and none of them knows the
// shaper is running: a shaper that noticed nothing would run the old release
// until the next reboot. A path with nothing at it is a transaction mid-swap,
// not a replacement, and the shaper goes on until the new file appears.
func (e executable) replaced() bool {
	if e.info == nil {
		return false
	}

	now, err := os.Stat(e.path)
	if err != nil {
		return false
	}

	return !os.SameFile(e.info, now)
}

// successor moves a running shaper onto the billet installed over its own, by
// exec: the process keeps its pid, so systemd runs no ExecStopPost and waits no
// RestartSec, and nothing takes CAKE off the interface. The billet it becomes
// finds the record and adopts what is there (establish). A shaper that ended for
// a replaced binary instead left a line unshaped for 14 s under the guests a
// handed-over node keeps running (#2439).
type successor struct {
	exe  executable
	exec func(path string, argv, env []string) error
	log  *slog.Logger

	checked time.Time
	said    string
}

func newSuccessor(log *slog.Logger) *successor {
	return &successor{exe: currentExecutable(), exec: syscall.Exec, log: log, checked: time.Now()}
}

// takeOver execs the installed billet when it is no longer the one running, with
// record called first so the next one resumes the rates in force. It returns only
// where nothing was replaced or the new file would not run, and then THE SHAPER
// GOES ON AS IT IS AND TRIES AGAIN: a file still being written, or one that never
// runs, is no reason to leave the line unshaped, and the unit could not have
// started it either.
func (s *successor) takeOver(ctx context.Context, now time.Time, record func()) {
	if now.Sub(s.checked) < exeEvery {
		return
	}

	s.checked = now

	if !s.exe.replaced() {
		s.said = ""

		return
	}

	if s.said == "" {
		s.log.Info("the installed billet was replaced; becoming it, with the shaping left in place")
	}

	record()

	// A STOP ALREADY ASKED FOR IS NOT EXECED PAST: the signal was this process's,
	// and the billet it became would run on until systemd killed it.
	if ctx.Err() != nil {
		return
	}

	err := s.exec(s.exe.path, os.Args, os.Environ())
	if err != nil && err.Error() != s.said {
		s.said = err.Error()
		s.log.Warn("the installed billet could not be started, so this one goes on shaping and tries again",
			"path", s.exe.path, "error", err)
	}
}
