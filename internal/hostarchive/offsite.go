package hostarchive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"

	"github.com/billet-dev/billet/internal/deployarchive"
)

// Upload copies a verified archive to a store under prefix, every part before the
// manifest: a prefix is an archive only once its manifest is there, so an upload cut
// short leaves nothing a listing offers. A part already there is proved the same
// bytes, never replaced, which is what lets a retry finish an interrupted upload.
func Upload(ctx context.Context, a *Archive, store deployarchive.ObjectStore, prefix string) ([]string, error) {
	if a == nil || store == nil {
		return nil, errors.New("hostarchive: an upload needs an archive and a store")
	}

	var uploaded []string

	for _, g := range a.Manifest.Groups {
		for _, p := range g.Parts {
			body, err := readBounded(filepath.Join(a.Dir, p.File), PartSize)
			if err != nil {
				return uploaded, err
			}

			if int64(len(body)) != p.Size || digest(body) != p.SHA256 {
				return uploaded, fmt.Errorf("hostarchive: %s changed after the archive was verified, and billet "+
					"will not upload bytes it has not vouched for", filepath.Join(a.Dir, p.File))
			}

			key := path.Join(prefix, p.File)

			if err := deployarchive.PutOrProveIdentical(ctx, store, key, body); err != nil {
				return uploaded, err
			}

			uploaded = append(uploaded, key)
		}
	}

	manifest, err := readBounded(filepath.Join(a.Dir, EntryManifest), maxManifest)
	if err != nil {
		return uploaded, err
	}

	if digest(manifest) != a.manifestSHA {
		return uploaded, fmt.Errorf("hostarchive: %s changed after the archive was verified",
			filepath.Join(a.Dir, EntryManifest))
	}

	key := path.Join(prefix, EntryManifest)

	if err := deployarchive.PutOrProveIdentical(ctx, store, key, manifest); err != nil {
		return uploaded, err
	}

	return append(uploaded, key), nil
}

// Fetch brings the archive under prefix into dir, an absent or empty directory, and
// opens it: nothing fetched is believed until Open has verified the whole.
func Fetch(ctx context.Context, store deployarchive.ObjectStore, prefix, dir string) (*Archive, error) {
	if store == nil {
		return nil, errors.New("hostarchive: a fetch needs a store")
	}

	body, err := store.Get(ctx, path.Join(prefix, EntryManifest))
	if err != nil {
		return nil, fmt.Errorf("hostarchive: fetch %s: %w", path.Join(prefix, EntryManifest), err)
	}

	// THE MANIFEST IS READ BEFORE ANYTHING ELSE IS ASKED FOR, so a schema this billet
	// does not read, or a part named outside the directory, is refused first.
	m, err := decodeManifest(body)
	if err != nil {
		return nil, err
	}

	if err := prepareDest(dir); err != nil {
		return nil, err
	}

	for _, g := range m.Groups {
		for _, p := range g.Parts {
			part, err := store.Get(ctx, path.Join(prefix, p.File))
			if err != nil {
				return nil, fmt.Errorf("hostarchive: fetch %s: %w", path.Join(prefix, p.File), err)
			}

			if err := writeFileSynced(filepath.Join(dir, p.File), part); err != nil {
				return nil, err
			}
		}
	}

	if err := writeFileSynced(filepath.Join(dir, EntryManifest), body); err != nil {
		return nil, err
	}

	if err := syncDir(dir); err != nil {
		return nil, err
	}

	return Open(dir)
}

// HeldBy reports whether store holds this archive's own manifest at prefix, by its
// digest, and so every part the manifest declares: a manifest is uploaded last.
func (a *Archive) HeldBy(ctx context.Context, store deployarchive.ObjectStore, prefix string) (bool, error) {
	remote, err := store.Get(ctx, path.Join(prefix, EntryManifest))
	if err != nil {
		return false, fmt.Errorf("hostarchive: read the bucket's %s for %s: %w", EntryManifest, a.Name(), err)
	}

	return digest(remote) == a.manifestSHA, nil
}

// Remove deletes a local archive that a store holds: its parts, then its manifest last,
// so one cut short is still recognised by what is left, and nothing it does not
// declare.
func (a *Archive) Remove() error {
	for _, g := range a.Manifest.Groups {
		for _, p := range g.Parts {
			if err := os.Remove(filepath.Join(a.Dir, p.File)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("hostarchive: remove %s: %w", filepath.Join(a.Dir, p.File), err)
			}
		}
	}

	if err := os.Remove(filepath.Join(a.Dir, EntryManifest)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("hostarchive: remove %s: %w", filepath.Join(a.Dir, EntryManifest), err)
	}

	if err := os.Remove(a.Dir); err != nil {
		return fmt.Errorf("hostarchive: remove %s: %w", a.Dir, err)
	}

	return nil
}
