//go:build linux

package firecracker

import (
	"errors"
	"fmt"
	"runtime"

	"golang.org/x/sys/unix"
)

// mountInVMM mounts device on target, both paths inside the mount namespace of the VMM pid
// (#514), and gives target's root to uid and gid, the account the VMM runs as: a mount made
// on the host after the VMM started is invisible to it (measured on the reference node,
// 2026-12-03). It follows no link at target.
func mountInVMM(pid int, device, target string, uid, gid int) error {
	return inVMMNamespace(pid, func() error {
		if err := unix.Mount(device, target, "ext4", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC|unix.MS_NOSYMFOLLOW,
			""); err != nil {
			return fmt.Errorf("mount %s on %s: %w", device, target, err)
		}

		return unix.Fchownat(unix.AT_FDCWD, target, uid, gid, unix.AT_SYMLINK_NOFOLLOW)
	})
}

// unmountInVMM unmounts target inside the mount namespace of the VMM pid, one not mounted
// there being success. Never lazy, and following no link: a scratch something in the VMM still
// holds is kept, and asked again.
func unmountInVMM(pid int, target string) error {
	return inVMMNamespace(pid, func() error {
		if err := unix.Unmount(target, unix.UMOUNT_NOFOLLOW); err != nil && !errors.Is(err, unix.EINVAL) &&
			!errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("unmount %s: %w", target, err)
		}

		return nil
	})
}

// scratchMountedIn proves the directory target, as the VMM pid sees it, is the root of device's
// filesystem: what the VMM writes there lands on the scratch and nowhere else. Opened through the
// VMM's own view, following no link.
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
		return fmt.Errorf("the VMM's %s is not the scratch's filesystem, so nothing is captured onto it", target)
	}

	return nil
}

// inVMMNamespace runs fn on a thread of its own that has joined the mount namespace of pid, and
// puts that thread back in its own namespace before it ends. CLONE_FS first, so the thread's root
// and working directory are its own and never the process's.
//
// BACK HOME BEFORE IT ENDS: a locked thread is ended with its goroutine, except the process's
// first, which the runtime parks for good; parked in the VMM's namespace it would leave every
// read of /proc/self (whose leader it is) describing the VMM's mounts, and pin the scratch's.
// NEVER UNLOCKED, even back home, since its filesystem attributes stay its own.
func inVMMNamespace(pid int, fn func() error) error {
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

			fd, err := unix.Open(fmt.Sprintf("/proc/%d/ns/mnt", pid), unix.O_RDONLY|unix.O_CLOEXEC, 0)
			if err != nil {
				return fmt.Errorf("open the VMM's mount namespace: %w", err)
			}
			defer unix.Close(fd)

			if err := unix.Setns(fd, unix.CLONE_NEWNS); err != nil {
				return fmt.Errorf("join the VMM's mount namespace: %w", err)
			}

			fnErr := fn()

			if err := unix.Setns(home, unix.CLONE_NEWNS); err != nil {
				return errors.Join(fnErr, fmt.Errorf("return the thread to its own mount namespace: %w", err))
			}

			return fnErr
		}()
	}()

	return <-errs
}
