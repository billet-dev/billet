package guest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/agentguest"
	"github.com/billet-dev/billet/internal/deadline"
	"github.com/billet-dev/billet/internal/guestcheckout"
)

// homeLockFile is the lock of the owner's home, beside the barrier's journal: ONE OWNER OF
// THE HOME'S MOUNTS ACROSS BOTH SERVICES (#514). The checkout service's unmount and mount
// again, and the receiver's mount of a pushed home, each take it for as long as the kernel
// takes, whatever became of the asker, so none ever runs beside another.
const homeLockFile = "home.lock"

// homeLock is the lock of the owner's home in dir, which only uid owns.
type homeLock struct {
	dir string
	uid uint32
}

// errHomeBusy is a home operation that could not begin within its bound, since an earlier
// one is still in the kernel.
var errHomeBusy = errors.New("an earlier operation on the owner's home has not returned")

// homeLockPoll is how often a held lock of the home is asked for again.
const homeLockPoll = 50 * time.Millisecond

// take takes the lock within ctx, and answers what lets it go: never once ctx has ended, so
// nothing is begun on the home that its asker no longer waits for.
func (l homeLock) take(ctx context.Context) (func(), error) { return l.takeNamed(ctx, homeLockFile) }

// takeNamed is take of the lock file name beside the home's.
func (l homeLock) takeNamed(ctx context.Context, name string) (func(), error) {
	if err := deadline.Passed(ctx, time.Now()); err != nil {
		return nil, fmt.Errorf("%w: %w", errHomeBusy, err)
	}

	if err := guestcheckout.PrivateDir(l.dir); err != nil {
		return nil, fmt.Errorf("make %s: %w", l.dir, err)
	}

	dir, err := unix.Open(l.dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", l.dir, err)
	}
	defer func() { _ = unix.Close(dir) }()

	if err := ownedFD(dir, l.dir, l.uid); err != nil {
		return nil, err
	}

	fd, err := unix.Openat(dir, name, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open the home's %s: %w", name, err)
	}

	for {
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			// NEVER ONCE CTX HAS ENDED, though the lock came free as it did.
			if err := deadline.Passed(ctx, time.Now()); err != nil {
				_ = unix.Close(fd)

				return nil, fmt.Errorf("%w: %w", errHomeBusy, err)
			}

			// UNLOCKED BEFORE IT IS CLOSED: a program being started holds a copy of the descriptor
			// until its exec, and the lock with it, past a close alone.
			return func() {
				_ = unix.Flock(fd, unix.LOCK_UN) //nolint:errcheck // a lock it could not let go of goes with the close.
				_ = unix.Close(fd)
			}, nil
		}

		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			_ = unix.Close(fd)

			return nil, fmt.Errorf("take the home's %s: %w", name, err)
		}

		poll := time.NewTimer(homeLockPoll)

		select {
		case <-ctx.Done():
			poll.Stop()

			_ = unix.Close(fd)

			return nil, fmt.Errorf("%w: %w", errHomeBusy, ctx.Err())
		case <-poll.C:
		}
	}
}

// homeOp runs op under the home's lock, taken within ctx, and answers within ctx: an op that
// outlives ctx is answered as ctx's error and holds the lock until the kernel returns.
func (l homeLock) homeOp(ctx context.Context, op func() error) error {
	return l.homeOpCommitting(ctx, func(func(func() error) error) error { return op() })
}

// errHomeOpAbandoned is a commit asked of an op whose asker gave up on it.
var errHomeOpAbandoned = errors.New("the operation's asker gave up on it before it finished")

// homeOpCommitting is homeOp whose op is given commit, which runs what it is handed, still
// under the lock, only while the asker has not given up on the op, and never once it has: what
// an abandoned op proved is never acted on, by a write its asker no longer stands behind.
func (l homeLock) homeOpCommitting(ctx context.Context, op func(commit func(func() error) error) error) error {
	unlock, err := l.take(ctx)
	if err != nil {
		return err
	}

	var (
		mu                   sync.Mutex
		abandoned, committed bool
	)

	commit := func(fn func() error) error {
		mu.Lock()
		defer mu.Unlock()

		if abandoned {
			return errHomeOpAbandoned
		}

		committed = true

		return fn()
	}

	done := make(chan error, 1)

	// THE LOCK IS LET GO BEFORE THE ANSWER, so the next operation its asker asks finds it free.
	go func() {
		err := op(commit)

		unlock()

		done <- err
	}()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		// AN OP THAT COMMITTED IS WAITED FOR, ITS COMMIT BEING ITS LAST ACT, AND ITS ANSWER TAKEN:
		// what it wrote stands, and its asker is told so. One that did not never will.
		mu.Lock()
		if committed {
			mu.Unlock()

			return <-done
		}

		abandoned = true
		mu.Unlock()

		return fmt.Errorf("the operation on the owner's home did not return within its bound, and holds it until "+
			"it does: %w", ctx.Err())
	}
}

// homeKernel is what the guest's kernel is asked of the owner's home: agentguest's, unless a
// test says otherwise, so a test of what is asked in which order never mounts anything.
type homeKernel struct {
	// mount prepares a home proved mounted, or mounts one; mountNew mounts one where none is,
	// refusing one found there.
	mount    func(agentauth.GuestHome, string, agentguest.HomeOwner) error
	mountNew func(agentauth.GuestHome, string, agentguest.HomeOwner) error
	mounted  func(agentauth.GuestHome, string) error
	at       func(string) error
	mountID  func(string) (uint64, error)
	unmount  func(string, uint64) error
	noneLeft func(string) error
}

// guestKernel is the guest's own kernel.
var guestKernel = homeKernel{mount: agentguest.MountHome, mountNew: agentguest.MountNewHome,
	mounted: agentguest.MountedHome, at: agentguest.HomeAt,
	mountID: agentguest.HomeMountID, unmount: agentguest.UnmountMount, noneLeft: agentguest.NoHomeLeft}

// barrierHome is the owner's home as a suspension's barrier acts on it (#514): mounted at
// target for owner, from the documents held keeps, under lock, its holders found and ended
// through holders.
type barrierHome struct {
	target  string
	owner   agentguest.HomeOwner
	held    heldHome
	lock    homeLock
	holders guestcheckout.HomeHolders
	kernel  homeKernel
}

var _ guestcheckout.Home = barrierHome{}

// newBarrierHome is the guest's home at target for owner.
func newBarrierHome(target string, owner agentguest.HomeOwner) barrierHome {
	return barrierHome{target: target, owner: owner, held: heldHome{dir: defaultHeldHome},
		lock: guestHomeLock(), holders: guestcheckout.HomeHolders{Target: target}, kernel: guestKernel}
}

// guestHomeLock is the one lock of the owner's home that both services take: the barrier's
// and the receiver's are this one, or the home has two owners.
func guestHomeLock() homeLock { return homeLock{dir: guestcheckout.DefaultBarrierDir} }

// settlePending settles a document kept and never confirmed, under the home's lock, which
// its caller holds. ONLY THE RECEIVER MOUNTS FROM A PENDING DOCUMENT, AND ONLY WHERE NO HOME
// IS AT THE TARGET, so a home mounted there now is that document's: it is prepared again (its
// owner's directories, which a receiver that stopped may never have made), proved, and
// confirmed. No home there is nothing mounted from it, and it is dropped. Anything that
// cannot be read leaves it pending, which is could-not-tell to everything that reads it.
func settlePending(held heldHome, kernel homeKernel, target string, owner agentguest.HomeOwner) error {
	raw, pending, err := held.pendingDocument()
	if err != nil || !pending {
		return err
	}

	switch err := kernel.at(target); {
	case errors.Is(err, agentguest.ErrNoHome):
		return held.dropPending()
	case err != nil:
		return err
	}

	home, err := agentauth.ParseGuestHome(raw)
	if err != nil {
		return errors.New("the home's pending document is not one this guest mounts")
	}

	return prepareMounted(kernel, home, target, owner, held.confirm)
}

// prepareMounted proves the home mounted at target is home, prepares it again (its owner's
// directories, made by descriptor, which a receiver that stopped may never have made), proves
// it again, and runs then: NOTHING OF A MOUNT IS CHANGED BEFORE IT IS PROVED THE HOME'S.
func prepareMounted(kernel homeKernel, home agentauth.GuestHome, target string, owner agentguest.HomeOwner,
	then func() error,
) error {
	if err := kernel.mounted(home, target); err != nil {
		return err
	}

	if err := kernel.mount(home, target, owner); err != nil {
		return err
	}

	if err := kernel.mounted(home, target); err != nil {
		return err
	}

	return then()
}

// document is the confirmed document parsed once any pending one is settled, and false where
// none is kept.
func (h barrierHome) document() (agentauth.GuestHome, bool, error) {
	if err := settlePending(h.held, h.kernel, h.target, h.owner); err != nil {
		return agentauth.GuestHome{}, false, fmt.Errorf("a home's document was kept and never confirmed, and could "+
			"not be settled: %w", err)
	}

	raw, kept, err := h.held.confirmed()
	if err != nil || !kept {
		return agentauth.GuestHome{}, false, err
	}

	home, err := agentauth.ParseGuestHome(raw)
	if err != nil {
		return agentauth.GuestHome{}, false, errors.New("the home's confirmed document is not one this guest mounts")
	}

	return home, true, nil
}

// Check reads what is mounted of the home under its lock: a home mounted is one the confirmed
// document names, its mount's id answered; none mounted is answered so. A home mounted with no
// document confirmed, or another than the document names, is an error: a home that could not
// be mounted back is never unmounted.
func (h barrierHome) Check(ctx context.Context) (guestcheckout.HomeState, error) {
	var state guestcheckout.HomeState

	err := h.lock.homeOpCommitting(ctx, func(commit func(func() error) error) error {
		home, kept, err := h.document()
		if err != nil {
			return err
		}

		id, err := h.kernel.mountID(h.target)
		if errors.Is(err, agentguest.ErrNoHome) {
			return commit(func() error {
				state = guestcheckout.HomeState{}

				return nil
			})
		} else if err != nil {
			return err
		}

		if !kept {
			return errors.New("a home is mounted that no confirmed document names, so it could not be mounted back")
		}

		if err := h.kernel.mounted(home, h.target); err != nil {
			return err
		}

		return commit(func() error {
			state = guestcheckout.HomeState{Mounted: true, Mount: id}

			return nil
		})
	})

	return state, err
}

// Flushed is nil once no flush of the home is in the kernel, by its lock taken and let go: one
// asking for it after that reads the journal, which says the barrier holds the guest.
func (h barrierHome) Flushed(ctx context.Context) error {
	unlock, err := h.lock.takeNamed(ctx, homeFlushLockFile)
	if err != nil {
		return err
	}

	unlock()

	return nil
}

// Holders are every process holding the home whose mount is mount.
func (h barrierHome) Holders(ctx context.Context, mount uint64) ([]guestcheckout.Holder, error) {
	return h.holders.List(ctx, mount)
}

// EndHolders ends each of holders that still holds the home whose mount is mount, and answers those
// it signalled.
func (h barrierHome) EndHolders(ctx context.Context, mount uint64, holders []guestcheckout.Holder) (
	[]guestcheckout.Holder, error,
) {
	return h.holders.End(ctx, mount, holders)
}

// Unmount drains and unmounts the home whose mount is mount, under its lock.
func (h barrierHome) Unmount(ctx context.Context, mount uint64) error {
	return h.lock.homeOp(ctx, func() error { return h.kernel.unmount(h.target, mount) })
}

// Unmounted is nil, under its lock, when no document waits to be confirmed (one settled is a
// home mounted, or none), no home is at the target, and none is left in any mount namespace
// the kernel lists.
func (h barrierHome) Unmounted(ctx context.Context) error {
	return h.lock.homeOp(ctx, func() error {
		if err := settlePending(h.held, h.kernel, h.target, h.owner); err != nil {
			return fmt.Errorf("a home's document was kept and never confirmed: %w", err)
		}

		switch err := h.kernel.at(h.target); {
		case errors.Is(err, agentguest.ErrNoHome):
		case err != nil:
			return err
		default:
			return errors.New("a home is mounted")
		}

		return h.kernel.noneLeft(h.target)
	})
}

// Remount mounts the home again from the confirmed document, under its lock, prepares it, and
// proves the mount that home; one mounted already is prepared again and proved. No document
// confirmed is a home that cannot be mounted back.
func (h barrierHome) Remount(ctx context.Context) error {
	return h.lock.homeOp(ctx, func() error {
		home, kept, err := h.document()
		if err != nil {
			return err
		}

		if !kept {
			return errors.New("no confirmed document to mount the home again from")
		}

		// A HOME MOUNTED ALREADY IS PROVED THE CONFIRMED ONE'S BEFORE IT IS PREPARED AGAIN.
		switch err := h.kernel.at(h.target); {
		case err == nil:
			return prepareMounted(h.kernel, home, h.target, h.owner, func() error { return nil })
		case !errors.Is(err, agentguest.ErrNoHome):
			return err
		}

		if err := h.kernel.mountNew(home, h.target, h.owner); err != nil {
			return err
		}

		return h.kernel.mounted(home, h.target)
	})
}

// Mounted proves under its lock that what is mounted is the home expected: with expected, the
// confirmed document's home mounted; without, either it or none. Then it commits then, still
// under the lock and only while its asker stands behind it; an error then answered wraps
// guestcheckout.ErrThen.
func (h barrierHome) Mounted(ctx context.Context, expected bool, then func() error) error {
	return h.lock.homeOpCommitting(ctx, func(commit func(func() error) error) error {
		home, kept, err := h.document()
		if err != nil {
			return err
		}

		switch err := h.kernel.at(h.target); {
		case errors.Is(err, agentguest.ErrNoHome):
			if expected {
				return errors.New("the guest had a home when it was suspended, and none is mounted")
			}
		case err != nil:
			return err
		case !kept:
			return errors.New("a home is mounted that no confirmed document names")
		default:
			if err := h.kernel.mounted(home, h.target); err != nil {
				return err
			}
		}

		return commit(func() error {
			if err := then(); err != nil {
				return fmt.Errorf("%w: %w", guestcheckout.ErrThen, err)
			}

			return nil
		})
	})
}
