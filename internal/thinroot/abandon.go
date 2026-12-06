package thinroot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/junioryono/billet/internal/thinpool"
)

// ErrUndiscarded is an abandon refused because a root disk on the pool is not discarded:
// a jail may still claim it.
var ErrUndiscarded = errors.New("thinroot: the pool still has root disks no teardown discarded")

// Abandoned is what Abandon released and forgot.
type Abandoned struct {
	// Origins is the recorded origins released in the store.
	Origins []string
	// Unrecorded is the origins under the node's prefix the registry did not name, released.
	Unrecorded []string
	// Volumes is the root disks whose records were forgotten: they were on the drive.
	Volumes []string
	// Fallback is whether a record of launches made in the store was removed.
	Fallback bool
}

// Abandon ends a root pool whose drive is gone for good (#1579), on a node that is
// stopped and drained. Under the volumes' lock gone proves the drive gone; then every
// origin the registry records, and every one under the node's prefix it does not name,
// is released in the store, each answered; only once every release is answered are the
// root disks' records, the origins' and the record of launches made in the store
// forgotten, durably, the volumes' first, since an origin's record is refused while a
// volume names it.
//
// ANYTHING NOT ANSWERED FORGETS NOTHING: a release that fails, a listing that fails, a
// drive not proved gone. Run again, it releases what is left, since a release is
// idempotent, and only then forgets.
func Abandon(ctx context.Context, log *slog.Logger, store Store, dir, prefix string,
	gone func(context.Context) error,
) (Abandoned, error) {
	// A FILL LIMIT IS NO PART OF AN ABANDON; one a disk accepts, so the checks are the disk's.
	d, err := newDisk(log, store, dir, prefix, 50)
	if err != nil {
		return Abandoned{}, err
	}

	unlock, err := d.lock(ctx)
	if err != nil {
		return Abandoned{}, err
	}
	defer unlock()

	if err := gone(ctx); err != nil {
		return Abandoned{}, err
	}

	reg, err := thinpool.OpenRegistry(dir)
	if err != nil {
		return Abandoned{}, err
	}

	// EVERY ROOT DISK DISCARDED FIRST: a jail records its root disk as the pool's before its
	// clone, and only its teardown marks it discarded, so a volume not marked is a jail
	// that would keep its lease in custody for ever once the pool is forgotten. A reboot
	// ends the VMMs and leaves the jails; the node, started degraded with the pool still
	// named, tears them down and marks their disks without the drive.
	var live []string

	for _, v := range reg.Volumes() {
		if !v.Discarded {
			live = append(live, v.Name)
		}
	}

	if len(live) > 0 {
		return Abandoned{}, fmt.Errorf("%w: %d root disk(s) on the pool are not discarded (%v), so a jail may still "+
			"claim them; start the node with node.firecracker.root_pool still named, let it tear its jails down "+
			"(`billet check` says every root disk on the pool is discarded), then drain, stop it and abandon again",
			ErrUndiscarded, len(live), live)
	}

	var (
		done     Abandoned
		failures []error
	)

	recorded := map[string]bool{}

	for _, o := range reg.Origins() {
		recorded[o.Name] = true

		if err := store.ReleaseOrigin(ctx, o.Name); err != nil {
			failures = append(failures, fmt.Errorf("release origin %s: %w", o.Name, err))

			continue
		}

		done.Origins = append(done.Origins, o.Name)
	}

	listed, err := store.Origins(ctx, prefix)
	if err != nil {
		failures = append(failures, fmt.Errorf("list the origins under %s: %w", prefix, err))
	}

	for _, name := range listed {
		if recorded[name] {
			continue
		}

		if err := store.ReleaseOrigin(ctx, name); err != nil {
			failures = append(failures, fmt.Errorf("release origin %s: %w", name, err))

			continue
		}

		done.Unrecorded = append(done.Unrecorded, name)
	}

	if len(failures) > 0 {
		return done, fmt.Errorf("thinroot: nothing was forgotten, since not every origin was released: %w",
			errors.Join(failures...))
	}

	// AND STILL GONE, after the store's calls, before anything is forgotten.
	if err := gone(ctx); err != nil {
		return done, fmt.Errorf("thinroot: the origins are released and nothing was forgotten: %w", err)
	}

	for _, v := range reg.Volumes() {
		if err := reg.Forget(v.Name); err != nil {
			return done, fmt.Errorf("thinroot: forget root disk %s: %w", v.Name, err)
		}

		done.Volumes = append(done.Volumes, v.Name)
	}

	for _, o := range reg.Origins() {
		if err := reg.ForgetOrigin(o.Name); err != nil {
			return done, fmt.Errorf("thinroot: forget origin %s: %w", o.Name, err)
		}
	}

	// THE RECORD OF LAUNCHES MADE IN THE STORE IS THE POOL'S TOO, readable or not.
	_, statErr := os.Lstat(fallbackPath(dir))
	if err := d.endFallback(); err != nil {
		return done, fmt.Errorf("thinroot: remove the record of root disks made in the store: %w", err)
	}

	done.Fallback = statErr == nil

	return done, nil
}
