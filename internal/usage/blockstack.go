package usage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/junioryono/billet/internal/loopdev"
)

// A cgroup's io.stat charges a write once at every block device it passes through:
// a guest's root write on a thin volume is in the volume's line, the thin pool's and
// the pool's drive's (three times, measured on ubuntu-01 on 2026-12-08, kernel
// 7.0.0-44-generic: 9145487360 written in each of dm-9, dm-2 and nvme1n1 for one
// VM), and a direct-io loop's worker is charged to the cgroup that issued the write,
// so a loop over the volume adds its own line (measured on billet-testenv on
// 2026-12-08, kernel 7.0: a loop, a dm device and a loop under it each charged the
// same 64 MiB). So a device is counted only when it is below no other device the
// same io.stat names, nor any the job's earlier reads found it below.
//
// BELOW IS WALKED DOWNWARD, from each listed device to what it is made of, never
// upward through holders/: a loop is no holder of the device it is backed by (the
// thin volume's holders/ is empty with a loop on it, measured on billet-testenv on
// 2026-12-08). The edges are a dm or md device's slaves/, a partition's whole disk
// (io.stat names disks, never partitions), and a loop's backing: the device its
// backing file is (a block device's own number) or is on (a regular file's
// filesystem). A device whose sysfs entry cannot be read, a gone one included, is
// could-not-tell for the whole read, never counted on a guess: the job's running
// maximum would keep even one over-count.
//
// AN EDGE THAT GOES leaves both its ends' totals in io.stat, which count from the
// cgroup's start: a loop detached, an md member removed, a dm table reloaded. The
// lower device would then read as a top and add its whole history, so what a job's
// read found below once stays below for the job's life (stackMemory). A loop device
// with bytes and no backing any more is counted alone only where the job saw what
// backed it, which its memory keeps below; anywhere else it is could-not-tell.

// loopMajor is the loop driver's block major (LOOP_MAJOR).
const loopMajor = "7"

// stackMemory is what one job's reads found below another device, which is never
// counted again for that job. A Monitor gives each job its own.
type stackMemory struct {
	mu    sync.Mutex
	below map[string]bool
	// backed are the loops whose backing a read of the job's found, so whatever
	// was beneath them is in below.
	backed map[string]bool
}

// carried is memory as a checkpoint holds it, or nil for none or nothing in it.
func (memory *stackMemory) carried() *CarriedStack {
	if memory == nil {
		return nil
	}
	memory.mu.Lock()
	defer memory.mu.Unlock()
	if len(memory.below) == 0 && len(memory.backed) == 0 {
		return nil
	}
	c := &CarriedStack{Below: []string{}}
	for dev := range memory.below {
		c.Below = append(c.Below, dev)
	}
	for dev := range memory.backed {
		c.Backed = append(c.Backed, dev)
	}
	slices.Sort(c.Below)
	slices.Sort(c.Backed)

	return c
}

// carry takes in what a checkpoint carried.
func (memory *stackMemory) carry(c *CarriedStack) {
	if c == nil {
		return
	}
	memory.mu.Lock()
	defer memory.mu.Unlock()
	if memory.below == nil {
		memory.below = map[string]bool{}
	}
	if memory.backed == nil {
		memory.backed = map[string]bool{}
	}
	for _, dev := range c.Below {
		memory.below[dev] = true
	}
	for _, dev := range c.Backed {
		memory.backed[dev] = true
	}
}

// errLoopDetached is a loop device with no backing file: detached, or never bound.
var errLoopDetached = errors.New("usage: a loop device has no backing file")

// countedDevices answers which of devices to count: those no other of them is
// built on, nor any device memory says one was found below. cache holds each
// device's edges for the length of one sample.
func (r Reader) countedDevices(devices []ioDevice, cache map[string][]string, memory *stackMemory,
) (func(string) bool, error) {
	var backed map[string]bool
	if memory != nil {
		memory.mu.Lock()
		backed = make(map[string]bool, len(memory.backed))
		for dev := range memory.backed {
			backed[dev] = true
		}
		memory.mu.Unlock()
	}
	seenBacked := map[string]bool{}
	lower := map[string]bool{}
	for _, d := range devices {
		stack := []string{d.dev}
		for len(stack) > 0 {
			dev := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			edges, ok := cache[dev]
			if !ok {
				var err error
				edges, err = r.below(dev)
				// A LOOP WITH NOTHING BEHIND IT is nothing below, while it has carried
				// nothing, or once the job's memory holds what backed it; one with bytes
				// and no backing the job ever saw was backed by something whose total
				// stands, and cannot be told.
				if errors.Is(err, errLoopDetached) && dev == d.dev && (d.read == 0 && d.written == 0 || backed[dev]) {
					edges, err = nil, nil
				}
				if err != nil {
					return nil, err
				}
				if major, _, _ := strings.Cut(dev, ":"); major == loopMajor && len(edges) > 0 {
					seenBacked[dev] = true
				}
				cache[dev] = edges
			}
			for _, e := range edges {
				if !lower[e] {
					lower[e] = true
					stack = append(stack, e)
				}
			}
		}
	}

	if memory == nil {
		return func(dev string) bool { return !lower[dev] }, nil
	}
	memory.mu.Lock()
	if memory.below == nil {
		memory.below = map[string]bool{}
	}
	for dev := range lower {
		memory.below[dev] = true
	}
	if memory.backed == nil {
		memory.backed = map[string]bool{}
	}
	for dev := range seenBacked {
		memory.backed[dev] = true
	}
	below := make(map[string]bool, len(memory.below))
	for dev := range memory.below {
		below[dev] = true
	}
	memory.mu.Unlock()

	return func(dev string) bool { return !below[dev] }, nil
}

// below is what one block device, by MAJ:MIN, is directly made of.
func (r Reader) below(dev string) ([]string, error) {
	entry, err := filepath.EvalSymlinks(r.path("/sys/dev/block/" + dev))
	if err != nil {
		return nil, fmt.Errorf("usage: block device %s: %w", dev, err)
	}

	var out []string

	// A PARTITION'S I/O IS ITS DISK'S in io.stat, and the disk is the next layer.
	if _, err := os.Lstat(filepath.Join(entry, "partition")); err == nil {
		disk, err := r.devFile(filepath.Join(filepath.Dir(entry), "dev"))
		if err != nil {
			return nil, err
		}
		out = append(out, disk)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("usage: block device %s: %w", dev, err)
	}

	slaves, err := os.ReadDir(filepath.Join(entry, "slaves"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("usage: block device %s's slaves: %w", dev, err)
	}
	for _, s := range slaves {
		if strings.ContainsAny(s.Name(), "/") || s.Name() == "." || s.Name() == ".." {
			return nil, fmt.Errorf("usage: block device %s names a slave %q", dev, s.Name())
		}
		lowerDev, err := r.devFile(r.path("/sys/class/block/" + s.Name() + "/dev"))
		if err != nil {
			return nil, err
		}
		out = append(out, lowerDev)
	}

	raw, err := r.readAt(filepath.Join(entry, "loop", "backing_file"))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if major, _, _ := strings.Cut(dev, ":"); major == loopMajor {
			return nil, fmt.Errorf("%w: %s", errLoopDetached, dev)
		}
	case err != nil:
		return nil, fmt.Errorf("usage: loop %s's backing file: %w", dev, err)
	default:
		backing, err := r.loop(dev, entry, strings.TrimSuffix(raw, "\n"))
		if err != nil {
			return nil, err
		}
		if backing != "" {
			out = append(out, backing)
		}
	}

	return out, nil
}

// loop is the block device under a loop whose backing file is path: the device it
// is, or the device of the filesystem it is on; "" for a file on a tmpfs or a
// ramfs, below which nothing is charged.
//
// A LOOP OVER A BLOCK DEVICE IS NAMED BY THE KERNEL'S DEVICE NUMBER for its backing
// (LOOP_GET_STATUS64's lo_rdevice), never its path: backing_file is printed relative
// to whoever reads it, so a loop a node process attached reads `/dm-<n>` once that
// process's mount namespace ended, which names nothing here (#1719, #1837). Only a
// loop over a regular file is followed by its path. The status is read on the loop
// opened read-only, which raises no change event; a loop the kernel is tearing down
// refuses the open and is read as detached, as one whose backing_file has gone is,
// and should the sampler's close be the last of a loop asked to let go, the teardown
// runs at it rather than at the other opener's.
//
// ONLY A DIRECT-IO LOOP: a buffered one's writes sit dirty in its backing file's
// page cache, charged to the job's memory too, so file_dirty would count them a
// second time beside the loop's own line until the backing is written back, and
// the job's maximum would keep that. The kernel falls back to buffered IO when the
// backing's block size does not fit, and loop/dio says which it did.
func (r Reader) loop(dev, entry, path string) (string, error) {
	dio, err := r.readAt(filepath.Join(entry, "loop", "dio"))
	if err != nil {
		return "", fmt.Errorf("usage: loop %s's dio: %w", dev, err)
	}
	if strings.TrimSuffix(dio, "\n") != "1" {
		return "", fmt.Errorf("usage: loop %s is not direct-io, so its writes are dirty in its backing's cache too", dev)
	}
	status := r.LoopStatus
	if status == nil {
		status = func(loop string) (string, bool, error) { return loopdev.Backing(r.path("/dev/" + loop)) }
	}
	rdev, bound, err := status(filepath.Base(entry))
	switch {
	case errors.Is(err, loopdev.ErrSettling):
		return "", fmt.Errorf("%w: %s, being torn down", errLoopDetached, dev)
	case err != nil:
		return "", fmt.Errorf("usage: loop %s's status: %w", dev, err)
	case !bound:
		return "", fmt.Errorf("%w: %s", errLoopDetached, dev)
	case rdev != loopdev.NoBacking:
		if !majMin(rdev) {
			return "", fmt.Errorf("usage: loop %s's backing device reads %q, not MAJ:MIN", dev, rdev)
		}

		return rdev, nil
	}
	if !strings.HasPrefix(path, "/") || strings.HasSuffix(path, " (deleted)") {
		return "", fmt.Errorf("usage: loop %s's backing file %q cannot be followed", dev, path)
	}
	resolve := r.LoopBacking
	if resolve == nil {
		resolve = r.statBacking
	}
	backing, err := resolve(path)
	if err != nil {
		return "", fmt.Errorf("usage: loop %s's backing file %s: %w", dev, path, err)
	}

	return backing, nil
}

// devFile reads a sysfs dev file, "MAJ:MIN\n".
func (r Reader) devFile(path string) (string, error) {
	raw, err := r.readAt(path)
	if err != nil {
		return "", fmt.Errorf("usage: %w", err)
	}
	dev := strings.TrimSuffix(raw, "\n")
	if !majMin(dev) {
		return "", fmt.Errorf("usage: %s holds %q, not MAJ:MIN", path, raw)
	}

	return dev, nil
}

// majMin says dev is a device number as sysfs and io.stat write one.
func majMin(dev string) bool {
	major, minor, ok := strings.Cut(dev, ":")

	return ok && decimal(major) && decimal(minor)
}

// readAt reads a file by its whole path, already under Root.
func (r Reader) readAt(path string) (string, error) {
	readFile := r.ReadFile
	if readFile == nil {
		readFile = os.ReadFile
	}
	b, err := readFile(path)

	return string(b), err
}
