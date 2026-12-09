//go:build linux

package firecracker

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

// errThreadNotHome is a thread that joined a VMM's mount namespace and could not go back to its
// own: it ends with its goroutine, unless it is the process's first, which then leaves the node's
// view of its own mounts the VMM's until it restarts.
var errThreadNotHome = errors.New("a thread that joined a VMM's mount namespace could not go back to its own; " +
	"restart the node if its stops fail to read their cgroups")

// mountInVMM mounts device on target inside the mount namespace of the VMM pid (#514), its root
// given to uid and gid, the account the VMM runs as: a mount made on the host after the VMM
// started is invisible to it (measured on the reference node, 2026-12-03).
//
// BY DESCRIPTOR, NEVER BY A NAME THE VMM COULD MOVE: the filesystem is made on the host from the
// device's path under /dev/mapper, which only root controls, and attached to a target opened
// beneath the VMM's root following no link, so nothing in the jail, which the VMM's account owns,
// can point the mount at another device or another place.
func mountInVMM(pid int, is vmmIdentity, device, target string, uid, gid int) error {
	mnt, err := scratchMountOf(device, uid, gid)
	if err != nil {
		return err
	}
	defer unix.Close(mnt)

	return inVMMNamespace(pid, is, func() error {
		at, err := openBeneathRoot(target, unix.O_PATH|unix.O_DIRECTORY)
		if err != nil {
			return err
		}
		defer unix.Close(at)

		if err := unix.MoveMount(mnt, "", at, "", unix.MOVE_MOUNT_F_EMPTY_PATH|unix.MOVE_MOUNT_T_EMPTY_PATH); err != nil {
			return fmt.Errorf("attach the scratch at %s: %w", target, err)
		}

		return nil
	})
}

// mountResumeScratch mounts device on the host at target, a directory a resume's jail made
// before its VMM starts (#514), so the jailer copies it into the VMM's namespace with the host's
// mounts; its root given to uid and gid. By descriptor, as mountInVMM, the target opened
// following no link.
func mountResumeScratch(device, target string, uid, gid int) error {
	mnt, err := scratchMountOf(device, uid, gid)
	if err != nil {
		return err
	}
	defer unix.Close(mnt)

	at, err := unix.Open(target, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open the resume's mount point %s: %w", target, err)
	}
	defer unix.Close(at)

	if err := unix.MoveMount(mnt, "", at, "", unix.MOVE_MOUNT_F_EMPTY_PATH|unix.MOVE_MOUNT_T_EMPTY_PATH); err != nil {
		return fmt.Errorf("attach the resume's scratch at %s: %w", target, err)
	}

	return nil
}

// scratchMountOf makes device's ext4 a detached mount of its own (nosuid, nodev, noexec,
// nosymfollow), its root given to uid and gid through the mount's own descriptor, and answers
// the mount's descriptor, which the caller attaches and closes.
func scratchMountOf(device string, uid, gid int) (int, error) {
	fs, err := unix.Fsopen("ext4", unix.FSOPEN_CLOEXEC)
	if err != nil {
		return -1, fmt.Errorf("open an ext4 filesystem context: %w", err)
	}
	defer unix.Close(fs)

	if err := unix.FsconfigSetString(fs, "source", device); err != nil {
		return -1, fmt.Errorf("name %s as the filesystem's source: %w", device, err)
	}

	if err := unix.FsconfigCreate(fs); err != nil {
		return -1, fmt.Errorf("make the filesystem on %s: %w", device, err)
	}

	mnt, err := unix.Fsmount(fs, unix.FSMOUNT_CLOEXEC,
		unix.MOUNT_ATTR_NOSUID|unix.MOUNT_ATTR_NODEV|unix.MOUNT_ATTR_NOEXEC|unix.MOUNT_ATTR_NOSYMFOLLOW)
	if err != nil {
		return -1, fmt.Errorf("mount the filesystem on %s: %w", device, err)
	}

	// ITS ROOT THE VMM'S ACCOUNT'S, through the mount's own descriptor, before it is anywhere.
	root, err := unix.Openat(mnt, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		unix.Close(mnt)

		return -1, fmt.Errorf("open the filesystem's root: %w", err)
	}

	chownErr := unix.Fchown(root, uid, gid)
	unix.Close(root)

	if chownErr != nil {
		unix.Close(mnt)

		return -1, fmt.Errorf("give the filesystem's root to the VMM's account: %w", chownErr)
	}

	return mnt, nil
}

// unmountInVMM unmounts target inside the mount namespace of the VMM pid, never lazily: a target
// that is not there, or is proved no mount (its device its parent's), is success; one that is a
// link or not a directory is refused; and an unmount is proved by the same test after it.
func unmountInVMM(pid int, is vmmIdentity, target string) error {
	target = filepath.Clean("/" + target)

	return inVMMNamespace(pid, is, func() error {
		mounted, err := mountedBeneathRoot(target)

		switch {
		case errors.Is(err, unix.ENOENT):
			return nil
		case err != nil:
			return err
		case !mounted:
			return nil
		}

		if err := unix.Unmount(target, unix.UMOUNT_NOFOLLOW); err != nil {
			return fmt.Errorf("unmount %s: %w", target, err)
		}

		if mounted, err := mountedBeneathRoot(target); err != nil || mounted {
			return fmt.Errorf("%s is still mounted after its unmount: %w", target, errors.Join(err,
				errors.New("kept")))
		}

		return nil
	})
}

// openBeneathRoot opens path beneath the thread's root, following no link of any kind, with flags.
func openBeneathRoot(path string, flags int) (int, error) {
	root, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open the root: %w", err)
	}
	defer unix.Close(root)

	rel := strings.TrimPrefix(filepath.Clean("/"+path), "/")
	if rel == "" {
		rel = "."
	}

	fd, err := unix.Openat2(root, rel, &unix.OpenHow{
		Flags:   uint64(flags | unix.O_CLOEXEC),
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_BENEATH,
	})
	if err != nil {
		return -1, fmt.Errorf("open %s beneath the root, following no link: %w", path, err)
	}

	return fd, nil
}

// mountedBeneathRoot reports whether the directory path, beneath the thread's root, is a mount's
// root: on another device than its parent.
func mountedBeneathRoot(path string) (bool, error) {
	path = filepath.Clean("/" + path)

	at, err := openBeneathRoot(path, unix.O_PATH|unix.O_DIRECTORY)
	if err != nil {
		return false, err
	}
	defer unix.Close(at)

	parent, err := openBeneathRoot(filepath.Dir(path), unix.O_PATH|unix.O_DIRECTORY)
	if err != nil {
		return false, err
	}
	defer unix.Close(parent)

	var here, above unix.Stat_t
	if err := unix.Fstat(at, &here); err != nil {
		return false, fmt.Errorf("read %s: %w", path, err)
	}

	if err := unix.Fstat(parent, &above); err != nil {
		return false, fmt.Errorf("read %s's parent: %w", path, err)
	}

	return here.Dev != above.Dev, nil
}

// scratchMountedIn proves the directory target, as the VMM sees it through root (its
// /proc/<pid>/root), is on device's filesystem: what the VMM writes there lands on the scratch
// and nowhere else. Opened through the VMM's own view, following no link.
func scratchMountedIn(root, target, device string) error {
	fd, err := unix.Open(root+target, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open the scratch's mount point as the VMM sees it: %w", err)
	}
	defer unix.Close(fd)

	var mounted, dev unix.Stat_t
	if err := unix.Fstat(fd, &mounted); err != nil {
		return fmt.Errorf("read the scratch's mount point as the VMM sees it: %w", err)
	}

	if err := unix.Stat(device, &dev); err != nil {
		return fmt.Errorf("read the scratch's device: %w", err)
	}

	if dev.Mode&unix.S_IFMT != unix.S_IFBLK || mounted.Dev != dev.Rdev {
		return fmt.Errorf("the VMM's %s is not on the scratch's filesystem, so nothing is captured onto it", target)
	}

	return nil
}

// pinVMM opens a pidfd for pid and only then proves pid the VMM is asked of (#1687): a pid reused
// before the pidfd opened fails the proof, and one reused after it is not what the pidfd names, so
// the pidfd names that VMM or nothing. The caller closes it.
func pinVMM(pid int, is vmmIdentity) (int, error) {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return -1, fmt.Errorf("open a pidfd for the VMM's pid %d: %w", pid, err)
	}

	if err := is(pid); err != nil {
		unix.Close(fd)

		return -1, fmt.Errorf("prove the VMM's pid %d once pinned: %w", pid, err)
	}

	return fd, nil
}

// vmmRootOf opens the VMM pid's view of its chroot (its /proc/<pid>/root), pinned by a pidfd, and
// answers it as a path through the opened descriptor and the close of that descriptor (#1687). The
// view is kept only if the pinned VMM still lives once it is opened: a process that has not ended
// keeps its pid, so the /proc entry opened was its.
func vmmRootOf(pid int, is vmmIdentity) (string, func(), error) {
	pidfd, err := pinVMM(pid, is)
	if err != nil {
		return "", nil, err
	}
	defer unix.Close(pidfd)

	root, err := unix.Open(fmt.Sprintf("/proc/%d/root", pid), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", nil, fmt.Errorf("open the VMM's view of its chroot: %w", err)
	}

	if err := unix.PidfdSendSignal(pidfd, 0, nil, 0); err != nil {
		unix.Close(root)

		return "", nil, fmt.Errorf("the VMM pinned as pid %d ended while its view was opened: %w", pid, err)
	}

	return fmt.Sprintf("/proc/self/fd/%d", root), func() { unix.Close(root) }, nil
}

// inVMMNamespace runs fn on a thread of its own that has joined the mount namespace of pid, and
// puts that thread back in its own namespace before it ends. JOINED THROUGH A PIDFD the VMM was
// proved by after it opened (pinVMM, #1687), never through /proc/<pid>, which a reused pid would
// name another process's. CLONE_FS first, so the thread's root
// and working directory are its own and never the process's.
//
// BACK HOME BEFORE IT ENDS: a locked thread is ended with its goroutine, except the process's
// first, which the runtime parks for good; parked in the VMM's namespace it would leave every read
// of /proc/self (whose leader it is) describing the VMM's mounts, and pin the scratch's. A thread
// that cannot go back (setns into a namespace it holds a descriptor to, which nothing measured
// has refused) says so (errThreadNotHome), still locked, so it never runs anything else. NEVER
// UNLOCKED, even back home, since its filesystem attributes stay its own.
func inVMMNamespace(pid int, is vmmIdentity, fn func() error) error {
	errs := make(chan error, 1)

	go func() {
		runtime.LockOSThread()

		errs <- func() error {
			if err := unix.Unshare(unix.CLONE_FS); err != nil {
				return fmt.Errorf("unshare the thread's filesystem attributes: %w", err)
			}

			home, err := unix.Open("/proc/thread-self/ns/mnt", unix.O_RDONLY|unix.O_CLOEXEC, 0)
			if err != nil {
				return fmt.Errorf("open the thread's own mount namespace: %w", err)
			}
			defer unix.Close(home)

			fd, err := pinVMM(pid, is)
			if err != nil {
				return err
			}
			defer unix.Close(fd)

			if err := unix.Setns(fd, unix.CLONE_NEWNS); err != nil {
				return fmt.Errorf("join the VMM's mount namespace: %w", err)
			}

			fnErr := fn()

			if err := unix.Setns(home, unix.CLONE_NEWNS); err != nil {
				return errors.Join(fnErr, fmt.Errorf("%w: %w", errThreadNotHome, err))
			}

			return fnErr
		}()
	}()

	return <-errs
}
