package wirecert

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
)

// A LOCK REFUSED FOR PERMISSION SAYS WHY (#2286): the state directory is not the account's yet,
// before its control plane's first start; any other error adds nothing.
func TestALockRefusedForPermissionSaysWhy(t *testing.T) {
	t.Parallel()

	denied := &fs.PathError{Op: "open", Path: "/var/lib/billet/server/ca.lock", Err: fs.ErrPermission}
	if got := notYetTheAccounts(denied); !strings.Contains(got, "start billet-server first") {
		t.Errorf("a lock refused for permission adds %q, want it to say to start billet-server first", got)
	}

	if got := notYetTheAccounts(errors.New("input/output error")); got != "" {
		t.Errorf("another error adds %q, want nothing", got)
	}
}

// A LOCK IN A STATE DIRECTORY NOT THIS ACCOUNT'S SAYS WHY, through LockAuthority itself (#2286). Not as
// root, which creates the lock regardless.
func TestLockAuthorityInADirectoryNotTheAccountsSaysWhy(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root writes a directory its mode refuses, so no refusal is staged")
	}

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Error(err)
		}
	})

	lock, err := LockAuthority(t.Context(), dir)
	if err == nil {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}

		t.Fatal("a lock was taken in a directory this account cannot write")
	}

	if !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), "start billet-server first") ||
		!strings.Contains(err.Error(), "if this host's control plane has never started") {
		t.Errorf("LockAuthority in a directory not this account's: %v, want the permission refusal saying why", err)
	}
}
