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

// OpenDirBeneathRoot opens the directory path, beneath the thread's root, as an O_PATH descriptor,
// following no link of any kind on the way or at its end: the descriptor, or an error, ELOOP for a
// link and ENOTDIR for what is not a directory, as openat2 answers them.
//
// openat2 FIRST, AND A WALK WHERE IT IS NOT THERE. systemd's RestrictSUIDSGID= answers every openat2
// with ENOSYS, since it cannot read the mode inside open_how (measured on systemd 255.4, 2026-12-13,
// under billet-node.service, which sets it): a suspension's scratch could then not be opened at all
// (#2071). The walk opens one component at a time with openat(O_PATH|O_NOFOLLOW) and holds each,
// by its own descriptor, to a directory and not a link, a magic link among them.
//
// FROM THE ROOT ALONE, never from a directory a caller names: a walk from a directory another
// process may rename out from under it can be led outside it, which openat2's RESOLVE_BENEATH
// checks and a walk cannot; nothing is outside the root. A path is refused with EXDEV where it
// names "." or ".." anywhere, before it is cleaned, since a cleaned ".." is no longer seen.
func OpenDirBeneathRoot(path string) (int, error) {
	rel, err := beneathRoot(path)
	if err != nil {
		return -1, err
	}

	root, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open the root: %w", err)
	}

	defer func() { _ = unix.Close(root) }()

	fd, err := openat2(root, rel, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if !errors.Is(err, unix.ENOSYS) {
		return fd, err
	}

	return walkDirBeneath(root, rel)
}

// ProbeDirBeneathRoot opens the directory path beneath the root as OpenDirBeneathRoot does, and
// closes it: whether a process, under whatever sandbox it runs in, can.
func ProbeDirBeneathRoot(path string) error {
	fd, err := OpenDirBeneathRoot(path)
	if err != nil {
		return err
	}

	return unix.Close(fd)
}

// beneathRoot is path relative to the root, "." for the root itself, refused where any of its
// components is "." or "..".
func beneathRoot(path string) (string, error) {
	for _, part := range strings.Split(path, "/") {
		if part == "." || part == ".." {
			return "", fmt.Errorf("regularfile: %s names %q, which a path beneath the root never does: %w", path,
				part, unix.EXDEV)
		}
	}

	rel := strings.TrimPrefix(filepath.Clean("/"+path), "/")
	if rel == "" {
		return ".", nil
	}

	return rel, nil
}

// walkDirBeneath is OpenDirBeneathRoot's walk from root, for a kernel or a sandbox that answers no
// openat2.
func walkDirBeneath(root int, rel string) (int, error) {
	cur := root

	closeCur := func() {
		if cur != root {
			_ = unix.Close(cur)
		}
	}

	for _, part := range strings.Split(rel, "/") {
		next, err := unix.Openat(cur, part, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)

		closeCur()

		if err != nil {
			return -1, err
		}

		cur = next

		// O_PATH WITH O_NOFOLLOW OPENS A LINK ITSELF rather than refusing it: judged by that same
		// descriptor, so nothing put at the name since is what is judged.
		if err := dirNotLink(cur); err != nil {
			closeCur()

			return -1, err
		}
	}

	if cur == root {
		return unix.Openat(root, ".", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	}

	return cur, nil
}

// dirNotLink refuses fd where it is a link (ELOOP), as RESOLVE_NO_SYMLINKS does, or not a directory
// (ENOTDIR).
func dirNotLink(fd int) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}

	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return unix.ELOOP
	case unix.S_IFDIR:
		return nil
	default:
		return unix.ENOTDIR
	}
}
