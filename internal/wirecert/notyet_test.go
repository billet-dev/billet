package wirecert

import (
	"errors"
	"io/fs"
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
