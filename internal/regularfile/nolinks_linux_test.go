//go:build linux

package regularfile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A DIRECTORY IS OPENED BENEATH THE ROOT FOLLOWING NO LINK, by openat2 and, where a sandbox answers
// openat2 ENOSYS as systemd's RestrictSUIDSGID= does, by the walk, the same: a directory is opened,
// and a link on the way or at the end, a file, and a path naming "." or ".." are refused, each with
// the same errno either way. Not parallel: it replaces openat2.
func TestOpenDirBeneathRootFollowsNoLinkWithOrWithoutOpenat2(t *testing.T) {
	root := t.TempDir()

	for _, dir := range []string{"a/b", "c"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(root, "a/b/file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for link, to := range map[string]string{"a/link": "b", "a/b/tolink": "../b", "a/self": "/proc/self"} {
		if err := os.Symlink(to, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}

	real := openat2

	defer func() { openat2 = real }()

	for _, mode := range []string{"openat2", "walk"} {
		openat2 = real
		if mode == "walk" {
			openat2 = func(int, string, *unix.OpenHow) (int, error) { return -1, unix.ENOSYS }
		}

		for _, ok := range []string{root + "/a/b", root + "/a/b/", root, "/"} {
			fd, err := OpenDirBeneathRoot(ok)
			if err != nil {
				t.Errorf("%s: OpenDirBeneathRoot(%q) = %v, want it opened", mode, ok, err)

				continue
			}

			_ = unix.Close(fd)
		}

		for path, want := range map[string]error{
			root + "/a/link/b":   unix.ELOOP,
			root + "/a/link":     unix.ELOOP,
			root + "/a/b/tolink": unix.ELOOP,
			root + "/a/self/fd":  unix.ELOOP,
			root + "/a/b/file":   unix.ENOTDIR,
			root + "/a/../c":     unix.EXDEV,
			root + "/a/b/..":     unix.EXDEV,
			root + "/a/./b":      unix.EXDEV,
			root + "/a/b/file/.": unix.EXDEV,
			"..":                 unix.EXDEV,
		} {
			fd, err := OpenDirBeneathRoot(path)
			if err == nil {
				_ = unix.Close(fd)
			}

			if !errors.Is(err, want) {
				t.Errorf("%s: OpenDirBeneathRoot(%q) = %v, want %v", mode, path, err, want)
			}
		}
	}
}
