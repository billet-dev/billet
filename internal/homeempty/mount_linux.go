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

// ErrThreadNotHome is a thread that mounted a home in a namespace of its own and could not go back
// to its own: it ends with its goroutine, unless it is the process's first, which the runtime parks
// for good, still in that namespace, until the node restarts.
var ErrThreadNotHome = errors.New("homeempty: a thread that emptied a home could not go back to its own mount " +
	"namespace; restart the node")

// EmptyNFS mounts the EFS home a tunnel carries on 127.0.0.1:port at the empty directory dir, in a
// mount namespace of its own that only this call's thread holds, so no other process, and no other
// goroutine of this one, ever sees the home; empties it (Empty) within walk, after proving its root
// is owned by uid, the uid its access point forces; unmounts it; and puts the thread back in its
// own namespace before it ends, as a VMM's scratch is mounted (the firecracker provider's
// inVMMNamespace), since the process's first thread, parked rather than ended, would otherwise
// keep the home's namespace for good. IT RETURNS ONLY ONCE ITS THREAD IS DONE, so its caller's
// directory and its node's one emptying slot outlive it: past hard, the tunnel its caller closed
// there fails whatever the thread is waiting on, a soft mount's call within its own timeouts, and
// the answer is the window's end, whatever the thread said.
func EmptyNFS(walk, hard context.Context, dir string, port int, uid int64) (Result, error) {
	return InNFS(walk, hard, dir, port, uid, Empty)
}

// InNFS is EmptyNFS with do in Empty's place: the home mounted as EmptyNFS mounts it, its root proved
// uid's, and do given that root's descriptor within walk, on the one thread whose namespace holds the
// mount. A live test fills or lists an owner's home through it, so what it reads is what an emptying
// would see. do answers its failure as an error, never by ending its goroutine, and keeps no
// descriptor past its return; one that ends its goroutine anyway is answered as an error, its
// thread put back in its own namespace first.
func InNFS(walk, hard context.Context, dir string, port int, uid int64,
	do func(ctx context.Context, root int) (Result, error),
) (Result, error) {
	type answer struct {
		res Result
		err error
	}

	done := make(chan answer, 1)

	go func() {
		// NEVER UNLOCKED, even back home, since its filesystem attributes stay its own.
		runtime.LockOSThread()

		// ANSWERED HOWEVER IT ENDS: work that ends its goroutine rather than returning still releases its caller,
		// saying whether its thread could go back to its own namespace.
		var restore restoreRecord

		sent := false
		defer func() {
			if !sent {
				done <- answer{err: errors.Join(errors.New("homeempty: the work on the home ended without returning"),
					restore.err)}
			}
		}()

		res, err := inNamespace(walk, dir, port, uid, do, &restore)
		done <- answer{res, err}
		sent = true
	}()

	// JOINED, THEN JUDGED: an answer that arrives as the window ends is never taken for one within it.
	a := <-done

	if err := hard.Err(); err != nil {
		return Result{}, errors.Join(fmt.Errorf("homeempty: the emptying did not end within its window: %w", err),
			a.err)
	}

	return a.res, a.err
}

// restoreRecord is what became of putting a thread back in its own namespace after work that ended its goroutine.
type restoreRecord struct {
	err error
}

// inNamespace is InNFS on its locked thread.
//
// restore records it when work that ended its goroutine left the thread unable to go back to its own namespace.
func inNamespace(ctx context.Context, dir string, port int, uid int64,
	do func(ctx context.Context, root int) (Result, error), restore *restoreRecord,
) (Result, error) {
	if err := unix.Unshare(unix.CLONE_FS); err != nil {
		return Result{}, fmt.Errorf("homeempty: unshare the thread's filesystem attributes: %w", err)
	}

	home, err := unix.Open("/proc/thread-self/ns/mnt", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return Result{}, fmt.Errorf("homeempty: open the thread's own mount namespace: %w", err)
	}
	defer unix.Close(home)

	if err := unix.Unshare(unix.CLONE_NEWNS); err != nil {
		return Result{}, fmt.Errorf("homeempty: a mount namespace of its own: %w", err)
	}

	// BACK HOME EVEN WHEN THE WORK ENDS ITS GOROUTINE rather than returning: deferred after the descriptor's close,
	// so it runs first; a thread that still cannot go back ends with its goroutine, being locked to it.
	returned := false
	defer func() {
		if returned {
			return
		}

		// A THREAD THAT CANNOT GO BACK is ended with its goroutine, locked to it, and said so.
		if err := unix.Setns(home, unix.CLONE_NEWNS); err != nil {
			restore.err = fmt.Errorf("%w: %w", ErrThreadNotHome, err)
		}
	}()

	res, err := mountAndDo(ctx, dir, port, uid, do)
	returned = true

	// BACK HOME BEFORE IT ENDS: the namespace, its last holder gone, goes with the home's mount.
	if homeErr := unix.Setns(home, unix.CLONE_NEWNS); homeErr != nil {
		return Result{}, errors.Join(err, fmt.Errorf("%w: %w", ErrThreadNotHome, homeErr))
	}

	return res, err
}

// mountAndDo is the namespace's work: its mounts made slaves of the host's, so nothing made here
// reaches the host and a host's unmount reaches here; the home mounted at dir, proved uid's, and do
// given its root; and unmounted.
func mountAndDo(ctx context.Context, dir string, port int, uid int64,
	do func(ctx context.Context, root int) (Result, error),
) (Result, error) {
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_SLAVE, ""); err != nil {
		return Result{}, fmt.Errorf("homeempty: make the namespace's mounts slaves of the host's: %w", err)
	}

	opts := "vers=4.1,proto=tcp,port=" + strconv.Itoa(port) + ",addr=127.0.0.1,soft,timeo=100,retrans=1," +
		"rsize=1048576,wsize=1048576,nosharecache"

	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	// ON THIS THREAD, the namespace's only one: a mount made on another would be the host's.
	if err := unix.Mount("127.0.0.1:/", dir, "nfs4", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, opts); err != nil {
		return Result{}, fmt.Errorf("homeempty: mount the home: %w", err)
	}

	// AN UNMOUNT REFUSED LEAVES NOTHING: the namespace goes, with the mount, once its thread is home.
	defer func() {
		if err := unix.Unmount(dir, unix.MNT_DETACH); err != nil {
			return
		}
	}()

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

	return do(ctx, root)
}
