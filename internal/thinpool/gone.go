package thinpool

import (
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

// ProveGone proves a pool's drive is gone for good (#1579): neither of its devices
// resolves to a block device the kernel lists, and no device-mapper device has the
// pool's name. A device that still resolves, or a pool still loaded, is ErrNotGone; one
// that could not be looked at is could-not-tell, an error that is not ErrNotGone. Both
// refuse, so nothing a pool's drive still holds is forgotten on a guess.
func ProveGone(ctx context.Context, run Runner, metadata, data string) error {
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

// deviceGone answers nil when device resolves to nothing, or to a node the kernel lists
// as no block device: a by-id link goes with its drive, and a node left in /dev names
// nothing once the kernel's class lists no device of its name.
func deviceGone(device string) error {
	resolved, err := filepath.EvalSymlinks(device)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("thinpool: whether %s is gone could not be told: %w", device, err)
	}

	_, err = os.Stat(filepath.Join(sysfsRoot, "class", "block", filepath.Base(resolved), "dev"))

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("thinpool: whether %s (%s) is still a block device could not be told: %w", device,
			resolved, err)
	default:
		return fmt.Errorf("%w: %s is %s, a block device the kernel still lists", ErrNotGone, device, resolved)
	}
}
