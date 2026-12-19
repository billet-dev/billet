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
	// Subdirs are the store's own directories, vms/, cache/, tmp/ and .billet/, as they stand under it where they
	// exist: each must be a directory, not a link, on the store's own device, since tart and billet write there
	// and a link or a mount there would put the store's guests or images on another volume.
	Subdirs []storeSubdir
}

// pinnedSubdir says whether the proof holds one of the store's directories to its inode once seen: vms/, whose
// guests a node accounts for, and billet's own .billet/, whose locks and slots its processes hold. tart's cache/ and
// tmp/ hold nothing a node accounts for, and may be emptied or made again by tart or an operator, so they are held
// only to being directories of the store's own volume.
func pinnedSubdir(name string) bool { return name == "vms" || name == storeStateDir }

// storeSubdir is one of the store's own directories as lstat read it.
type storeSubdir struct {
	Name   string
	Device uint64
	Inode  uint64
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
	if err := judgeStoreStructure(dir, v); err != nil {
		return err
	}

	switch {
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
	}

	return nil
}

// judgeStoreStructure judges what every bound store is held to, configured or not (#1460): a directory of this
// account's whose vms/, cache/, tmp/ and .billet/ are directories of its own on its own device, never a link or a
// volume mounted inside it, since a link's own inode stays the same while what it points at goes away, and a vms/
// that is one would answer an empty inventory for a drive that went. A vms/ linked to an external drive is what
// node.tart.storage_dir replaces.
func judgeStoreStructure(dir string, v storeVolume) error {
	switch {
	case !v.IsDir:
		return fmt.Errorf("%w: %s is not a directory", errStoreVolume, dir)
	case v.UID != uint32(os.Getuid()):
		return fmt.Errorf("%w: %s is owned by uid %d, not this node's account (uid %d)", errStoreVolume, dir, v.UID,
			os.Getuid())
	}

	for _, sub := range v.Subdirs {
		switch {
		case sub.IsLink || !sub.IsDir:
			return fmt.Errorf("%w: %s/%s is not a directory of the store's own, so what is written there could be on "+
				"another volume; to keep the store on another drive, set node.tart.storage_dir to a directory there",
				errStoreVolume, dir, sub.Name)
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

	p.volumeMu.Lock()
	defer p.volumeMu.Unlock()

	switch {
	case err != nil:
		return fmt.Errorf("%w: %s could not be read: %w", errStoreVolume, p.home, err)
	case now.Device != p.volume.Device || now.Inode != p.volume.Inode || now.Mount != p.volume.Mount:
		return fmt.Errorf("%w: %s is now directory %d on device %d mounted at %s, and the node started with "+
			"directory %d on device %d at %s; restart the node once the store is the one it should be",
			errStoreVolume, p.home, now.Inode, now.Device, now.Mount, p.volume.Inode, p.volume.Device, p.volume.Mount)
	}

	// JUDGED AS A VOLUME OF ITS OWN ONLY WHERE ONE IS CONFIGURED: an unconfigured store is held to its identity.
	if p.cfg.StorageDir != "" {
		if err := judgeStoreVolume(p.home, now); err != nil {
			return err
		}
	} else if err := judgeStoreStructure(p.home, now); err != nil {
		return err
	}

	// EACH OF THE STORE'S DIRECTORIES IS PINNED BY ITS INODE once seen: one replaced on the same volume while guests
	// run (vms/ renamed aside and an empty one put in its place) or gone since is could-not-tell; one that appeared
	// since, as tart makes them in a fresh store, is pinned as it now is.
	for _, was := range p.volume.Subdirs {
		if !pinnedSubdir(was.Name) {
			continue
		}

		// BY INODE: a directory now on another device than the store's is refused by the judge above.
		if is, ok := subdirNamed(now.Subdirs, was.Name); !ok || is.Inode != was.Inode {
			return fmt.Errorf("%w: %s/%s is not the directory it was when the node started; restart the node once "+
				"the store is the one it should be", errStoreVolume, p.home, was.Name)
		}
	}

	for _, is := range now.Subdirs {
		if _, ok := subdirNamed(p.volume.Subdirs, is.Name); !ok && pinnedSubdir(is.Name) {
			p.volume.Subdirs = append(p.volume.Subdirs, is)
		}
	}

	return nil
}

// subdirNamed is the directory of subdirs named name.
func subdirNamed(subdirs []storeSubdir, name string) (storeSubdir, bool) {
	for _, s := range subdirs {
		if s.Name == name {
			return s, true
		}
	}

	return storeSubdir{}, false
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
	if !p.inStore(path) {
		return lockPath(ctx, path, how, window)
	}

	if err := p.checkStore(); err != nil {
		return heldFile{}, err
	}

	held, err := lockPath(ctx, path, how, window)
	if err != nil {
		return heldFile{}, err
	}

	// READ AGAIN AFTER THE WAIT: a lock taken in a store that changed while it waited holds nothing of the one the
	// node started with.
	if err := p.checkStore(); err != nil {
		held.release()

		return heldFile{}, err
	}

	return held, nil
}

// removePrivateStore removes one image's private store, only in the store the node started with when it is under
// it (#1460): left for the next verification otherwise, never a same-named directory of a volume that took its
// place.
func (p *Provider) removePrivateStore(key string) error {
	store := p.privateStore(key)

	if p.inStore(store) {
		if err := p.checkStore(); err != nil {
			return err
		}
	}

	return os.RemoveAll(store)
}

// inStore is whether path is under the provider's store.
func (p *Provider) inStore(path string) bool {
	rel, err := filepath.Rel(p.home, path)

	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
