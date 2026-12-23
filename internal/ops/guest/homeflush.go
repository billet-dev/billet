package guest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/agentguest"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/guestcheckout"
)

// homeFlushLockFile is held for as long as a flush of the home is in the kernel, beside the
// home's own lock and apart from it: a flush a cluster that stopped answering holds must
// never hold up what the home's lock guards.
const homeFlushLockFile = "flush.lock"

// How often a CephFS home is flushed (#1158). The kernel writes back what is dirty after 30 s
// by itself, and a client cut off from its cluster loses whatever it had not; measured on
// 2026-12-23, 50 homes writing a line a second cost their cluster 37 writes a second flushed
// every 5 s and 29 left alone.
const (
	homeFlushEvery = 5 * time.Second
	// homeFlushRest is how many times as long as a flush took the next one waits: homes
	// flushed every 5 s whatever a slow cluster took wrote a third fewer lines than homes
	// left alone, and homes that rested so wrote as many.
	homeFlushRest = 10
	// homeFlushRestMax bounds that wait, so a home is protected again soon after an outage
	// that held a flush for its whole length.
	homeFlushRestMax = 5 * time.Minute
	// homeFlushLockWait is how long an earlier flush, one a unit started again left in the
	// kernel, is waited for before this one is skipped.
	homeFlushLockWait = time.Second
)

// homeFlusher flushes the owner's home in a process of its own, so a flush that hangs holds
// up no agent, no push and no removal.
type homeFlusher struct {
	target  string
	lock    homeLock
	barrier guestcheckout.JournalStore
	flush   func(target string) error
	log     *slog.Logger
	// failing says the last flush failed, so one outage is said once.
	failing bool
}

// once flushes the home, and answers whether it asked the kernel to and how long that took:
// it asks nothing where there is no home to flush, or while a suspension's barrier holds the
// guest.
//
// THE JOURNAL IS READ UNDER THE FLUSH'S LOCK, which the barrier takes after its journal says
// it began (barrierHome.Flushed): so either the barrier waits for this flush, or this flush
// sees the barrier and never opens the home.
func (f *homeFlusher) once(ctx context.Context) (asked bool, took time.Duration, err error) {
	lockCtx, cancel := context.WithTimeout(ctx, homeFlushLockWait)
	defer cancel()

	unlock, err := f.lock.takeNamed(lockCtx, homeFlushLockFile)
	if err != nil {
		return false, 0, err
	}
	defer unlock()

	j, err := f.barrier.Load()
	if err != nil {
		return false, 0, fmt.Errorf("the barrier's journal could not be read: %w", err)
	}

	if j.Phase != guestcheckout.PhaseIdle {
		return false, 0, nil
	}

	began := time.Now()

	err = f.flush(f.target)
	if errors.Is(err, agentguest.ErrNoHome) {
		return false, 0, nil
	}

	return true, time.Since(began), err
}

// homeFlushWait is how long the next flush waits after one that took took.
func homeFlushWait(took time.Duration) time.Duration {
	return min(max(homeFlushEvery, homeFlushRest*took), homeFlushRestMax)
}

// run flushes the home until ctx ends, one flush at a time.
func (f *homeFlusher) run(ctx context.Context) {
	for {
		asked, took, err := f.once(ctx)
		if ctx.Err() != nil {
			return
		}

		switch {
		case err != nil && !f.failing:
			f.log.Warn("the owner's home was not flushed", "took", took, "error", err)

			f.failing = true
		case asked && err == nil && f.failing:
			f.log.Info("the owner's home is flushed again")

			f.failing = false
		}

		wait := time.NewTimer(homeFlushWait(took))

		select {
		case <-ctx.Done():
			wait.Stop()

			return
		case <-wait.C:
		}
	}
}

// newHomeFlusher is the guest's flusher of the home at target, its lock and its journal the
// very ones its suspension's barrier takes and writes.
func newHomeFlusher(target string, log *slog.Logger) *homeFlusher {
	return &homeFlusher{target: target, lock: guestHomeLock(),
		barrier: guestcheckout.FileJournal{Dir: guestcheckout.DefaultBarrierDir}, flush: agentguest.FlushHome, log: log}
}

// homeFlush is `billet guest home flush`, which the image's billet-guest-home-flush unit runs.
func homeFlush(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest home flush", env.Stdout)
	target := fs.String("target", agentauth.HomeMount, "the directory the home is mounted at")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if !filepath.IsAbs(*target) {
		return fmt.Errorf("billet guest home flush: %q is not an absolute path", *target)
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	newHomeFlusher(*target, slog.New(slog.NewTextHandler(env.Stderr, nil))).run(ctx)

	return nil
}
