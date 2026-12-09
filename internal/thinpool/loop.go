package thinpool

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/loopdev"
)

// A DIRECT-I/O LOOP OVER A VOLUME (#1498). Firecracker opens a job's root without O_DIRECT,
// so the guest's writes reach the volume through the host's page cache, whose writeback
// sends a bio-based device-mapper volume 4 KiB bios it never merges: each first write to a
// 64 KiB block makes the pool copy it from the origin (or zero it) before the 4 KiB lands,
// twice the writes a block's worth of data needs. A loop device with direct I/O over the
// volume merges those bios in its own queue and writes the volume whole blocks. Measured on
// kernel 7.0 on 2026-12-08: 4 KiB buffered writes reached a volume as 8.0-sector bios at a
// factor of 2.00 alone and as 127.9-sector bios at 1.00 through such a loop.
//
// THE KERNEL IS THE RECORD of which loops are over a volume, so a crash leaves none
// unrecorded: a loop's backing device is the volume's device number, and a loop attached
// holds the volume open, which every discard and removal already refuses (closed). The
// number, never the backing_file path, which the kernel prints relative to whoever reads it:
// a loop a node process attached reads `/dm-<n>` once that process's mount namespace ended
// at its restart, and a purge that matched `/dev/dm-<n>` left it attached, its volume held
// and its guest's filesystem named by udev (#1719, on ubuntu-01, 2026-12-09).

// ErrLoopHeld is a loop over a volume still attached after its detach: something still
// holds the loop open (a VMM, or a process that opened it), so the volume stays as it is
// until the last close lets the loop go.
var ErrLoopHeld = errors.New("thinpool: a loop device over the volume is still held open")

// errLoopSettling is a loop the kernel is tearing down (its last close, or its deletion),
// which an open refuses with ENXIO: what it was over cannot be read until it is gone, so it is
// waited out, and past the wait it is could-not-tell, never none.
var errLoopSettling = loopdev.ErrSettling

// errLoopUnread is a loop whose status was not read within its bound (#1837): reading it stats
// its backing, which over a hung network file never answers, and the ioctl does not honour a
// context. Could-not-tell, never none; while that read still waits, the loop is not read again.
var errLoopUnread = errors.New("thinpool: a loop device's status was not read within its bound")

// loopReadBound bounds one read of a loop's status, or its detach.
const loopReadBound = 10 * time.Second

// loopReads are the loops a read still waits on, past its bound, by their sysfs path: the
// host's, whichever Pool reads them, since every Pool on a host reads the same kernel's loops.
type loopReads struct {
	mu      sync.Mutex
	reading map[string]bool
}

var hostLoopReads = &loopReads{reading: map[string]bool{}}

// within runs read, the one read of loop's status or detach, waiting for it at most bound:
// past it, the read goes on alone and loop is errLoopUnread; and loop asked while any read of
// it still goes on, past its bound or not, is errLoopUnread at once, never a second read
// beside it. Every caller holds the disk's lock, so two reads of one loop meet only past a
// bound.
func (r *loopReads) within(loop string, bound time.Duration, read func()) error {
	r.mu.Lock()

	if r.reading[loop] {
		r.mu.Unlock()

		return fmt.Errorf("%w: %s's last read still waits", errLoopUnread, loop)
	}

	r.reading[loop] = true
	r.mu.Unlock()

	done := make(chan struct{})

	go func() {
		defer close(done)

		read()

		r.mu.Lock()
		delete(r.reading, loop)
		r.mu.Unlock()
	}()

	timer := time.NewTimer(bound)
	defer timer.Stop()

	select {
	case <-done:
		return nil
	case <-timer.C:
		return fmt.Errorf("%w: %s, within %s", errLoopUnread, loop, bound)
	}
}

// WithLoopDetach answers the pool letting go of a loop over a device through detach rather
// than the kernel's LOOP_CLR_FD, as a test's host stands in for the kernel's.
func (p *Pool) WithLoopDetach(detach func(loop, dev string) (bool, error)) *Pool {
	p.loopDetach = detach

	return p
}

// WithLoopReadBound answers the pool waiting bound for a loop's read rather than loopReadBound.
func (p *Pool) WithLoopReadBound(bound time.Duration) *Pool {
	p.readBound = bound

	return p
}

// loopKey names loop among the reads that still wait: its sysfs path.
func (p *Pool) loopKey(loop string) string { return filepath.Join(p.sysBlockDir(), loop) }

func (p *Pool) readWithin() time.Duration {
	if p.readBound > 0 {
		return p.readBound
	}

	return loopReadBound
}

// kernelLoopBacking is loop's backing device number, as the kernel's status answers it.
func kernelLoopBacking(loop string) (string, bool, error) {
	return loopdev.Backing("/dev/" + loop)
}

// detachOver lets go of loop only if it is still backed by dev, on the descriptor that read it
// (#1837), within its bound, and answers whether it asked. A detach past its bound may still
// let go of the loop later, which is safe: it holds the descriptor it read throughout, so it
// lets go of nothing but the loop it proved over dev.
func (p *Pool) detachOver(loop, dev string) (bool, error) {
	detach := p.loopDetach
	if detach == nil {
		detach = func(loop, dev string) (bool, error) { return loopdev.DetachIfOver("/dev/"+loop, dev) }
	}

	var (
		detached bool
		err      error
	)

	if unread := hostLoopReads.within(p.loopKey(loop), p.readWithin(), func() { detached, err = detach(loop, dev) }); unread != nil {
		return false, unread
	}

	return detached, err
}

// WithSysBlock answers the pool reading the kernel's block devices under dir rather than
// /sys/block, as a test's host stands in for the kernel's.
func (p *Pool) WithSysBlock(dir string) *Pool {
	p.sysBlock = dir

	return p
}

// WithLoopBacking answers the pool reading each loop's backing device number through backing
// rather than the kernel's LOOP_GET_STATUS64, as a test's host stands in for the kernel's.
func (p *Pool) WithLoopBacking(backing func(loop string) (string, bool, error)) *Pool {
	p.loopBacking = backing

	return p
}

// backingOf is the device number of loop's backing, and false for a loop backed by nothing,
// read within its bound (#1837).
func (p *Pool) backingOf(loop string) (string, bool, error) {
	read := p.loopBacking
	if read == nil {
		read = kernelLoopBacking
	}

	var (
		backing string
		bound   bool
		err     error
	)

	if unread := hostLoopReads.within(p.loopKey(loop), p.readWithin(), func() { backing, bound, err = read(loop) }); unread != nil {
		return "", false, unread
	}

	return backing, bound, err
}

// AttachDirectLoop attaches a loop device with direct I/O over the volume name and answers
// its path, proved before it is answered: the loop's backing is that volume's device and its
// I/O is direct. A loop attached and not proved is detached again; an error leaves no loop
// over the volume, or says one could not be let go.
func (p *Pool) AttachDirectLoop(ctx context.Context, name string) (string, error) {
	if !validName(name) || name == p.Name {
		return "", fmt.Errorf("thinpool: %q is not a volume name billet makes", name)
	}

	dev, ok, err := p.devOf(ctx, name)
	switch {
	case err != nil:
		return "", err
	case !ok:
		return "", fmt.Errorf("thinpool: %s does not exist, so no loop is attached over it", name)
	}

	// A LOOP THE KERNEL ATTACHED IS LET GO EVEN WHEN THE LAUNCH WAS CANCELLED, as removeFresh
	// lets its volume go: the purge would find it, but only once the volume is discarded.
	cleanup := context.WithoutCancel(ctx)

	out, err := p.run(ctx, "losetup", "--find", "--show", "--direct-io=on", "/dev/mapper/"+name)
	if err != nil {
		return "", errors.Join(fmt.Errorf("thinpool: attach a direct-I/O loop over %s: %w", name, err),
			p.DetachLoops(cleanup, name))
	}

	loop := strings.TrimSpace(string(out))
	if observed, err := p.provedLoop(loop, dev); err != nil {
		// THE LOOP ANSWERED IS LET GO OF TOO, ONLY WHILE IT IS OVER THE DEVICE ITS READ NAMED,
		// on the descriptor that reads it (#1837): one whose backing reads as another device (a
		// /dev/mapper link that named another) is not among the volume's loops and would be
		// left attached, while one whose read could not tell is let go of by nothing here,
		// since its number may already be another launch's; the volume's listing finds it if
		// it is the volume's.
		if observed != "" && observed != loopdev.NoBacking {
			if _, detachErr := p.detachOver(strings.TrimPrefix(loop, "/dev/"), observed); detachErr != nil {
				err = errors.Join(err, fmt.Errorf("thinpool: detach %s: %w", loop, detachErr))
			}
		}

		return "", errors.Join(err, p.DetachLoops(cleanup, name))
	}

	return loop, nil
}

// provedLoop answers nil when loop is a loop device whose backing is the device dev
// (`MAJOR:MINOR`) and whose I/O is direct. A loop not proved is answered with the device its
// read named it over, "" when the read named none or could not tell, and loopdev.NoBacking for
// a loop over a regular file, which is not let go of on that word alone.
func (p *Pool) provedLoop(loop, dev string) (string, error) {
	base := strings.TrimPrefix(loop, "/dev/")
	if base == loop || !loopName(base) {
		return "", fmt.Errorf("thinpool: losetup answered %q, which is not a loop device", loop)
	}

	backing, bound, err := p.backingOf(base)
	switch {
	case err != nil:
		return "", err
	case !bound:
		return "", fmt.Errorf("thinpool: %s is backed by nothing, not the volume's device %s", loop, dev)
	case backing != dev:
		return backing, fmt.Errorf("thinpool: %s is over device %s, not the volume's %s", loop, backing, dev)
	}

	dio, err := p.readSys(base, "dio")
	if err != nil {
		return dev, err
	}

	if dio != "1" {
		return dev, fmt.Errorf("thinpool: %s does not do direct I/O (dio %q), so it would merge nothing", loop, dio)
	}

	return "", nil
}

// DetachLoops detaches every loop device over the volume name and answers nil only once the
// kernel lists none over it: a volume that does not exist has none, a loop still held open
// is ErrLoopHeld (its detach is deferred to its last close), and a listing that cannot be
// read is an error, never none.
func (p *Pool) DetachLoops(ctx context.Context, name string) error {
	if !validName(name) || name == p.Name {
		return fmt.Errorf("thinpool: %q is not a volume name billet makes", name)
	}

	dev, ok, err := p.devOf(ctx, name)
	if err != nil || !ok {
		return err
	}

	loops, _, err := p.loopsOver(dev)
	if err != nil {
		return err
	}

	var errs []error

	// ON THE DESCRIPTOR THAT READ IT (#1837): a loop torn down after the listing, by an
	// autoclear at its last close, may have its number taken by another launch's attach, which
	// a detach by name would let go of; one no longer over the volume is not detached.
	for _, loop := range loops {
		if _, err := p.detachOver(loop, dev); err != nil && !errors.Is(err, errLoopSettling) {
			errs = append(errs, fmt.Errorf("thinpool: detach %s from %s: %w", loop, name, err))
		}
	}

	// A LOOP LET GO AT ITS LAST CLOSE LEAVES THE LISTING A MOMENT AFTER (its autoclear's
	// teardown is asynchronous: measured on kernel 7.0 on 2026-12-08, a loop read as still
	// attached right after its last close), so the listing is read again for at most
	// openSettle, as closed waits for an open count.
	left, settling, err := p.loopsLeft(ctx, dev)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}

	if len(left) > 0 {
		errs = append(errs, fmt.Errorf("%w: %s over %s", ErrLoopHeld, strings.Join(left, ", "), name))
	}

	// A LOOP STILL BEING TORN DOWN past the wait may be this volume's: could-not-tell, never none.
	if len(settling) > 0 {
		errs = append(errs, fmt.Errorf("%w: %s, so whether a loop is still over %s cannot be told",
			errLoopSettling, strings.Join(settling, ", "), name))
	}

	return errors.Join(errs...)
}

// loopsLeft is loopsOver read until it lists no loop over dev and none being torn down, or
// openSettle has passed, every openPoll.
func (p *Pool) loopsLeft(ctx context.Context, dev string) ([]string, []string, error) {
	deadline := time.Now().Add(openSettle)

	for {
		left, settling, err := p.loopsOver(dev)
		if err != nil || len(left)+len(settling) == 0 || time.Now().After(deadline) {
			return left, settling, err
		}

		timer := time.NewTimer(openPoll)
		select {
		case <-ctx.Done():
			timer.Stop()

			return nil, nil, fmt.Errorf("thinpool: read whether a loop is still over the volume: %w", ctx.Err())
		case <-timer.C:
		}
	}
}

// devOf is the device number of name (`MAJOR:MINOR`), or false for a device that does not
// exist.
func (p *Pool) devOf(ctx context.Context, name string) (string, bool, error) {
	out, err := p.run(ctx, "dmsetup", "info", "-c", "--noheadings", "-o", "major,minor", name)
	if err != nil {
		if noSuchDevice(err) {
			return "", false, nil
		}

		return "", false, fmt.Errorf("thinpool: read the device number of %s: %w", name, err)
	}

	dev := strings.TrimSpace(string(out))

	major, minor, ok := strings.Cut(dev, ":")
	if !ok || major == "" || minor == "" || strings.Trim(major+minor, "0123456789") != "" {
		return "", false, fmt.Errorf("thinpool: %s's device number reads %q, which is not MAJOR:MINOR", name, dev)
	}

	return dev, true, nil
}

// loopsOver lists the loop devices whose backing is the device dev (`MAJOR:MINOR`), from the
// kernel's block devices and each loop's status, and apart those being torn down, which cannot
// say. A loop with no `loop` group in sysfs is bound to nothing and is not opened at all, so a
// listing never reads through an unrelated loop's backing it need not; any other read that
// fails is an error, never none.
func (p *Pool) loopsOver(dev string) ([]string, []string, error) {
	entries, err := os.ReadDir(p.sysBlockDir())
	if err != nil {
		return nil, nil, fmt.Errorf("thinpool: list the kernel's block devices: %w", err)
	}

	var over, settling []string

	for _, e := range entries {
		if !loopName(e.Name()) {
			continue
		}

		bound, err := p.loopBound(e.Name())
		if err != nil {
			return nil, nil, err
		}

		if !bound {
			continue
		}

		backing, bound, err := p.backingOf(e.Name())

		switch {
		case errors.Is(err, errLoopSettling):
			settling = append(settling, e.Name())
		case errors.Is(err, os.ErrNotExist):
			// GONE BETWEEN THE TWO READS, or a /dev without it: only the first is none.
			if stillBound, serr := p.loopBound(e.Name()); serr != nil || stillBound {
				return nil, nil, errors.Join(err, serr)
			}
		case err != nil:
			return nil, nil, err
		case bound && backing == dev:
			over = append(over, e.Name())
		}
	}

	return over, settling, nil
}

// loopBound answers whether the kernel lists loop as bound: its sysfs `loop` group exists
// only while it is.
func (p *Pool) loopBound(loop string) (bool, error) {
	_, err := os.Stat(filepath.Join(p.sysBlockDir(), loop, "loop"))

	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("thinpool: read whether %s is bound: %w", loop, err)
	}

	return true, nil
}

// readSys reads loop's attribute attr (/sys/block/<loop>/loop/<attr>), trimmed.
func (p *Pool) readSys(loop, attr string) (string, error) {
	b, err := os.ReadFile(filepath.Join(p.sysBlockDir(), loop, "loop", attr))
	if err != nil {
		return "", fmt.Errorf("thinpool: read %s's %s: %w", loop, attr, err)
	}

	return strings.TrimSpace(string(b)), nil
}

func (p *Pool) sysBlockDir() string {
	if p.sysBlock == "" {
		return "/sys/block"
	}

	return p.sysBlock
}

// loopName reports whether s is a loop device's kernel name, loop<n>.
func loopName(s string) bool {
	n := strings.TrimPrefix(s, "loop")

	return n != s && n != "" && strings.Trim(n, "0123456789") == ""
}
