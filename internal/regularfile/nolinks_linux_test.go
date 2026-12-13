//go:build linux

package regularfile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A DIRECTORY IS OPENED BENEATH THE ROOT FOLLOWING NO LINK (#2071): by openat2, a path of any length,
// a link on the way or at its end refused ELOOP, a file ENOTDIR and "." or ".." EXDEV; and, where a
// sandbox answers openat2 ENOSYS as systemd's RestrictSUIDSGID= does, one component of the root opened
// alone with the same answers, and a path of more components answering the ENOSYS, never walked. Not
// parallel: it replaces openat2. Needs root, to make a directory, a link and a file in the root.
func TestOpenDirBeneathRootFollowsNoLinkWithOrWithoutOpenat2(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("makes entries in the root")
	}

	name := filepath.Base(t.TempDir())
	dir, link, file := "/"+name+"-dir", "/"+name+"-link", "/"+name+"-file"

	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Remove(dir); _ = os.Remove(link); _ = os.Remove(file) })

	if err := os.Mkdir(dir+"/sub", 0o700); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Remove(dir + "/sub") })

	real := openat2

	defer func() { openat2 = real }()

	for _, mode := range []string{"openat2", "walk"} {
		openat2 = real
		if mode == "walk" {
			openat2 = func(int, string, *unix.OpenHow) (int, error) { return -1, unix.ENOSYS }
		}

		for _, ok := range []string{dir, dir + "/", "/"} {
			fd, err := OpenDirBeneathRoot(ok)
			if err != nil {
				t.Errorf("%s: OpenDirBeneathRoot(%q) = %v, want it opened", mode, ok, err)

				continue
			}

			_ = unix.Close(fd)
		}

		// A PATH OF MORE THAN ONE COMPONENT IS NEVER WALKED: openat2's answer, or ENOSYS.
		deeper, magic := error(nil), error(unix.ELOOP)
		if mode == "walk" {
			deeper, magic = unix.ENOSYS, unix.ENOSYS
		}

		for path, want := range map[string]error{
			link:           unix.ELOOP,
			file:           unix.ENOTDIR,
			dir + "/sub":   deeper,
			"/proc/self":   magic,
			dir + "/../x":  unix.EXDEV,
			dir + "/./sub": unix.EXDEV,
			"..":           unix.EXDEV,
		} {
			fd, err := OpenDirBeneathRoot(path)
			if err == nil {
				_ = unix.Close(fd)
			}

			if !errors.Is(err, want) && (want != nil || err != nil) {
				t.Errorf("%s: OpenDirBeneathRoot(%q) = %v, want %v", mode, path, err, want)
			}
		}
	}
}
