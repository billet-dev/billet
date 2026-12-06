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
// reads again (0.18 s, 72 MiB of the 2 GiB reaching Ceph).
type HeldRootDisk interface {
	// ProveRootDevice answers nil when rdev is the device number of the one mapping of the
	// root disk name, read from the kernel's table now; anything else, could-not-tell
	// among it, is an error.
	ProveRootDevice(ctx context.Context, name string, rdev uint64) error
	// DiscardRootHeld proves the mapping again, unmaps it forced and discards the root
	// disk; a proof it cannot make changes nothing and answers an error.
	DiscardRootHeld(ctx context.Context, name string, rdev uint64) error
}

// heldRoot is a job's root device the node holds open, by its device number.
type heldRoot struct {
	closer io.Closer
	rdev   uint64
}

// heldRoots are the root devices this process holds, by jail id. In memory alone: a node
// started since holds none, and its teardowns take the plain path.
type heldRoots struct {
	mu    sync.Mutex
	roots map[string]heldRoot
}

// openRootDevice opens a root device read-only, never following a link to another file,
// and answers it with its device number, which must be a block device's.
func openRootDevice(path string) (io.Closer, uint64, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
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

	return f, uint64(st.Rdev), nil //nolint:unconvert // Rdev is uint32 on darwin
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
		_ = was.closer.Close()
	}

	p.held.roots[name] = heldRoot{closer: closer, rdev: rdev}
}

// discardHeldRoot discards the root disk of id through the device this process holds for
// it, answering true once it is discarded so. THE PLAIN PATH ON ANYTHING ELSE: no hold, a
// disk that cannot, or a discard that failed closes the descriptor first (a plain unmap
// refuses a device held open) and answers false, so the caller discards as it always did,
// writing back what the host caches. Called only once the VMM is proved gone.
func (p *Provider) discardHeldRoot(ctx context.Context, id string) bool {
	p.held.mu.Lock()
	h, ok := p.held.roots[id]
	delete(p.held.roots, id)
	p.held.mu.Unlock()

	if !ok {
		return false
	}

	held, can := p.disk.(HeldRootDisk)

	var err error
	if can {
		err = held.DiscardRootHeld(ctx, id, h.rdev)
	}

	if closeErr := h.closer.Close(); closeErr != nil {
		p.log.Warn("could not close a held root device", "runner", id, "error", closeErr)
	}

	switch {
	case !can:
		return false
	case err != nil:
		p.log.Warn("could not discard a job's root disk without writing it back; discarding it as before",
			"runner", id, "error", err)

		return false
	}

	return true
}
