package thinroot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/regularfile"
)

// poolIdentityFile is the record, beside the volume registry, of which pool the registry
// describes (#1496): its identity, the metadata partition's partition UUID `thin-pool init`
// made. The registry's thin ids are this pool's alone, so a drive that already holds another
// pool (moved from another node, or made again by init) is never used over them: a purge
// would delete an id the other pool holds, and a launch would fail on one it already has.
//
// A FILE OF ITS OWN, never a field of the registry's, which a binary from before it rewrites
// whole. A registry recorded before it adopts the pool proved at its first start, which is
// what the registry has described since.
const poolIdentityFile = "thin-pool-identity.json"

// ErrAnotherPool is a pool refused because it is not the one the registry describes.
var ErrAnotherPool = errors.New("thinroot: the pool is not the one this node's registry describes")

// poolIdentityState is the file, its member required.
type poolIdentityState struct {
	Pool *string `json:"pool"`
}

// ReadPoolIdentity reads the identity of the pool the registry under dir describes: none
// recorded is not found, and one that cannot be read is an error, never none.
func ReadPoolIdentity(dir string) (string, bool, error) {
	data, err := regularfile.ReadFile(filepath.Join(dir, poolIdentityFile), recordLimit,
		regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}

	if err != nil {
		return "", false, fmt.Errorf("thinroot: read which pool the volume registry describes: %w", err)
	}

	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()

	var file poolIdentityState
	if err := decoder.Decode(&file); err != nil || file.Pool == nil || *file.Pool == "" {
		return "", false, fmt.Errorf("thinroot: the record of which pool the volume registry describes (%s) is not one",
			filepath.Join(dir, poolIdentityFile))
	}

	return *file.Pool, true, nil
}

// BindPool binds the registry under dir to the pool identity names, under the volumes'
// lock, before the pool is activated or used (#1496): a registry that records none adopts
// it, one that records it holds, and one that records another refuses it with
// ErrAnotherPool, which keeps the node off the pool until `thin-pool abandon` ends the
// pool the registry describes. A record that cannot be read refuses too.
func BindPool(ctx context.Context, dir, identity string) error {
	if identity == "" {
		return errors.New("thinroot: a pool with no identity cannot be bound")
	}

	if !filepath.IsAbs(dir) {
		return fmt.Errorf("thinroot: the state directory %q is not absolute", dir)
	}

	d := &Disk{dir: dir, log: slog.Default()}

	unlock, err := d.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	recorded, found, err := ReadPoolIdentity(dir)
	if err != nil {
		return err
	}

	if found {
		if recorded != identity {
			return fmt.Errorf("%w: the registry describes pool %s, and the drive holds pool %s; `billet node "+
				"thin-pool abandon` ends the pool the registry describes, whose volumes and origins it records",
				ErrAnotherPool, recorded, identity)
		}

		return nil
	}

	data, err := json.MarshalIndent(poolIdentityState{Pool: &identity}, "", "  ")
	if err != nil {
		return err
	}

	if _, err := (durablefile.Installer{}).Install(dir, poolIdentityFile, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(data, '\n'))

		return err
	}); err != nil {
		return fmt.Errorf("thinroot: record which pool the volume registry describes: %w", err)
	}

	return nil
}

// forgetPoolIdentity removes the record of which pool the registry describes, durably, once
// an abandon has forgotten everything it described, so the next pool init makes binds anew.
func forgetPoolIdentity(dir string) error {
	// REMOVED THROUGH A ROOT AT THE STATE DIRECTORY, by its constant name: the removal
	// cannot leave the directory, whatever the path the operator named reaches.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("thinroot: open the state directory to forget which pool the volume registry described: %w",
			err)
	}
	defer root.Close()

	if err := root.Remove(poolIdentityFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("thinroot: forget which pool the volume registry described: %w", err)
	}

	if err := (durablefile.Installer{}).SyncDirectory(dir); err != nil {
		return fmt.Errorf("thinroot: flush the forgetting of which pool the volume registry described: %w", err)
	}

	return nil
}
