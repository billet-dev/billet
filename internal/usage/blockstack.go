package usage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// A cgroup's io.stat charges a write once at every block device it passes through:
// a guest's root write on a thin volume is in the volume's line, the thin pool's and
// the pool's drive's (three times, measured on ubuntu-01 on 2026-12-08, kernel
// 7.0.0-44-generic: 9145487360 written in each of dm-9, dm-2 and nvme1n1 for one
// VM), and a direct-io loop over the volume adds a fourth. So a device is counted
// only when it is below no other device the same io.stat names.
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

// countedDevices answers which of devices to count: those no other of them is
// built on. cache holds each device's edges for the length of one sample.
func (r Reader) countedDevices(devices []ioDevice, cache map[string][]string) (func(string) bool, error) {
	lower := map[string]bool{}
	for _, d := range devices {
		stack := []string{d.dev}
		for len(stack) > 0 {
			dev := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			edges, ok := cache[dev]
			if !ok {
				var err error
				if edges, err = r.below(dev); err != nil {
					return nil, err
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

	return func(dev string) bool { return !lower[dev] }, nil
}

// below is what one block device, by MAJ:MIN, is directly made of.
func (r Reader) below(dev string) ([]string, error) {
	entry, err := filepath.EvalSymlinks(r.path(filepath.Join("/sys/dev/block", dev)))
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
		lowerDev, err := r.devFile(r.path(filepath.Join("/sys/class/block", s.Name(), "dev")))
		if err != nil {
			return nil, err
		}
		out = append(out, lowerDev)
	}

	raw, err := r.readAt(filepath.Join(entry, "loop", "backing_file"))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("usage: loop %s's backing file: %w", dev, err)
	default:
		backing, err := r.loopBacking(dev, strings.TrimSuffix(raw, "\n"))
		if err != nil {
			return nil, err
		}
		if backing != "" {
			out = append(out, backing)
		}
	}

	return out, nil
}

// loopBacking is the block device under a loop whose backing file is path: the
// device it is, or the device of the filesystem it is on; "" for a filesystem on no
// block device (major 0: a tmpfs, an overlay), below which nothing is charged.
func (r Reader) loopBacking(dev, path string) (string, error) {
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
	if strings.HasPrefix(backing, "0:") {
		return "", nil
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
	major, minor, ok := strings.Cut(dev, ":")
	if !ok || !decimal(major) || !decimal(minor) {
		return "", fmt.Errorf("usage: %s holds %q, not MAJ:MIN", path, raw)
	}

	return dev, nil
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
