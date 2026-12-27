package images

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/imagesource"
)

// A PULL'S VERIFIED PARTS, KEPT FOR THE NEXT (#1866). A pull's own staging goes when it
// returns, so one that gave up on a part (a stall past its retries, a host's line dropping, a
// pull killed at its bound) left the next to download every part again from the first. Each
// part a pull has verified is kept here, named by its digest, until a pull of its image
// succeeds; a later pull takes a part from here only once its bytes hash to the digest its own
// manifest names, so a part is never another manifest's, nor one damaged since.
//
// ONE PULL AT A TIME holds it, by a lock beside it; a pull that cannot take it at once
// downloads as before, keeping nothing.
const (
	partsDirName  = "parts"
	partsHeldName = "parts.held"
)

// partDigest is the one shape a part's name in the store may have: its sha256, as a manifest
// publishes it.
var partDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

// errPartsHeld says another pull holds the parts now; this one downloads every part.
var errPartsHeld = errors.New("another pull holds the parts kept")

// partStore is staging's store of verified parts, held for one pull.
type partStore struct {
	dir  string
	held *os.File
}

// openPartStore takes staging's store of verified parts for one pull, or errPartsHeld where
// another pull holds it now.
func openPartStore(staging string) (*partStore, error) {
	held, err := os.OpenFile(filepath.Join(staging, partsHeldName), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("billet images pull: cannot hold the parts kept in %s: %w", staging, err)
	}

	if err := unix.Flock(int(held.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = held.Close()

		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errPartsHeld
		}

		return nil, fmt.Errorf("billet images pull: cannot hold the parts kept in %s: %w", staging, err)
	}

	dir := filepath.Join(staging, partsDirName)

	// A DIRECTORY OF ITS OWN, never a link to elsewhere: anything else there is removed, never
	// followed, and made again.
	if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
		_ = os.Remove(dir)
	}

	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		_ = held.Close()

		return nil, fmt.Errorf("billet images pull: cannot keep parts in %s: %w", dir, err)
	}

	// AND THIS PULL'S ACCOUNT'S ALONE: a directory another can write to, or another's, keeps nothing
	// a pull would take, since a part it holds lasts beyond the pull that made it.
	if err := ownedAlone(dir, true); err != nil {
		_ = held.Close()

		return nil, fmt.Errorf("billet images pull: %s keeps no parts: %w", dir, err)
	}

	return &partStore{dir: dir, held: held}, nil
}

// ownedAlone refuses a path that is not a directory (dir) or a regular file of this process's
// account that no one else can write to.
func ownedAlone(path string, dir bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}

	return ownedAloneInfo(info, dir)
}

func ownedAloneInfo(info os.FileInfo, dir bool) error {
	st, ok := info.Sys().(*syscall.Stat_t)

	switch {
	case dir && !info.IsDir(), !dir && !info.Mode().IsRegular():
		return errors.New("it is not what billet keeps there")
	case !ok || int(st.Uid) != os.Geteuid():
		return errors.New("it is not this account's")
	case info.Mode().Perm()&0o022 != 0:
		return errors.New("another account can write to it")
	}

	return nil
}

// prune removes every part the store holds that is not one of assets, and anything else in it:
// a part of an image no longer pulled, or of another, is only room taken.
func (s *partStore) prune(assets []imagesource.Asset) {
	wanted := map[string]bool{}
	for _, a := range assets {
		wanted[a.SHA256] = true
	}

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}

	for _, e := range entries {
		if !wanted[e.Name()] || !e.Type().IsRegular() {
			_ = os.RemoveAll(filepath.Join(s.dir, e.Name()))
		}
	}
}

// downloadSpare is what a download ahead of its pull leaves free: the host it runs on is
// serving, its ledger often on the same disk.
const downloadSpare = 10 << 30

// freeIn is how many bytes the account may still write under a directory. A variable so a
// test can fill the disk.
var freeIn = func(dir string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}

	// IN FLOATING POINT, since the two fields' types differ between Linux and darwin.
	return int64(float64(st.Bavail) * float64(st.Bsize)), nil
}

// roomFor refuses to download what is not kept yet of assets where that would leave less
// than downloadSpare free, and where the disk could not say: a download ahead is optional,
// and the host is serving.
func (s *partStore) roomFor(assets []imagesource.Asset) error {
	free, err := freeIn(s.dir)
	if err != nil {
		return fmt.Errorf("billet images pull: could not read how much of %s is free, so nothing is "+
			"downloaded ahead: %w", s.dir, err)
	}

	var need int64
	for _, a := range assets {
		if _, err := os.Lstat(filepath.Join(s.dir, a.SHA256)); err != nil {
			need += a.Size
		}
	}

	if need > 0 && free-need < downloadSpare {
		return fmt.Errorf("billet images pull: %s has %s free, and downloading %s ahead must leave %s",
			s.dir, cli.HumanBytes(free), cli.HumanBytes(need), cli.HumanBytes(downloadSpare))
	}

	return nil
}

// take places asset in dir from the store, and reports whether it did: only a regular file of
// this account's, no one else can write to and nothing else links, of its size, whose bytes,
// read from the one descriptor it opened, hash to its digest, linked there under its name and
// proved the same file. One that is not is removed, and the asset is downloaded as before.
func (s *partStore) take(asset imagesource.Asset, dir string) bool {
	if !partDigest.MatchString(asset.SHA256) {
		return false
	}

	kept := filepath.Join(s.dir, asset.SHA256)

	ok, err := s.verified(kept, asset)
	if err != nil {
		return false
	}

	if !ok {
		_ = os.Remove(kept)

		return false
	}

	placed := filepath.Join(dir, asset.Name)

	if os.Link(kept, placed) != nil {
		return false
	}

	// THE FILE VERIFIED, NOT ONE PUT IN ITS PLACE since.
	if !sameFile(kept, placed) {
		_ = os.Remove(placed)

		return false
	}

	return true
}

// verified reports whether kept is asset's, read through one descriptor that follows no link;
// an error says it is not there.
func (s *partStore) verified(kept string, asset imagesource.Asset) (bool, error) {
	f, err := os.OpenFile(kept, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, err
		}

		return false, nil
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || ownedAloneInfo(info, false) != nil || info.Size() != asset.Size {
		return false, nil
	}

	// NOTHING ELSE LINKS IT: a pull directory kept beside a completion may still write what it
	// links.
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 {
		return false, nil
	}

	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return false, nil
	}

	return hex.EncodeToString(sum.Sum(nil)) == asset.SHA256, nil
}

// sameFile reports whether a and b name one file.
func sameFile(a, b string) bool {
	ai, err := os.Lstat(a)
	if err != nil {
		return false
	}

	bi, err := os.Lstat(b)

	return err == nil && os.SameFile(ai, bi)
}

// keep keeps placed, asset's verified file, for a later pull; a part that cannot be kept is only
// one downloaded again.
func (s *partStore) keep(asset imagesource.Asset, placed string) {
	if !partDigest.MatchString(asset.SHA256) {
		return
	}

	if err := os.Link(placed, filepath.Join(s.dir, asset.SHA256)); err != nil {
		return
	}
}

// holds refuses unless the store has a part for every one of assets.
func (s *partStore) holds(assets []imagesource.Asset) error {
	for _, a := range assets {
		if _, err := os.Lstat(filepath.Join(s.dir, a.SHA256)); err != nil {
			return fmt.Errorf("%s: %w", a.Name, err)
		}
	}

	return nil
}

// forget removes every part kept, once its image is in: they are a pull's to resume with, and
// tens of gigabytes.
func (s *partStore) forget() { _ = os.RemoveAll(s.dir) }

// release gives the store back for the next pull.
func (s *partStore) release() { _ = s.held.Close() }
