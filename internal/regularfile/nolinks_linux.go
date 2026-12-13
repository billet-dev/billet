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
// openat2 FIRST, AND WHERE IT IS NOT THERE, A PATH OF ONE COMPONENT OPENED ALONE. systemd's
// RestrictSUIDSGID= answers every openat2 with ENOSYS, since it cannot read the mode inside open_how
// (measured on systemd 255.4, 2026-12-13, under billet-node.service, which sets it): a suspension's
// scratch could then not be opened at all (#2071). One component of the root is opened with
// openat(O_PATH|O_DIRECTORY|O_NOFOLLOW) from the root's own descriptor, which nothing can move
// out from under it; a path of more components is not walked, and answers the ENOSYS, since a
// walk holding a directory's descriptor can be led off by a rename or a detached mount between two
// opens, which openat2's RESOLVE_BENEATH checks and a walk cannot.
//
// A path is refused with EXDEV where it names "." or ".." anywhere, before it is cleaned, since a
// cleaned ".." is no longer seen.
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
	if !errors.Is(err, unix.ENOSYS) || strings.Contains(rel, "/") {
		return fd, err
	}

	return openOneBeneath(root, rel)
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
	// NO PATH IS NO DIRECTORY, never the root, which is named "/".
	if path == "" {
		return "", fmt.Errorf("regularfile: no path names no directory: %w", unix.ENOENT)
	}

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

// openOneBeneath opens rel, the root itself or one component of it, as a directory following no
// link: with O_DIRECTORY, so an automount there is triggered and never stood in for by the empty
// directory beneath it, and, where that answers ENOTDIR, the name opened again by itself and judged
// by that descriptor, so a link answers ELOOP as openat2 does.
func openOneBeneath(root int, rel string) (int, error) {
	if rel == "." {
		return unix.Openat(root, ".", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	}

	fd, err := unix.Openat(root, rel, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if !errors.Is(err, unix.ENOTDIR) {
		return fd, err
	}

	it, ierr := unix.Openat(root, rel, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if ierr != nil {
		return -1, err
	}

	defer func() { _ = unix.Close(it) }()

	if derr := dirNotLink(it); derr != nil {
		return -1, derr
	}

	return -1, err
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
