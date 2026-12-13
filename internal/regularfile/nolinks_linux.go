//go:build linux

package regularfile

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// openat2 is the kernel's openat2, a variable so a test can answer it as systemd's sandbox does.
var openat2 = unix.Openat2

// OpenNoLinks opens path beneath dir, a directory's descriptor, following no link of any kind on
// the way (no symlink, no magic link, no ".."), with flags, which it adds O_CLOEXEC to: the
// descriptor, or an error.
//
// openat2 FIRST, AND A WALK WHERE IT IS NOT THERE. systemd's RestrictSUIDSGID= answers every openat2
// with ENOSYS, since it cannot read the mode inside open_how (measured on systemd 255.4, 2026-12-13,
// under billet-node.service, which sets it): a suspension's scratch could then not be opened at all.
// The walk opens one component at a time with openat(O_PATH|O_NOFOLLOW), each but the last held to
// a directory and the last to whatever is not a link, so it promises what RESOLVE_BENEATH,
// RESOLVE_NO_SYMLINKS and RESOLVE_NO_MAGICLINKS do for a path with no "..": a magic link is a link.
func OpenNoLinks(dir int, path string, flags int) (int, error) {
	rel, err := beneath(path)
	if err != nil {
		return -1, err
	}

	fd, err := openat2(dir, rel, &unix.OpenHow{
		Flags:   uint64(flags | unix.O_CLOEXEC),
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if !errors.Is(err, unix.ENOSYS) {
		return fd, err
	}

	return walkNoLinks(dir, rel, flags)
}

// beneath is path as one relative to the directory it is opened beneath, cleaned: "." for the
// directory itself, and refused where it would climb out of it.
func beneath(path string) (string, error) {
	rel := strings.TrimPrefix(filepath.Clean("/"+path), "/")
	if rel == "" {
		return ".", nil
	}

	for _, part := range strings.Split(rel, "/") {
		if part == ".." {
			return "", fmt.Errorf("regularfile: %s climbs out of the directory it is opened beneath: %w", path,
				unix.EXDEV)
		}
	}

	return rel, nil
}

// walkNoLinks is OpenNoLinks's walk, for a kernel or a sandbox that answers no openat2.
func walkNoLinks(dir int, rel string, flags int) (int, error) {
	if rel == "." {
		return unix.Openat(dir, ".", flags|unix.O_CLOEXEC, 0)
	}

	parts := strings.Split(rel, "/")
	cur := dir

	closeCur := func() {
		if cur != dir {
			_ = unix.Close(cur)
		}
	}

	for _, part := range parts[:len(parts)-1] {
		next, err := unix.Openat(cur, part, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			closeCur()

			return -1, err
		}

		closeCur()
		cur = next

		if err := notLink(cur, true); err != nil {
			closeCur()

			return -1, err
		}
	}

	fd, err := unix.Openat(cur, parts[len(parts)-1], flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)

	closeCur()

	if err != nil {
		return -1, err
	}

	// O_PATH WITH O_NOFOLLOW OPENS A LINK ITSELF rather than refusing it, as RESOLVE_NO_SYMLINKS would.
	if err := notLink(fd, flags&unix.O_DIRECTORY != 0); err != nil {
		_ = unix.Close(fd)

		return -1, err
	}

	return fd, nil
}

// notLink refuses fd where it is a link, as RESOLVE_NO_SYMLINKS does (ELOOP), and, where dir, one
// that is not a directory (ENOTDIR).
func notLink(fd int, dir bool) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}

	switch {
	case st.Mode&unix.S_IFMT == unix.S_IFLNK:
		return unix.ELOOP
	case dir && st.Mode&unix.S_IFMT != unix.S_IFDIR:
		return unix.ENOTDIR
	}

	return nil
}
