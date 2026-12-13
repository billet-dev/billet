//go:build linux

package regularfile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A PATH IS OPENED BENEATH ITS DIRECTORY FOLLOWING NO LINK, by openat2 and, where a sandbox answers
// openat2 ENOSYS as systemd's RestrictSUIDSGID= does, by the walk, the same: a directory and a file
// are opened, a link anywhere on the way, a link at the end, a magic link and a climb out refused.
// Not parallel: it replaces openat2.
func TestOpenNoLinksFollowsNoLinkWithOrWithoutOpenat2(t *testing.T) {
	root := t.TempDir()

	for _, dir := range []string{"a/b", "other"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(root, "a/b/file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for link, to := range map[string]string{"a/link": "b", "a/b/tolink": "file", "a/proc": "/proc/self/root"} {
		if err := os.Symlink(to, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}

	dir, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = unix.Close(dir) }()

	real := openat2

	defer func() { openat2 = real }()

	for _, mode := range []string{"openat2", "walk"} {
		openat2 = real
		if mode == "walk" {
			openat2 = func(int, string, *unix.OpenHow) (int, error) { return -1, unix.ENOSYS }
		}

		for _, ok := range []struct {
			path  string
			flags int
		}{
			{"a/b", unix.O_PATH | unix.O_DIRECTORY},
			{"/a/b/", unix.O_PATH | unix.O_DIRECTORY},
			{"a/b/file", unix.O_RDONLY},
			{"", unix.O_PATH | unix.O_DIRECTORY},
		} {
			fd, err := OpenNoLinks(dir, ok.path, ok.flags)
			if err != nil {
				t.Errorf("%s: OpenNoLinks(%q) = %v, want it opened", mode, ok.path, err)

				continue
			}

			_ = unix.Close(fd)
		}

		for _, bad := range []struct {
			path  string
			flags int
		}{
			{"a/link/file", unix.O_RDONLY},
			{"a/link", unix.O_PATH | unix.O_DIRECTORY},
			{"a/b/tolink", unix.O_PATH},
			{"a/proc", unix.O_PATH},
			{"a/../../etc", unix.O_PATH | unix.O_DIRECTORY},
		} {
			fd, err := OpenNoLinks(dir, bad.path, bad.flags)
			if err == nil {
				_ = unix.Close(fd)

				t.Errorf("%s: OpenNoLinks(%q) opened it, want it refused", mode, bad.path)
			}
		}
	}

	// THE WALK SAYS WHY AS openat2 WOULD: a link is ELOOP.
	openat2 = func(int, string, *unix.OpenHow) (int, error) { return -1, unix.ENOSYS }

	if _, err := OpenNoLinks(dir, "a/b/tolink", unix.O_PATH); !errors.Is(err, unix.ELOOP) {
		t.Errorf("the walk opening a link answered %v, want ELOOP", err)
	}
}
