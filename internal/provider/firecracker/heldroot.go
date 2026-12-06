package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

// HeldRootDisk is a root disk that can discard a job's own root without writing back what
// the host caches for it (#1554). A killed VMM that is the last to close its root device
// waits, inside its exit, for every dirty page the host holds for that device to be written
// back (measured on the reference node on 2026-12-06: 4.5 s for 2 GiB with nothing queued,
// all of it written to Ceph), and its cgroup holds a process meanwhile. A descriptor the
// node holds on the device makes the VMM's close not the last; the disk then unmaps the
// device forced, which fails what is in flight and drops the dirty pages of a disk nothing
// reads again (0.15-1.2 s in four runs, 68-72 MiB of the 2 GiB reaching Ceph).
type HeldRootDisk interface {
	// ProveRootDevice answers nil when rdev is the device number of the one mapping of the
	// root disk name, read from the kernel's table now; anything else, could-not-tell
	// among it, is an error.
	ProveRootDevice(ctx context.Context, name string, rdev uint64) error
	// DiscardRootHeld proves the mapping again, unmaps it forced and discards the root
	// disk; a proof it cannot make changes nothing and answers an error.
	DiscardRootHeld(ctx context.Context, name string, rdev uint64) error
}

// heldRoot is a job's root device the node holds open, by its device number, and the disk
// that proved it, which alone discards it.
type heldRoot struct {
	closer io.Closer
	rdev   uint64
	disk   HeldRootDisk
}

// heldRoots are the root devices this process holds, by jail id. In memory alone: a node
// started since holds none, and its teardowns take the plain path. The process's own exit
// closes those it still holds, and for a VMM already gone that close is the device's last,
// which writes back what the host caches for it, so a node stopped between a job's end and
// its teardown waits for that write-back as the VMM's exit did before.
type heldRoots struct {
	mu    sync.Mutex
	roots map[string]heldRoot
}

// openRootDevice opens a root device read-only and exclusively, never following a link to
// another file, and answers it with its device number, which must be a block device's.
//
// EXCLUSIVELY, so udev never rescans it. A block device closed after a write (the VMM's at
// its kill, as anyone's) has udev's watch rescan it unless someone holds it exclusively, and
// the rescan writes the device back holding the disk's lock, which holds up the closes and
// the unmap behind it and sends every dirty page to Ceph. Measured on the reference node on
// 2026-12-06 with 2 GiB dirty: a writer killed just after another process's write-close took
// 3.2-9.4 s in bdev_release and its pages were written back; beside an exclusive holder,
// 0.00 s, its pages still dirty. A VMM's own open is not exclusive, and is allowed beside
// it (the writer's was).
func openRootDevice(path string) (io.Closer, uint64, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, 0, err
	}

	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return nil, 0, errors.Join(err, f.Close())
	}

	if st.Mode&unix.S_IFMT != unix.S_IFBLK {
		return nil, 0, errors.Join(fmt.Errorf("%s is not a block device", path), f.Close())
	}

	return f, uint64(st.Rdev), nil //nolint:unconvert,nolintlint // Rdev is int32 on darwin, uint64 on linux
}

// holdRoot holds a job's own root device open, once the disk that mapped it proves it is
// the one mapping of the job's root disk (#1554). A disk that cannot, a device that cannot
// be opened or proved, holds nothing, and the job's teardown takes the plain path: the hold
// is a saving, never a condition of the launch.
func (p *Provider) holdRoot(ctx context.Context, disk RootDisk, name, device string) {
	held, ok := disk.(HeldRootDisk)
	if !ok || device == "" {
		return
	}

	closer, rdev, err := p.openRootDeviceFn(device)
	if err != nil {
		p.log.Warn("could not hold a job's root device; its teardown will write back what the host caches for "+
			"it", "runner", name, "device", device, "error", err)

		return
	}

	if err := held.ProveRootDevice(ctx, name, rdev); err != nil {
		p.log.Warn("could not prove the root device held is the job's own; it is let go of, and the job's "+
			"teardown will write back what the host caches for it", "runner", name, "device", device, "error", err)

		if err := closer.Close(); err != nil {
			p.log.Warn("could not close a root device let go of", "runner", name, "error", err)
		}

		return
	}

	p.held.mu.Lock()
	defer p.held.mu.Unlock()

	if p.held.roots == nil {
		p.held.roots = map[string]heldRoot{}
	}

	if was, ok := p.held.roots[name]; ok {
		p.log.Warn("a launch held a root device for a name already held; the earlier is let go of", "runner", name)

		if err := was.closer.Close(); err != nil {
			p.log.Warn("could not close a held root device", "runner", name, "error", err)
		}
	}

	p.held.roots[name] = heldRoot{closer: closer, rdev: rdev, disk: held}

	p.log.Debug("holding a job's root device", "runner", name, "device", device, "rdev", rdev)
}

// discardHeldRoot discards the root disk of id through the device this process holds for
// it, by the disk that proved the hold, and answers true once it is discarded so; false,
// with no error, when nothing is held for id, and the caller discards as it always did.
//
// A HELD DISCARD THAT FAILS FAILS THE TEARDOWN, and lets go of the device off the caller's
// path: with the VMM gone the descriptor's close is the device's last, which writes back
// everything the host caches for it, and on a cluster slow enough to have failed the
// discard that wait would hold this lease's lock and the node's lifecycle gate with it. The
// jail stays, and the teardown asked again takes the plain path, whose unmap waits out the
// close as it waits out any. The entry is dropped either way, so a retry is never held.
// Called only once the VMM is proved gone.
func (p *Provider) discardHeldRoot(ctx context.Context, id string) (bool, error) {
	p.held.mu.Lock()
	h, ok := p.held.roots[id]
	delete(p.held.roots, id)
	p.held.mu.Unlock()

	if !ok {
		return false, nil
	}

	if err := h.disk.DiscardRootHeld(ctx, id, h.rdev); err != nil {
		go func() {
			if closeErr := h.closer.Close(); closeErr != nil {
				p.log.Warn("could not close a held root device", "runner", id, "error", closeErr)
			}
		}()

		return false, fmt.Errorf("firecracker: discard %s's root disk without writing it back: %w; its device is let "+
			"go of meanwhile, and the teardown asked again discards it as before", id, err)
	}

	p.log.Debug("discarded a job's root disk through its held device", "runner", id)

	// A DEVICE UNMAPPED FORCED IS GONE, so this close writes nothing back (0.13 s measured).
	if err := h.closer.Close(); err != nil {
		p.log.Warn("could not close a held root device", "runner", id, "error", err)
	}

	return true, nil
}
