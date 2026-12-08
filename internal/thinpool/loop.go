package thinpool

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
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
// unrecorded: a loop's backing_file names the volume's device by its minor (/dev/dm-<n>),
// and a loop attached holds the volume open, which every discard and removal already
// refuses (closed).

// ErrLoopHeld is a loop over a volume still attached after its detach: something still
// holds the loop open (a VMM, or a process that opened it), so the volume stays as it is
// until the last close lets the loop go.
var ErrLoopHeld = errors.New("thinpool: a loop device over the volume is still held open")

// WithSysBlock answers the pool reading the kernel's block devices under dir rather than
// /sys/block, as a test's host stands in for the kernel's.
func (p *Pool) WithSysBlock(dir string) *Pool {
	p.sysBlock = dir

	return p
}

// AttachDirectLoop attaches a loop device with direct I/O over the volume name and answers
// its path, proved before it is answered: the loop's backing is that volume's device and its
// I/O is direct. A loop attached and not proved is detached again; an error leaves no loop
// over the volume, or says one could not be let go.
func (p *Pool) AttachDirectLoop(ctx context.Context, name string) (string, error) {
	if !validName(name) || name == p.Name {
		return "", fmt.Errorf("thinpool: %q is not a volume name billet makes", name)
	}

	minor, ok, err := p.minorOf(ctx, name)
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
	if err := p.provedLoop(loop, minor); err != nil {
		// THE LOOP ANSWERED IS DETACHED BY ITS NAME TOO: one whose backing does not read as
		// this volume is not among the volume's loops, and would be left attached.
		if base := strings.TrimPrefix(loop, "/dev/"); base != loop && loopName(base) {
			if _, detachErr := p.run(cleanup, "losetup", "-d", loop); detachErr != nil {
				err = errors.Join(err, fmt.Errorf("thinpool: detach %s: %w", loop, detachErr))
			}
		}

		return "", errors.Join(err, p.DetachLoops(cleanup, name))
	}

	return loop, nil
}

// provedLoop answers nil when loop is a loop device whose backing is the device-mapper
// device of minor and whose I/O is direct.
func (p *Pool) provedLoop(loop, minor string) error {
	base := strings.TrimPrefix(loop, "/dev/")
	if base == loop || !loopName(base) {
		return fmt.Errorf("thinpool: losetup answered %q, which is not a loop device", loop)
	}

	backing, err := p.readSys(base, "backing_file")
	if err != nil {
		return err
	}

	if backing != "/dev/dm-"+minor {
		return fmt.Errorf("thinpool: %s is over %q, not the volume's /dev/dm-%s", loop, backing, minor)
	}

	dio, err := p.readSys(base, "dio")
	if err != nil {
		return err
	}

	if dio != "1" {
		return fmt.Errorf("thinpool: %s does not do direct I/O (dio %q), so it would merge nothing", loop, dio)
	}

	return nil
}

// DetachLoops detaches every loop device over the volume name and answers nil only once the
// kernel lists none over it: a volume that does not exist has none, a loop still held open
// is ErrLoopHeld (its detach is deferred to its last close), and a listing that cannot be
// read is an error, never none.
func (p *Pool) DetachLoops(ctx context.Context, name string) error {
	if !validName(name) || name == p.Name {
		return fmt.Errorf("thinpool: %q is not a volume name billet makes", name)
	}

	minor, ok, err := p.minorOf(ctx, name)
	if err != nil || !ok {
		return err
	}

	loops, err := p.loopsOver(minor)
	if err != nil {
		return err
	}

	var errs []error

	for _, loop := range loops {
		if _, err := p.run(ctx, "losetup", "-d", "/dev/"+loop); err != nil {
			errs = append(errs, fmt.Errorf("thinpool: detach %s from %s: %w", loop, name, err))
		}
	}

	// A LOOP LET GO AT ITS LAST CLOSE LEAVES THE LISTING A MOMENT AFTER (its autoclear's
	// teardown is asynchronous: measured on kernel 7.0 on 2026-12-08, a loop read as still
	// attached right after its last close), so the listing is read again for at most
	// openSettle, as closed waits for an open count.
	left, err := p.loopsLeft(ctx, minor)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}

	if len(left) > 0 {
		errs = append(errs, fmt.Errorf("%w: %s over %s", ErrLoopHeld, strings.Join(left, ", "), name))
	}

	return errors.Join(errs...)
}

// loopsLeft is loopsOver read until it lists none or openSettle has passed, every openPoll.
func (p *Pool) loopsLeft(ctx context.Context, minor string) ([]string, error) {
	deadline := time.Now().Add(openSettle)

	for {
		left, err := p.loopsOver(minor)
		if err != nil || len(left) == 0 || time.Now().After(deadline) {
			return left, err
		}

		timer := time.NewTimer(openPoll)
		select {
		case <-ctx.Done():
			timer.Stop()

			return nil, fmt.Errorf("thinpool: read whether a loop is still over the volume: %w", ctx.Err())
		case <-timer.C:
		}
	}
}

// minorOf is the device-mapper minor of name, or false for a device that does not exist.
func (p *Pool) minorOf(ctx context.Context, name string) (string, bool, error) {
	out, err := p.run(ctx, "dmsetup", "info", "-c", "--noheadings", "-o", "minor", name)
	if err != nil {
		if noSuchDevice(err) {
			return "", false, nil
		}

		return "", false, fmt.Errorf("thinpool: read the device number of %s: %w", name, err)
	}

	minor := strings.TrimSpace(string(out))
	if minor == "" || strings.Trim(minor, "0123456789") != "" {
		return "", false, fmt.Errorf("thinpool: %s's minor reads %q, which is not a number", name, minor)
	}

	return minor, true, nil
}

// loopsOver lists the loop devices whose backing is /dev/dm-<minor>, from the kernel's block
// devices; a loop with no backing (detached) is none. Any read but a missing backing_file is
// an error.
func (p *Pool) loopsOver(minor string) ([]string, error) {
	entries, err := os.ReadDir(p.sysBlockDir())
	if err != nil {
		return nil, fmt.Errorf("thinpool: list the kernel's block devices: %w", err)
	}

	var over []string

	for _, e := range entries {
		if !loopName(e.Name()) {
			continue
		}

		backing, err := p.readSys(e.Name(), "backing_file")

		switch {
		case errors.Is(err, os.ErrNotExist):
			continue
		case err != nil:
			return nil, err
		case backing == "/dev/dm-"+minor:
			over = append(over, e.Name())
		}
	}

	return over, nil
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
