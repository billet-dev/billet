package images

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/imagesource"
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

// partStore is staging's store of verified parts, held for one pull.
type partStore struct {
	dir  string
	held *os.File
}

// openPartStore takes staging's store of verified parts for one pull, or nil, with no error,
// where another pull holds it now.
func openPartStore(staging string) (*partStore, error) {
	held, err := os.OpenFile(filepath.Join(staging, partsHeldName), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("billet images pull: cannot hold the parts kept in %s: %w", staging, err)
	}

	if err := unix.Flock(int(held.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = held.Close()

		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, nil
		}

		return nil, fmt.Errorf("billet images pull: cannot hold the parts kept in %s: %w", staging, err)
	}

	dir := filepath.Join(staging, partsDirName)

	// A DIRECTORY OF ITS OWN, never a link to elsewhere, whose parts are read only once verified.
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		_ = held.Close()

		return nil, fmt.Errorf("billet images pull: cannot keep parts in %s: %w", dir, err)
	}

	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		_ = held.Close()

		return nil, fmt.Errorf("billet images pull: %s is not a directory parts may be kept in", dir)
	}

	return &partStore{dir: dir, held: held}, nil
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

// take places asset in dir from the store, and reports whether it did: only a regular file of
// its size whose bytes hash to its digest, linked there under its name. One that does not is
// removed, and the asset is downloaded as before.
func (s *partStore) take(asset imagesource.Asset, dir string) bool {
	if !partDigest.MatchString(asset.SHA256) {
		return false
	}

	kept := filepath.Join(s.dir, asset.SHA256)

	info, err := os.Lstat(kept)
	if err != nil {
		return false
	}

	if !info.Mode().IsRegular() || info.Size() != asset.Size || imagesource.VerifyFile(kept, asset.SHA256) != nil {
		_ = os.Remove(kept)

		return false
	}

	return os.Link(kept, filepath.Join(dir, asset.Name)) == nil
}

// keep keeps placed, asset's verified file, for a later pull; a part that cannot be kept is only
// one downloaded again.
func (s *partStore) keep(asset imagesource.Asset, placed string) {
	if partDigest.MatchString(asset.SHA256) {
		_ = os.Link(placed, filepath.Join(s.dir, asset.SHA256))
	}
}

// forget removes every part kept, once its image is in: they are a pull's to resume with, and
// tens of gigabytes.
func (s *partStore) forget() { _ = os.RemoveAll(s.dir) }

// release gives the store back for the next pull.
func (s *partStore) release() { _ = s.held.Close() }
