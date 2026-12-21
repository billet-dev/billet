package thinroot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/billet-dev/billet/internal/thinpool"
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
	// Kept is the origins owed a release in a store that is not this node's (#1503), which
	// keep the pool from being ended until a node with that store releases them or an
	// operator forgets them.
	Kept []OriginRecord
}

// Abandon ends a root pool whose drive is gone for good (#1579), on a node that is
// stopped and drained. Under the volumes' lock gone proves the drive gone; then every
// origin the node made that its store holds now (the registry's, the ones owed a release,
// and the ones under its prefix nothing records) is released there, each answered; only
// once every release is answered are the root disks' records, the origins' and the record
// of launches made in the store forgotten, durably, the volumes' first, since an origin's
// record is refused while a volume names it. An origin of another store, or of one that
// cannot be told, is never released here (#1503): it is kept, owed its release, and the
// pool is not ended while one is (ErrOriginsElsewhere).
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

	// WHERE EACH ORIGIN IS, ASKED BEFORE ANYTHING IS RELEASED (#1503): one this node's store
	// holds is released there; one of another store, or of one that cannot be told, is never
	// released by name here, where it is not, and stays owed its release. A record, a store's
	// id or a listing that cannot be read forgets nothing.
	records, err := readOriginStores(dir)
	if err != nil {
		return Abandoned{}, err
	}

	// BOUND TO IT (#2369): the listing, every release and the store asked after them answered by one cluster.
	ctx, now, err := pinnedStore(ctx, store)
	if err != nil {
		return Abandoned{}, fmt.Errorf("thinroot: name this node's store, so nothing was released: %w", err)
	}

	listed, err := store.Origins(ctx, prefix)
	if err != nil {
		return Abandoned{}, fmt.Errorf("thinroot: list the origins under %s, so nothing was released: %w", prefix, err)
	}

	here := func(name string) bool {
		r, ok := records[name]

		return (ok && r.Store == now) || ((!ok || r.Store == "") && slices.Contains(listed, name))
	}

	var (
		done     Abandoned
		failures []error
		release  []string
	)

	recorded := map[string]bool{}

	for _, o := range reg.Origins() {
		recorded[o.Name] = true

		if here(o.Name) {
			release = append(release, o.Name)
		}
	}

	for _, r := range keptOrigins(reg, records) {
		recorded[r.Name] = true

		if here(r.Name) {
			release = append(release, r.Name)
		}
	}

	for _, name := range release {
		if err := store.ReleaseOrigin(ctx, name); err != nil {
			failures = append(failures, fmt.Errorf("release origin %s: %w", name, err))

			continue
		}

		done.Origins = append(done.Origins, name)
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

	// AND THE RELEASES ANSWERED IN THE STORE ASKED: a configuration replaced meanwhile may
	// have sent them elsewhere.
	after, err := store.StoreID(ctx)
	if err == nil && after != now {
		err = fmt.Errorf("it is %s now, not %s", after, now)
	}

	if err != nil {
		return done, fmt.Errorf("thinroot: this node's store could not be named again, or changed, while its "+
			"origins were released, so nothing was forgotten; abandon again: %w", err)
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

	// AN ORIGIN RELEASED IS FORGOTTEN, ITS RECORD WITH IT; one of another store is kept,
	// its record written before the registry forgets it.
	released := map[string]bool{}
	for _, name := range done.Origins {
		released[name] = true
	}

	for _, o := range reg.Origins() {
		if !released[o.Name] {
			r := records[o.Name]
			records[o.Name] = OriginRecord{Name: o.Name, Generation: o.Generation, Store: r.Store}

			if err := writeOriginStores(dir, records); err != nil {
				return done, fmt.Errorf("thinroot: keep origin %s: %w", o.Name, err)
			}
		}

		if err := reg.ForgetOrigin(o.Name); err != nil {
			return done, fmt.Errorf("thinroot: forget origin %s: %w", o.Name, err)
		}
	}

	for name := range released {
		delete(records, name)
	}

	if err := writeOriginStores(dir, records); err != nil {
		return done, fmt.Errorf("thinroot: forget the released origins' records: %w", err)
	}

	// KEPT FOR ANOTHER STORE, THE POOL IS NOT ENDED: the node's start refuses while they are
	// owed, and abandon again finishes once a node with that store released them or an
	// operator forgot them.
	if kept := keptOrigins(reg, records); len(kept) > 0 {
		names := make([]string, 0, len(kept))
		for _, r := range kept {
			names = append(names, r.Name+" in "+displayStore(r.Store))
		}

		done.Kept = kept

		return done, fmt.Errorf("%w: %d origin(s) are owed a release in a store that is not this node's (%s); "+
			"release them from a node configured with that store, or, once you have removed them there by hand or "+
			"know the store is gone, `billet node thin-pool forget-origin <name>`, then abandon again",
			ErrOriginsElsewhere, len(kept), strings.Join(names, ", "))
	}

	// THE RECORD OF LAUNCHES MADE IN THE STORE IS THE POOL'S TOO, readable or not.
	_, statErr := os.Lstat(fallbackPath(dir))
	if err := d.endFallback(); err != nil {
		return done, fmt.Errorf("thinroot: remove the record of root disks made in the store: %w", err)
	}

	done.Fallback = statErr == nil

	// AND WHICH POOL THE REGISTRY DESCRIBED (#1496), last, everything it described forgotten:
	// the next pool `thin-pool init` makes binds anew.
	if err := forgetPoolIdentity(dir); err != nil {
		return done, err
	}

	return done, nil
}
