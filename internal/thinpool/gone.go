package thinpool

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// ErrNotGone is a pool whose drive is still there, or whose device-mapper table is still
// loaded: positively present, never a drive that could not be looked at.
var ErrNotGone = errors.New("thinpool: the pool's drive is not gone")

// ProveGone proves a pool's drive is gone for good (#1579): no partition the kernel lists
// carries the pool's labels, wherever it is attached and whatever the configuration
// names; each configured device resolves to nothing, or to a node whose device number
// the kernel lists no device for; and no device-mapper device has the pool's name. A
// device still there, or a pool still loaded, is ErrNotGone; anything that could not be
// looked at is could-not-tell, an error that is not ErrNotGone. Both refuse, so nothing
// a pool's drive still holds is forgotten on a guess.
func ProveGone(ctx context.Context, run Runner, metadata, data string) error {
	if err := noLabelledPartition(); err != nil {
		return err
	}

	for _, device := range []string{metadata, data} {
		if err := deviceGone(device); err != nil {
			return err
		}
	}

	_, err := run(ctx, "dmsetup", "table", PoolName)

	switch {
	case err == nil:
		return fmt.Errorf("%w: device-mapper still has %s loaded; remove it (`dmsetup remove %s`) once nothing "+
			"holds it", ErrNotGone, PoolName, PoolName)
	case noSuchDevice(err):
		return nil
	default:
		return fmt.Errorf("thinpool: whether device-mapper still has %s loaded could not be told: %w", PoolName, err)
	}
}

// noLabelledPartition refuses while any block device the kernel lists is a partition
// named as a pool's (PARTNAME in its uevent): a drive whose links udev never made, or a
// configuration that names other paths, is still found. An entry that cannot be read is
// could-not-tell.
func noLabelledPartition() error {
	class := filepath.Join(sysfsRoot, "class", "block")

	entries, err := os.ReadDir(class)
	if err != nil {
		return fmt.Errorf("thinpool: whether a partition still carries the pool's labels could not be told: %w", err)
	}

	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(class, e.Name(), "uevent"))

		switch {
		case errors.Is(err, fs.ErrNotExist):
			// GONE BETWEEN THE LISTING AND THE READ: a device leaving is no label.
			continue
		case err != nil:
			return fmt.Errorf("thinpool: whether %s carries the pool's labels could not be told: %w", e.Name(), err)
		}

		lines := bufio.NewScanner(bytes.NewReader(raw))
		for lines.Scan() {
			switch lines.Text() {
			case "PARTNAME=" + MetadataLabel, "PARTNAME=" + DataLabel:
				return fmt.Errorf("%w: %s is a partition named %s, which the kernel still lists", ErrNotGone,
					e.Name(), lines.Text()[len("PARTNAME="):])
			}
		}
	}

	return nil
}

// deviceGone answers nil when device resolves to nothing (a by-partlabel link goes with
// its drive), or to a block device node whose number the kernel lists no device for (a
// node left in /dev), judged by number as sameDevice judges, never by the node's name.
func deviceGone(device string) error {
	resolved, err := filepath.EvalSymlinks(device)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("thinpool: whether %s is gone could not be told: %w", device, err)
	}

	number, err := deviceNumber(resolved)
	if err != nil {
		return fmt.Errorf("thinpool: whether %s (%s) is gone could not be told: %w", device, resolved, err)
	}

	_, err = os.Stat(filepath.Join(sysfsRoot, "dev", "block", number))

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("thinpool: whether device %s (%s) is still listed could not be told: %w", number, device,
			err)
	default:
		return fmt.Errorf("%w: %s is %s, device %s, which the kernel still lists", ErrNotGone, device, resolved,
			number)
	}
}

// ProveAnotherPool proves the pool recorded, its metadata partition's partition UUID, gone
// though a drive is at its devices (#1496): the metadata partition there is labelled the
// pool's and carries another UUID, which `thin-pool init` gives every pool anew; no partition
// the kernel lists, labelled as a pool's metadata, carries the recorded one (the old drive
// still attached beside a new one); and device-mapper holds no pool of its name. Anything it
// cannot read is could-not-tell, which proves nothing.
func ProveAnotherPool(ctx context.Context, run Runner, metadata, recorded string) error {
	there, err := Identity(ctx, run, metadata)
	if err != nil {
		return fmt.Errorf("thinpool: which pool the drive at %s holds could not be told: %w", metadata, err)
	}

	if there == recorded {
		return fmt.Errorf("%w: the drive at %s holds the recorded pool %s", ErrNotGone, metadata, recorded)
	}

	names, err := labelledMetadata()
	if err != nil {
		return err
	}

	for _, name := range names {
		fields, _, err := blkid(ctx, run, name)
		if err != nil {
			return fmt.Errorf("thinpool: which pool %s holds could not be told: %w", name, err)
		}

		if fields["PART_ENTRY_UUID"] == recorded {
			return fmt.Errorf("%w: %s is the recorded pool's metadata %s, which the kernel still lists", ErrNotGone,
				name, recorded)
		}
	}

	_, err = run(ctx, "dmsetup", "table", PoolName)

	switch {
	case err == nil:
		return fmt.Errorf("%w: device-mapper still has %s loaded; remove it (`dmsetup remove %s`) once nothing "+
			"holds it", ErrNotGone, PoolName, PoolName)
	case noSuchDevice(err):
		return nil
	default:
		return fmt.Errorf("thinpool: whether device-mapper still has %s loaded could not be told: %w", PoolName, err)
	}
}

// labelledMetadata lists every block device the kernel lists that is a partition named as a
// pool's metadata (PARTNAME in its uevent). An entry that cannot be read is could-not-tell.
func labelledMetadata() ([]string, error) {
	class := filepath.Join(sysfsRoot, "class", "block")

	entries, err := os.ReadDir(class)
	if err != nil {
		return nil, fmt.Errorf("thinpool: which partitions carry the pool's labels could not be told: %w", err)
	}

	var names []string

	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(class, e.Name(), "uevent"))

		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return nil, fmt.Errorf("thinpool: whether %s carries the pool's labels could not be told: %w", e.Name(),
				err)
		}

		lines := bufio.NewScanner(bytes.NewReader(raw))
		for lines.Scan() {
			if lines.Text() == "PARTNAME="+MetadataLabel {
				names = append(names, e.Name())
			}
		}
	}

	return names, nil
}
