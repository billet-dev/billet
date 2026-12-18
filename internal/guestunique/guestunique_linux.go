//go:build linux

package guestunique

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/kmsg"
)

// fromRandom is crypto/rand's reader, which on Linux is getrandom: the kernel's RNG,
// reseeded by the time regenerate reads it.
var fromRandom = rand.Reader

// New is the barrier for this guest, reading the kernel log's last record now, which
// is the point a reseed must come after: call it when the hold begins, in the golden,
// so a fork resumes holding the golden's point.
func New(logger *slog.Logger) (*Barrier, error) {
	b := &Barrier{
		root:     "/",
		log:      readKernelLog,
		now:      time.Now,
		since:    time.Since,
		setClock: setClock,
		hostname: os.Hostname,
		setHost:  func(name string) error { return unix.Sethostname([]byte(name)) },
		random:   fromRandom,
		output:   output,
		running:  func(ctx context.Context) ([]string, error) { return Units(ctx, "/") },
		kill:     kill,
		sleep:    time.Sleep,
		monotonic: func() (time.Duration, error) {
			var ts unix.Timespec
			if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
				return 0, err
			}

			return time.Duration(ts.Nano()), nil
		},
		logger: logger,
	}

	if err := b.start(readKernelLog); err != nil {
		return nil, err
	}

	return b, nil
}

// readKernelLog reads every record the kernel's log still holds, oldest first (kmsg.Read):
// a record overwritten while it was read is skipped, which the barrier, looking for one
// record after its hold's, does not need to know.
func readKernelLog() ([]Record, error) {
	log, err := kmsg.Read(logReadBound)

	return log.Records, err
}

// kill sends SIGKILL to pid through a descriptor that pins it, once same says the
// pinned process is the one found: a pid freed and reused between the finding and the
// kill is never signalled. One already gone is no error.
func kill(pid int, same func() bool) error {
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}

	if err != nil {
		return err
	}
	defer unix.Close(fd)

	if !same() {
		return nil
	}

	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}

	return nil
}

// logReadBound bounds one read of the kernel's log, whose buffer is read in well under
// it: one written as fast as it is read would otherwise hold the barrier.
const logReadBound = 2 * time.Second

// setClock sets the wall clock.
func setClock(t time.Time) error {
	ts := unix.NsecToTimespec(t.UnixNano())

	return unix.ClockSettime(unix.CLOCK_REALTIME, &ts)
}

// output runs a command, bounded, and answers what it printed to its standard output,
// refusing unless it succeeds.
func output(ctx context.Context, bound time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()

	var stdout, stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	// A CHILD THAT KEPT ITS OUTPUT OPEN cannot hold Run past the kill.
	cmd.WaitDelay = 5 * time.Second

	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err,
			strings.TrimSpace(stderr.String()))
	}

	return stdout.String(), nil
}
