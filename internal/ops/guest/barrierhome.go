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
	mountID func(string) (uint64, error)
	unmount func(string, uint64) error
}

// guestKernel is the guest's own kernel.
var guestKernel = homeKernel{mount: agentguest.MountHome, mounted: agentguest.MountedHome, at: agentguest.HomeAt,
	mountID: agentguest.HomeMountID, unmount: agentguest.UnmountMount}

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

// errHomeUnconfirmed is a home document kept and never confirmed: a mount from it may be under
// way, or may have been left by a receiver that stopped, so what the home is cannot be told.
var errHomeUnconfirmed = errors.New("a home's document was kept and never confirmed, so what is mounted cannot " +
	"be told")

// document is the confirmed document parsed, and false where none is kept; a document kept
// and never confirmed is could-not-tell.
func (h barrierHome) document() (agentauth.GuestHome, bool, error) {
	pending, err := h.held.pending()
	if err != nil {
		return agentauth.GuestHome{}, false, err
	}

	if pending {
		return agentauth.GuestHome{}, false, errHomeUnconfirmed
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
// document confirmed, another than the document names, or a document never confirmed, is an
// error: a home that could not be mounted back is never unmounted.
func (h barrierHome) Check(ctx context.Context) (guestcheckout.HomeState, error) {
	var state guestcheckout.HomeState

	err := h.lock.homeOp(ctx, func() error {
		home, kept, err := h.document()
		if err != nil {
			return err
		}

		id, err := h.kernel.mountID(h.target)
		if errors.Is(err, agentguest.ErrNoHome) {
			return nil
		} else if err != nil {
			return err
		}

		if !kept {
			return errors.New("a home is mounted that no confirmed document names, so it could not be mounted back")
		}

		if err := h.kernel.mounted(home, h.target); err != nil {
			return err
		}

		state = guestcheckout.HomeState{Mounted: true, Mount: id}

		return nil
	})

	return state, err
}

// Holders are every process holding the home.
func (h barrierHome) Holders(ctx context.Context) ([]guestcheckout.Holder, error) {
	return h.holders.List(ctx)
}

// EndHolders ends each of holders that still holds the home.
func (h barrierHome) EndHolders(ctx context.Context, holders []guestcheckout.Holder) error {
	return h.holders.End(ctx, holders)
}

// Unmount drains and unmounts the home whose mount is mount, under its lock.
func (h barrierHome) Unmount(ctx context.Context, mount uint64) error {
	return h.lock.homeOp(ctx, func() error { return h.kernel.unmount(h.target, mount) })
}

// Unmounted is nil when no home of either kind is mounted at the target, under its lock.
func (h barrierHome) Unmounted(ctx context.Context) error {
	return h.lock.homeOp(ctx, func() error {
		switch err := h.kernel.at(h.target); {
		case errors.Is(err, agentguest.ErrNoHome):
			return nil
		case err != nil:
			return err
		default:
			return errors.New("a home is mounted")
		}
	})
}

// Remount mounts the home again from the confirmed document, under its lock, and proves the
// mount that home; one mounted already is proved and left as it is. No document confirmed is
// a home that cannot be mounted back.
func (h barrierHome) Remount(ctx context.Context) error {
	return h.lock.homeOp(ctx, func() error {
		home, kept, err := h.document()
		if err != nil {
			return err
		}

		if !kept {
			return errors.New("no confirmed document to mount the home again from")
		}

		switch err := h.kernel.at(h.target); {
		case errors.Is(err, agentguest.ErrNoHome):
			if err := h.kernel.mount(home, h.target, h.owner); err != nil {
				return err
			}
		case err != nil:
			return err
		}

		return h.kernel.mounted(home, h.target)
	})
}

// Mounted proves under its lock the home the confirmed document names mounted, or, with none
// confirmed, that none was expected and none is mounted; and then runs then, still under the
// lock.
func (h barrierHome) Mounted(ctx context.Context, expected bool, then func() error) error {
	return h.lock.homeOp(ctx, func() error {
		home, kept, err := h.document()
		if err != nil {
			return err
		}

		switch {
		case kept:
			if err := h.kernel.mounted(home, h.target); err != nil {
				return err
			}
		case expected:
			return errors.New("the guest had a home when it was suspended, and none was pushed to it since")
		default:
			if err := h.kernel.at(h.target); !errors.Is(err, agentguest.ErrNoHome) {
				return errors.Join(errors.New("a home is mounted that no confirmed document names"), err)
			}
		}

		return then()
	})
}
