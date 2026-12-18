package tart

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// storeVolume is what the volume a configured store is on says of itself (#1460): its mount point, its
// filesystem type, whether it ignores ownership or is the root filesystem, and the store directory's device,
// owner and kind.
type storeVolume struct {
	Mount         string
	FSType        string
	IgnoresOwners bool
	RootFS        bool
	Device        uint64
	UID           uint32
	IsDir         bool
}

// errStoreVolume is a configured store that is not on a volume billet keeps a store on, or whose volume is no
// longer the one the node started with.
var errStoreVolume = errors.New("tart: the configured store is not on its own volume as billet requires")

// judgeStoreVolume refuses a store that is not a directory of this account's on a mounted APFS volume of its own
// that honours ownership (measured on macos-01, 2026-12-18): never the boot volume or its data volume, since the
// store exists to keep the internal disk's writes off it, and never a volume mounted ignoring ownership, on which
// every account on the Mac could write the store and an owner's check passes for anyone.
func judgeStoreVolume(dir string, v storeVolume) error {
	switch {
	case !v.IsDir:
		return fmt.Errorf("%w: %s is not a directory", errStoreVolume, dir)
	case v.RootFS || v.Mount == "/" || strings.HasPrefix(v.Mount, "/System/Volumes/"):
		return fmt.Errorf("%w: %s is on the boot volume (mounted at %s); put it on a volume of its own, such as an "+
			"external drive, which is what node.tart.storage_dir is for", errStoreVolume, dir, v.Mount)
	case v.FSType != "apfs":
		return fmt.Errorf("%w: %s is on a %s volume, and tart clones a VM by clonefile(2), which needs APFS",
			errStoreVolume, dir, v.FSType)
	case v.IgnoresOwners:
		return fmt.Errorf("%w: %s is on a volume mounted ignoring ownership, so every account on this Mac could "+
			"write the store; turn ownership on with `sudo diskutil enableOwnership %s`", errStoreVolume, dir,
			v.Mount)
	case v.UID != uint32(os.Getuid()):
		return fmt.Errorf("%w: %s is owned by uid %d, not this node's account (uid %d)", errStoreVolume, dir, v.UID,
			os.Getuid())
	}

	return nil
}

// checkStore is nil where the store is the one the node started with: no configured store, or one whose volume is
// still mounted where it was, under the same device. Anything else is could-not-tell, so List errors rather than
// answering empty when the volume went away, which would free every lease its guests hold.
func (p *Provider) checkStore() error {
	if p.volume == nil {
		return nil
	}

	now, err := p.readVolume(p.home)

	switch {
	case err != nil:
		return fmt.Errorf("%w: %s could not be read: %w", errStoreVolume, p.home, err)
	case now.Device != p.volume.Device || now.Mount != p.volume.Mount:
		return fmt.Errorf("%w: %s is now on device %d mounted at %s, and the node started with device %d at %s; "+
			"restart the node once the store's volume is the one it should be", errStoreVolume, p.home, now.Device,
			now.Mount, p.volume.Device, p.volume.Mount)
	}

	return judgeStoreVolume(p.home, now)
}
