//go:build linux

package hostauthority

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/retirement"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/wirecert"
)

// holdEnv names the lock the test binary, run as a holder, takes; holdForEnv how long.
const (
	holdEnv    = "BILLET_HOSTAUTHORITY_TEST_HOLD"
	holdForEnv = "BILLET_HOSTAUTHORITY_TEST_HOLD_FOR"
)

// TestMain runs this test binary as a lock's holder when a test asks: it takes the
// flock, says "held" and keeps it for the time asked.
func TestMain(m *testing.M) {
	if path := os.Getenv(holdEnv); path != "" {
		os.Exit(holdLock(path, os.Getenv(holdForEnv)))
	}

	os.Exit(m.Run())
}

func holdLock(path, holdFor string) int {
	d, err := time.ParseDuration(holdFor)
	if err != nil {
		return 2
	}

	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return 2
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return 2
	}

	if _, err := os.Stdout.WriteString("held\n"); err != nil {
		return 2
	}

	time.Sleep(d)

	return 0
}

// startHolder runs a copy of this test binary named billet with args, holding path for
// holdFor, and returns once it holds the lock, so /proc lists it as the lock's holder.
func startHolder(t *testing.T, path string, holdFor time.Duration, args ...string) {
	t.Helper()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}

	bin := filepath.Join(t.TempDir(), "billet")

	syscall.ForkLock.Lock()
	err = os.WriteFile(bin, body, 0o755)
	syscall.ForkLock.Unlock()

	if err != nil {
		t.Fatal(err)
	}

	// NOT THE TEST'S CONTEXT, which ends just before the cleanups run: a holder that let
	// the lock go and was exiting then was killed by exec as well, and its Wait answered
	// "context canceled" for a holder that exited 0 (#1867's CI, 2026-12-10). The cleanup
	// kills and reaps it alone.
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), bin, args...)
	cmd.Env = append(os.Environ(), holdEnv+"="+path, holdForEnv+"="+holdFor.String())

	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Error(err)
		}

		// KILLED OR ENDED: only a wait that could not reap it is a failure.
		var exit *exec.ExitError
		if err := cmd.Wait(); err != nil && !errors.As(err, &exit) {
			t.Error(err)
		}
	})

	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || line != "held\n" {
		t.Fatalf("the holder did not take the lock: %q, %v", line, err)
	}
}

// preparedHost is a host an installer prepared, as far as a non-root test can make it:
// the account record and the global lock file.
func preparedHost(t *testing.T) string {
	t.Helper()

	useRetirementRoot(t)

	dir := filepath.Join(t.TempDir(), "server")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	acct := retirement.ServiceAccount{User: "billet", UID: os.Getuid(), Group: "billet", GID: os.Getgid()}
	if err := retirement.WriteServiceAccount(acct); err != nil {
		t.Fatal(err)
	}

	hold, err := retirement.Acquire(t.Context(), retirement.AcquireOptions{Privileged: true})
	if err != nil {
		t.Fatal(err)
	}

	if err := hold.Release(); err != nil {
		t.Fatal(err)
	}

	return dir
}

// AN INTENT'S BACKUP WAIT REACHES THE GLOBAL LOCK (#1776): the daily `billet local
// backup` held it across the host role's `billet check` and failed the converge's
// validation on 2026-12-10. A real process running as `billet local backup` holds it
// past the ordinary wait: an intent with a longer backup wait waits it out and says so
// once; one without fails at the ordinary wait, naming the backup; and a holder that is
// not a backup is waited for no longer than anyone, whatever the backup wait.
func TestAnIntentsBackupWaitWaitsOutABackupHoldingTheGlobalLock(t *testing.T) {
	// A refusal comes at the wait, and naming its holder and asking whether it is a
	// backup read /proc within 2 s each (retirement's lockerWait): bounded by giveUp,
	// well before the holder lets go at holdFor.
	const wait, holdFor = time.Second, 8 * time.Second

	const giveUp = wait + 2*2*time.Second + time.Second

	for _, c := range []struct {
		name       string
		args       []string
		backupWait time.Duration
		succeeds   bool
		saysWait   bool
		failsWith  string
	}{
		{name: "a backup, waited out", args: []string{"local", "backup"}, backupWait: time.Minute,
			succeeds: true, saysWait: true},
		{name: "a backup, without a backup wait", args: []string{"local", "backup"},
			failsWith: "billet local backup"},
		{name: "another holder", args: []string{"local", "restore"}, backupWait: time.Minute,
			failsWith: "billet local restore"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := preparedHost(t)
			startHolder(t, retirement.GlobalLockPath(), holdFor, c.args...)

			var said atomic.Int32

			var holder atomic.Pointer[string]

			began := time.Now()
			acc, err := Open(t.Context(), dir, Intent{Wait: wait, BackupWait: c.backupWait, Waiting: func(h string) {
				said.Add(1)
				holder.Store(&h)
			}})
			took := time.Since(began)

			if c.succeeds {
				if err != nil {
					t.Fatalf("a backup within the backup wait must be waited out, got %v after %s", err, took)
				}

				if err := acc.Release(); err != nil {
					t.Fatal(err)
				}
			} else {
				if err == nil {
					t.Fatal("the lock must not be taken while it is held")
				}

				if !strings.Contains(err.Error(), c.failsWith) {
					t.Fatalf("the refusal must name its holder, %q, got %v", c.failsWith, err)
				}

				if took >= giveUp {
					t.Fatalf("the wait went on %s, past the ordinary %s and the reads of who holds it", took, wait)
				}
			}

			if got := said.Load(); (got == 1) != c.saysWait || got > 1 {
				t.Fatalf("the wait for a backup was said %d times", got)
			}

			if h := holder.Load(); c.saysWait && (h == nil || !strings.Contains(*h, "billet local backup")) {
				t.Fatalf("the wait must name its holder, the backup, got %v", h)
			}
		})
	}
}

// A PREPARED HOST'S SERVER, which is what most upgrades probe, takes both locks under the
// upgrade's fence.
func TestAPreparedHostsServerTakesTheExclusionUnderAFence(t *testing.T) {
	dir := preparedHost(t)

	if _, err := state.WriteMaintenanceFence(dir, "a test's upgrade"); err != nil {
		t.Fatal(err)
	}

	acc, err := ServerAccess(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}

	if !locked(t, retirement.GlobalLockPath()) || !locked(t, wirecert.AuthorityLockPath(dir)) {
		t.Error("the server crossed the fence without the locks")
	}

	if err := acc.Release(); err != nil {
		t.Fatal(err)
	}
}
