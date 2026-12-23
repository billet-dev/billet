package agentguest

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// ONLY A CEPHFS HOME IS FLUSHED, AND THAT MOUNT'S OWN DIRECTORY: a target that holds none, or
// a home of another kind, is answered as no home without being opened, and one unmounted
// since the table was read is never flushed as the guest's own disk.
func TestOnlyACephFSHomeIsFlushed(t *testing.T) {
	t.Parallel()

	target := filepath.Join(t.TempDir(), "home")
	if err := unix.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}

	line := func(id, at, fstype string) string {
		return id + " 1 0:50 / " + at + " rw,nosuid,nodev shared:7 - " + fstype + " source rw\n"
	}

	refused := errors.New("input/output error")

	// WHERE AN OPEN WOULD BE SEEN: a file answers it an error that is not ErrNoHome.
	file := filepath.Join(filepath.Dir(target), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		target  string
		table   string
		on      string
		syncErr error
		opened  bool
		synced  bool
		want    error
	}{
		"a CephFS home":          {table: line("40", target, "ceph"), on: "ceph", opened: true, synced: true},
		"one that fails to sync": {table: line("40", target, "ceph"), on: "ceph", syncErr: refused, opened: true, synced: true, want: refused},
		"an EFS home":            {target: file, table: line("40", file, "nfs4"), want: ErrNoHome},
		"no mount there":         {table: line("40", target+"/below", "ceph") + line("41", "/", "ext4"), want: ErrNoHome},
		"another over it":        {table: line("40", target, "ceph") + line("41", target, "tmpfs"), want: ErrNoHome},
		"CephFS over another":    {table: line("40", target, "tmpfs") + line("41", target, "ceph"), on: "ceph", opened: true, synced: true},
		"unmounted since":        {table: line("40", target, "ceph"), on: "ext4", opened: true, want: ErrNoHome},
		"gone since":             {target: target + "2", table: line("40", target+"2", "ceph"), want: ErrNoHome},
	} {
		if tc.target == "" {
			tc.target = target
		}

		var want, got unix.Stat_t
		if err := unix.Stat(target, &want); err != nil {
			t.Fatal(err)
		}

		opened, synced := false, false

		err := flushHome(tc.target, flushKernel{
			table: func() ([]byte, error) { return []byte(tc.table), nil },
			mountOf: func(int) (mountLine, error) {
				opened = true

				return mountLine{fstype: tc.on}, nil
			},
			syncfs: func(fd int) error {
				synced = true

				if err := unix.Fstat(fd, &got); err != nil || got.Ino != want.Ino {
					t.Errorf("%s: the sync was of inode %d (%v), want the home's %d", name, got.Ino, err, want.Ino)
				}

				return tc.syncErr
			},
		})

		if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) || opened != tc.opened || synced != tc.synced {
			t.Errorf("%s = %v, opened %t, synced %t; want %v, %t, %t", name, err, opened, synced, tc.want, tc.opened,
				tc.synced)
		}
	}

	// AND ON THE GUEST'S OWN KERNEL, where nothing of the sort is mounted.
	if err := FlushHome(target); !errors.Is(err, ErrNoHome) {
		t.Errorf("a flush of a plain directory = %v, want ErrNoHome", err)
	}
}
