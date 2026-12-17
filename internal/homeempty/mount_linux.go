//go:build linux

package homeempty

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strconv"

	"golang.org/x/sys/unix"
)

// EmptyNFS mounts the EFS home a tunnel carries on 127.0.0.1:port at the empty directory
// dir, in a mount namespace of its own that only this call's thread holds, so no other
// process, and no other goroutine of this one, ever sees the home; empties it (Empty),
// after proving its root is owned by uid, the uid its access point forces; and unmounts it.
// The thread ends with the call, its namespace with it, whatever became of the unmount.
func EmptyNFS(ctx context.Context, dir string, port int, uid int64) (Result, error) {
	type answer struct {
		res Result
		err error
	}

	done := make(chan answer, 1)

	go func() {
		// NEVER UNLOCKED: the thread leaves the process with this goroutine, and the
		// namespace it alone held goes with it.
		runtime.LockOSThread()

		res, err := emptyInNamespace(ctx, dir, port, uid)
		done <- answer{res, err}
	}()

	a := <-done

	return a.res, a.err
}

// emptyInNamespace is EmptyNFS on its locked thread.
func emptyInNamespace(ctx context.Context, dir string, port int, uid int64) (Result, error) {
	if err := unix.Unshare(unix.CLONE_NEWNS); err != nil {
		return Result{}, fmt.Errorf("homeempty: a mount namespace of its own: %w", err)
	}

	// NOTHING MOUNTED HERE REACHES THE HOST'S NAMESPACE.
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return Result{}, fmt.Errorf("homeempty: make the namespace's mounts private: %w", err)
	}

	opts := "vers=4.1,proto=tcp,port=" + strconv.Itoa(port) + ",addr=127.0.0.1,soft,timeo=100,retrans=1," +
		"rsize=1048576,wsize=1048576"

	// ON THIS THREAD, the namespace's only one: a mount made on another would be the host's.
	if err := mountWithin(ctx, dir, opts); err != nil {
		return Result{}, err
	}

	defer func() { _ = unix.Unmount(dir, unix.MNT_DETACH) }()

	root, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return Result{}, fmt.Errorf("homeempty: open the home's root: %w", err)
	}
	defer unix.Close(root)

	var st unix.Stat_t
	if err := unix.Fstat(root, &st); err != nil {
		return Result{}, fmt.Errorf("homeempty: read the home's root: %w", err)
	}

	// THE OWNER'S OWN HOME, as its access point makes it, or nothing is removed.
	if int64(st.Uid) != uid {
		return Result{}, errors.New("homeempty: the home's root is not owned by the uid its access point forces")
	}

	return Empty(ctx, root)
}

// mountWithin mounts the home at dir on this thread. mount(2) is not interrupted by ctx: a soft
// mount (timeo=100, retrans=1) answers within its own timeouts, and ctx's end before it began is
// answered at once.
func mountWithin(ctx context.Context, dir, opts string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := unix.Mount("127.0.0.1:/", dir, "nfs4", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, opts); err != nil {
		return fmt.Errorf("homeempty: mount the home: %w", err)
	}

	return nil
}
