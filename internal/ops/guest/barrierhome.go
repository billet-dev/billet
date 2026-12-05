package guest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/agentguest"
	"github.com/junioryono/billet/internal/guestcheckout"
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

// take takes the lock within ctx, and answers what lets it go.
func (l homeLock) take(ctx context.Context) (func(), error) {
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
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

	fd, err := unix.Openat(dir, homeLockFile, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open the home's lock: %w", err)
	}

	for {
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() {
				_ = unix.Flock(fd, unix.LOCK_UN)
				_ = unix.Close(fd)
			}, nil
		}

		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			_ = unix.Close(fd)

			return nil, fmt.Errorf("take the home's lock: %w", err)
		}

		select {
		case <-ctx.Done():
			_ = unix.Close(fd)

			return nil, fmt.Errorf("%w: %w", errHomeBusy, ctx.Err())
		case <-time.After(homeLockPoll):
		}
	}
}

// homeOp runs op under the home's lock, taken within ctx, and answers within ctx: an op that
// outlives ctx is answered as ctx's error and holds the lock until the kernel returns.
func (l homeLock) homeOp(ctx context.Context, op func() error) error {
	unlock, err := l.take(ctx)
	if err != nil {
		return err
	}

	done := make(chan error, 1)

	go func() {
		defer unlock()

		done <- op()
	}()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("the operation on the owner's home did not return within its bound, and holds it until "+
			"it does: %w", ctx.Err())
	}
}

// homeKernel is what the guest's kernel is asked of the owner's home: agentguest's, unless a
// test says otherwise, so a test of what is asked in which order never mounts anything.
type homeKernel struct {
	mount   func(agentauth.GuestHome, string, agentguest.HomeOwner) error
	mounted func(agentauth.GuestHome, string) error
	at      func(string) error
	unmount func(string) error
}

// guestKernel is the guest's own kernel.
var guestKernel = homeKernel{mount: agentguest.MountHome, mounted: agentguest.MountedHome, at: agentguest.HomeAt,
	unmount: agentguest.Unmount}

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
		lock: homeLock{dir: guestcheckout.DefaultBarrierDir}, holders: guestcheckout.HomeHolders{Target: target},
		kernel: guestKernel}
}

// document is the confirmed document parsed, and false where none is kept.
func (h barrierHome) document() (agentauth.GuestHome, bool, error) {
	raw, kept, err := h.held.confirmed()
	if err != nil || !kept {
		return agentauth.GuestHome{}, false, err
	}

	home, err := agentauth.ParseGuestHome(raw)
	if err != nil {
		return agentauth.GuestHome{}, false, errors.New("the home's kept document is not one this guest mounts")
	}

	return home, true, nil
}

// Check is nil when what is mounted at the target is the home the confirmed document names,
// or no home is mounted there; a home mounted with no document kept, or another than the
// document names, could not be mounted back, and is never unmounted.
func (h barrierHome) Check(ctx context.Context) error {
	return h.lock.homeOp(ctx, func() error {
		home, kept, err := h.document()
		if err != nil {
			return err
		}

		if !kept {
			return h.noHome()
		}

		if err := h.kernel.mounted(home, h.target); err != nil && !errors.Is(err, agentguest.ErrNoHome) {
			return err
		}

		return nil
	})
}

// noHome is nil when no home of either kind is mounted at the target.
func (h barrierHome) noHome() error {
	switch err := h.kernel.at(h.target); {
	case errors.Is(err, agentguest.ErrNoHome):
		return nil
	case err != nil:
		return err
	default:
		return errors.New("a home is mounted that no kept document names, so it could not be mounted back")
	}
}

// Holders are every process holding the home.
func (h barrierHome) Holders(ctx context.Context) ([]guestcheckout.Holder, error) {
	return h.holders.List(ctx)
}

// EndHolders ends each of holders that still holds the home.
func (h barrierHome) EndHolders(ctx context.Context, holders []guestcheckout.Holder) error {
	return h.holders.End(ctx, holders)
}

// Unmount drains and unmounts the home, under its lock; one not mounted is nothing to do.
func (h barrierHome) Unmount(ctx context.Context) error {
	return h.lock.homeOp(ctx, func() error { return h.kernel.unmount(h.target) })
}

// Remount mounts the home again from the confirmed document, under its lock, and proves the
// mount is that home; none kept is nothing to do.
func (h barrierHome) Remount(ctx context.Context) error {
	return h.lock.homeOp(ctx, func() error {
		home, kept, err := h.document()
		if err != nil || !kept {
			return err
		}

		if err := h.kernel.mount(home, h.target, h.owner); err != nil {
			return err
		}

		return h.kernel.mounted(home, h.target)
	})
}

// Mounted is nil when the home the confirmed document names is mounted at the target, or no
// document is kept.
func (h barrierHome) Mounted(ctx context.Context) error {
	return h.lock.homeOp(ctx, func() error {
		home, kept, err := h.document()
		if err != nil || !kept {
			return err
		}

		return h.kernel.mounted(home, h.target)
	})
}
