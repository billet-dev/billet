//go:build linux

package agentguest

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/agentauth"
)

// ErrNoHome is a target at which no home of either kind is mounted.
var ErrNoHome = errors.New("agentguest: no home is mounted there")

// MountedHome is nil when target holds home's own mount, ErrNoHome where no home of either
// kind is mounted at it, and an error naming the mismatch for anything else: a home of
// another kind, server, cluster, file system or path, or one mounted otherwise than billet
// mounts one (#514). What a suspension's barrier checks before it unmounts a home it could
// only mount back from that document.
//
// AS THE KERNEL'S TABLE LISTS THE MOUNT THE TARGET IS ON: an NFS home as MountNFS mounts it
// (nfsHomeMatches); a CephFS home by its source, which names the cluster's fsid, the file
// system and the path, mounted at its root at the target.
func MountedHome(home agentauth.GuestHome, target string) error {
	if err := home.Validate(); err != nil {
		return err
	}

	parent, name, err := pinParent(target)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(parent) }()

	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("%w: %s", ErrNoHome, target)
	} else if err != nil {
		return fmt.Errorf("agentguest: open %s: %w", target, err)
	}
	defer func() { _ = unix.Close(fd) }()

	kind, err := homeKindOf(fd)
	if err != nil {
		return err
	}

	if kind == "" {
		return fmt.Errorf("%w: %s", ErrNoHome, target)
	}

	m, err := mountOf(fd)
	if err != nil {
		return err
	}

	switch home.Kind {
	case agentauth.HomeKindNFS:
		if kind != nfsType {
			return fmt.Errorf("agentguest: %s holds a %s mount, and the home is nfs", target, kind)
		}

		return nfsHomeMatches(m, *home.NFS, target)
	case agentauth.HomeKindCephFS:
		if kind != cephType {
			return fmt.Errorf("agentguest: %s holds a %s mount, and the home is cephfs", target, kind)
		}

		return cephHomeMatches(m, *home.Ceph, target)
	default:
		return errors.New("agentguest: a home of a kind this guest does not mount")
	}
}

// HomeAt is nil when a home of either kind is mounted at target, ErrNoHome where none is,
// and an error where that could not be told.
func HomeAt(target string) error {
	parent, name, err := pinParent(target)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(parent) }()

	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("%w: %s", ErrNoHome, target)
	} else if err != nil {
		return fmt.Errorf("agentguest: open %s: %w", target, err)
	}
	defer func() { _ = unix.Close(fd) }()

	kind, err := homeKindOf(fd)
	if err != nil {
		return err
	}

	if kind == "" {
		return fmt.Errorf("%w: %s", ErrNoHome, target)
	}

	return nil
}

// cephHomeMatches refuses a mount that is not home's at target: CephFS at the target itself,
// at its file system's root as the mount sees it, nosuid and nodev as Mount makes it, whose
// source names an entity and home's cluster, file system and path
// (`<entity>@<fsid>.<fs>=<path>`, the entity as the kernel prints it).
func cephHomeMatches(m mountLine, home agentauth.Home, target string) error {
	want := "@" + home.FSID + "." + home.FS + "=" + home.Path

	switch {
	case m.fstype != cephType || m.root != "/" || m.point != filepath.Clean(target):
		return fmt.Errorf("agentguest: %s holds a %s mount that is not this home's", target, m.fstype)
	case !strings.HasSuffix(m.source, want) || strings.Count(m.source, "@") != 1 ||
		strings.HasPrefix(m.source, "@"):
		return fmt.Errorf("agentguest: %s holds a CephFS mount of another cluster, file system or path", target)
	case !slices.Contains(m.flags, "nosuid") || !slices.Contains(m.flags, "nodev"):
		return fmt.Errorf("agentguest: %s holds a CephFS mount that is not nosuid and nodev", target)
	}

	return nil
}
