//go:build linux

package regularfile

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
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

	// NAMES OF ITS OWN, made exclusively and each cleaned up the moment it is made: nothing in the
	// root is ever written over or removed but what this test made.
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}

	base := "/billet-nolinks-test-" + hex.EncodeToString(raw[:])
	dir, link, file := base+"-dir", base+"-link", base+"-file"

	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Remove(dir) })

	if err := os.Mkdir(dir+"/sub", 0o700); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Remove(dir + "/sub") })

	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Remove(link) })

	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Remove(file) })

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	native := openat2

	defer func() { openat2 = native }()

	for _, mode := range []string{"openat2", "walk"} {
		openat2 = native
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

// THE ONE-COMPONENT OPEN THE FALLBACK MAKES, unprivileged, from a directory of the test's own (#2071):
// a directory is opened and is that directory, by its device and inode; the directory itself by "."; a
// link refused ELOOP and a file ENOTDIR, each judged by its own descriptor.
func TestOneComponentIsOpenedAsThatDirectoryFollowingNoLink(t *testing.T) {
	t.Parallel()

	top := t.TempDir()

	if err := os.Mkdir(top+"/dir", 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(top+"/dir", top+"/link"); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(top+"/file", nil, 0o600); err != nil {
		t.Fatal(err)
	}

	root, err := unix.Open(top, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = unix.Close(root) })

	same := func(fd int, path string) bool {
		var got, want unix.Stat_t

		return unix.Fstat(fd, &got) == nil && unix.Stat(path, &want) == nil && got.Dev == want.Dev && got.Ino == want.Ino
	}

	for rel, path := range map[string]string{"dir": top + "/dir", ".": top} {
		fd, err := openOneBeneath(root, rel)
		if err != nil {
			t.Fatalf("openOneBeneath(%q) = %v, want it opened", rel, err)
		}

		if !same(fd, path) {
			t.Errorf("openOneBeneath(%q) opened another directory than %s", rel, path)
		}

		if err := unix.Close(fd); err != nil {
			t.Fatal(err)
		}
	}

	for rel, want := range map[string]error{"link": unix.ELOOP, "file": unix.ENOTDIR, "absent": unix.ENOENT} {
		fd, err := openOneBeneath(root, rel)
		if err == nil {
			_ = unix.Close(fd)
		}

		if !errors.Is(err, want) {
			t.Errorf("openOneBeneath(%q) = %v, want %v", rel, err, want)
		}
	}
}

// THE PUBLIC OPEN, UNPRIVILEGED, THROUGH ITS SEAM (#2071): "." or ".." refused EXDEV and no path
// ENOENT before openat2 is asked; a refusal of openat2's other than ENOSYS answered as it is, never
// walked; and ENOSYS for a path of more than one component answered, never walked. Not parallel: it
// replaces openat2.
func TestOpenDirBeneathRootWalksOnlyWhatItMay(t *testing.T) {
	native := openat2

	defer func() { openat2 = native }()

	asked := 0
	answer := unix.ENOSYS
	openat2 = func(int, string, *unix.OpenHow) (int, error) {
		asked++

		return -1, answer
	}

	for _, path := range []string{"/tmp/..", "..", "/./tmp", ""} {
		asked = 0

		_, err := OpenDirBeneathRoot(path)
		if (path == "" && !errors.Is(err, unix.ENOENT)) || (path != "" && !errors.Is(err, unix.EXDEV)) || asked != 0 {
			t.Errorf("OpenDirBeneathRoot(%q) = %v after %d asks of openat2, want refused before any", path, err, asked)
		}
	}

	answer = unix.EPERM

	if fd, err := OpenDirBeneathRoot("/tmp"); !errors.Is(err, unix.EPERM) {
		if err == nil {
			_ = unix.Close(fd)
		}

		t.Errorf("an openat2 refused EPERM answered %v, want EPERM, never a walk", err)
	}

	answer = unix.ENOSYS

	if fd, err := OpenDirBeneathRoot("/proc/self"); !errors.Is(err, unix.ENOSYS) {
		if err == nil {
			_ = unix.Close(fd)
		}

		t.Errorf("a path of two components where openat2 is refused answered %v, want ENOSYS, never walked", err)
	}

	fd, err := OpenDirBeneathRoot("/tmp")
	if err != nil {
		t.Fatalf("one component where openat2 is refused answered %v, want it opened", err)
	}

	_ = unix.Close(fd)
}

// THE REAL openat2, UNPRIVILEGED, under a directory of the test's own (#2071): a directory opened as
// that directory by its device and inode, a link at the end or on the way refused ELOOP, as
// RESOLVE_NO_SYMLINKS answers.
func TestOpenDirBeneathRootRefusesLinksThroughOpenat2(t *testing.T) {
	t.Parallel()

	top := t.TempDir()

	if err := os.MkdirAll(top+"/dir/sub", 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(top+"/dir", top+"/link"); err != nil {
		t.Fatal(err)
	}

	fd, err := OpenDirBeneathRoot(top + "/dir/sub")
	if err != nil {
		t.Fatalf("OpenDirBeneathRoot = %v, want it opened", err)
	}

	var got, want unix.Stat_t
	if err := unix.Fstat(fd, &got); err != nil {
		t.Fatal(err)
	}

	if err := unix.Close(fd); err != nil {
		t.Fatal(err)
	}

	if err := unix.Stat(top+"/dir/sub", &want); err != nil {
		t.Fatal(err)
	}

	if got.Dev != want.Dev || got.Ino != want.Ino {
		t.Errorf("OpenDirBeneathRoot opened another directory than %s", top+"/dir/sub")
	}

	for _, path := range []string{top + "/link", top + "/link/sub"} {
		fd, err := OpenDirBeneathRoot(path)
		if err == nil {
			_ = unix.Close(fd)
		}

		if !errors.Is(err, unix.ELOOP) {
			t.Errorf("OpenDirBeneathRoot(%q) = %v, want ELOOP", path, err)
		}
	}
}
