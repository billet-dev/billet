package tart

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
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
	Inode         uint64
	UID           uint32
	IsDir         bool
	// Subdirs are vms/ and .billet/ as they stand under the store, where they exist: each must be a directory, not
	// a link, on the store's own device, since tart and billet write there and a link or a mount there would put
	// the store's guests on another volume.
	Subdirs []storeSubdir
}

// storeSubdir is one of the store's own directories as lstat read it.
type storeSubdir struct {
	Name   string
	Device uint64
	IsDir  bool
	IsLink bool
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

	for _, sub := range v.Subdirs {
		switch {
		case sub.IsLink || !sub.IsDir:
			return fmt.Errorf("%w: %s/%s is not a directory of the store's own, so what is written there could be on "+
				"another volume", errStoreVolume, dir, sub.Name)
		case sub.Device != v.Device:
			return fmt.Errorf("%w: %s/%s is on another device than the store, a volume mounted inside it",
				errStoreVolume, dir, sub.Name)
		}
	}

	return nil
}

// storeEnv is the environment a tart command runs in against home: this process's, with any TART_HOME it inherited
// replaced by home (#1460), so every invocation names its store and none falls back to ~/.tart or to another the
// environment names.
func storeEnv(home string, extra ...string) []string {
	env := make([]string, 0, len(os.Environ())+1+len(extra))

	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "TART_HOME=") {
			env = append(env, kv)
		}
	}

	return append(append(env, "TART_HOME="+home), extra...)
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
	case now.Device != p.volume.Device || now.Inode != p.volume.Inode || now.Mount != p.volume.Mount:
		return fmt.Errorf("%w: %s is now directory %d on device %d mounted at %s, and the node started with "+
			"directory %d on device %d at %s; restart the node once the store is the one it should be",
			errStoreVolume, p.home, now.Inode, now.Device, now.Mount, p.volume.Inode, p.volume.Device, p.volume.Mount)
	}

	return judgeStoreVolume(p.home, now)
}

// openStoreFile opens or creates a lock file at path as openLockFile does, and where path is in the store, only once
// the store is still the one the node started with (#1460), so no lock, slot, token or custody is taken in a volume
// that took its place.
func (p *Provider) openStoreFile(path string) (*os.File, error) {
	if p.inStore(path) {
		if err := p.checkStore(); err != nil {
			return nil, err
		}
	}

	return openLockFile(path)
}

// lockStoreFile is lockPath for a file in the store, held to checkStore as openStoreFile is.
func (p *Provider) lockStoreFile(ctx context.Context, path string, how int, window time.Duration) (heldFile, error) {
	if p.inStore(path) {
		if err := p.checkStore(); err != nil {
			return heldFile{}, err
		}
	}

	return lockPath(ctx, path, how, window)
}

// inStore is whether path is under the provider's store.
func (p *Provider) inStore(path string) bool {
	rel, err := filepath.Rel(p.home, path)

	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
