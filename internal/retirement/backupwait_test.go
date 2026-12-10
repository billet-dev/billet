package retirement

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A WAIT FOR THE GLOBAL LOCK GOES ON PAST ITS ORDINARY BOUND ONLY FOR A BACKUP (#1776): the
// daily `billet local backup` held the lock across a converge's whole 60 s wait and failed
// it. With the lock held through another descriptor, a backup that lets it go within the
// longer bound is waited out, and said once; any other holder fails at the ordinary
// bound, a backup that outlasts the longer one fails at it, and a holder that took the
// lock after the backup is waited for no longer than the next recheck.
func TestAWaitForTheGlobalLockGoesOnForABackupAlone(t *testing.T) {
	t.Parallel()

	const wait, backupWait = time.Minute, 15 * time.Minute

	for _, c := range []struct {
		name string
		// releasedAfter is when the holder lets the lock go; zero is never.
		releasedAfter time.Duration
		// backup answers whether a backup holds it, asked the nth time.
		backup func(n int64) bool
		// tookAbout is how long the acquisition took, within a poll and a recheck.
		tookAbout                time.Duration
		failsWith                string
		saidWaiting, wantSucceed bool
	}{
		{name: "a backup that ends within the longer bound", releasedAfter: 3 * time.Minute,
			backup: func(int64) bool { return true }, tookAbout: 3 * time.Minute, saidWaiting: true, wantSucceed: true},
		{name: "any other holder", releasedAfter: 3 * time.Minute,
			backup: func(int64) bool { return false }, tookAbout: wait, failsWith: "held: locked by"},
		{name: "a backup that outlasts the longer bound",
			backup: func(int64) bool { return true }, tookAbout: backupWait, saidWaiting: true,
			failsWith: "went on waiting 15m0s in all for a `billet local backup`"},
		{name: "a holder that took the lock after the backup",
			backup: func(n int64) bool { return n == 1 }, tookAbout: wait + backupRecheck, saidWaiting: true,
			failsWith: "another holder took the lock after it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "authority.lock")
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}

			synctest.Test(t, func(t *testing.T) {
				holder, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer holder.Close()

				if err := FlockUnder(t.Context(), holder, 0); err != nil {
					t.Fatalf("take the lock to hold: %v", err)
				}

				if c.releasedAfter > 0 {
					time.AfterFunc(c.releasedAfter, func() { _ = holder.Close() })
				}

				waiter, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer waiter.Close()

				var asked, said atomic.Int64

				began := time.Now()
				err = flockWaiting(t.Context(), waiter, 0, AcquireOptions{
					Wait: wait, BackupWait: backupWait,
					Waiting:      func(string) { said.Add(1) },
					heldByBackup: func(*os.File) bool { return c.backup(asked.Add(1)) },
				})
				took := time.Since(began)

				if c.wantSucceed != (err == nil) {
					t.Fatalf("the acquisition answered %v after %v", err, took)
				}

				if c.failsWith != "" && !strings.Contains(err.Error(), c.failsWith) {
					t.Errorf("it failed as %q, want it to say %q", err, c.failsWith)
				}

				if !c.wantSucceed && !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("it failed as %v, want the wait's deadline", err)
				}

				if took < c.tookAbout || took > c.tookAbout+time.Second {
					t.Errorf("it took %v, want about %v", took, c.tookAbout)
				}

				if want := map[bool]int64{true: 1, false: 0}[c.saidWaiting]; said.Load() != want {
					t.Errorf("it said it waited for a backup %d times, want %d", said.Load(), want)
				}
			})
		})
	}
}
