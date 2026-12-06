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
// 2026-12-03). Its thread joins that namespace and is never unlocked, so it ends with its
// goroutine and nothing else of billet's ever runs there.
func mountInVMM(pid int, device, target string, uid, gid int) error {
	return inVMMNamespace(pid, func() error {
		if err := unix.Mount(device, target, "ext4", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
			return fmt.Errorf("mount %s on %s: %w", device, target, err)
		}

		return unix.Chown(target, uid, gid)
	})
}

// unmountInVMM unmounts target inside the mount namespace of the VMM pid, one not mounted
// there being success. Never lazy: a scratch something in the VMM still holds is kept, and
// asked again.
func unmountInVMM(pid int, target string) error {
	return inVMMNamespace(pid, func() error {
		if err := unix.Unmount(target, 0); err != nil && !errors.Is(err, unix.EINVAL) &&
			!errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("unmount %s: %w", target, err)
		}

		return nil
	})
}

// inVMMNamespace runs fn on a thread of its own that has joined the mount namespace of pid,
// and is never handed back. CLONE_FS first, so the thread's root and working directory are
// its own and the namespace's, never the process's.
func inVMMNamespace(pid int, fn func() error) error {
	errs := make(chan error, 1)

	go func() {
		runtime.LockOSThread()

		errs <- func() error {
			if err := unix.Unshare(unix.CLONE_FS); err != nil {
				return fmt.Errorf("unshare the thread's filesystem attributes: %w", err)
			}

			fd, err := unix.Open(fmt.Sprintf("/proc/%d/ns/mnt", pid), unix.O_RDONLY|unix.O_CLOEXEC, 0)
			if err != nil {
				return fmt.Errorf("open the VMM's mount namespace: %w", err)
			}
			defer unix.Close(fd)

			if err := unix.Setns(fd, unix.CLONE_NEWNS); err != nil {
				return fmt.Errorf("join the VMM's mount namespace: %w", err)
			}

			return fn()
		}()
	}()

	return <-errs
}
