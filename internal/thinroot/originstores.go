package thinroot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/regularfile"
	"github.com/billet-dev/billet/internal/thinpool"
)

// originStoresFile is the record, beside the volume registry, of the store each origin this
// node made was made in, and of every origin owed a release (#1503).
//
// WHAT IS OWED A RELEASE, NOT A COPY OF THE REGISTRY: an entry goes only once its origin's
// release was answered in its own store. An origin the registry no longer names (a binary
// from before this record forgot it after releasing it by name in a store configured since,
// or this one kept it, its store not this node's) stays here, kept, until a node configured
// with its store releases it or an operator forgets it (ForgetOrigin). A file of its own,
// never a field of the registry's, which a binary from before it rewrites whole; and read on
// the origins' paths alone, so one that cannot be read keeps every origin and makes none,
// and fails no volume's teardown.
const originStoresFile = "thin-origin-stores.json"

// OriginRecord is one origin this node made: its name, the generation it holds, and the
// store it was made in, "" when that could not be told (the configuration replaced while it
// was made, or an origin from before stores were recorded that this node's store does not
// list).
type OriginRecord struct {
	Name       string `json:"name"`
	Generation string `json:"generation"`
	Store      string `json:"store"`
}

// originStoresState is the file, its member required.
type originStoresState struct {
	Origins *[]OriginRecord `json:"origins"`
}

// ErrOriginsElsewhere is an abandon refused because an origin the node made is in a store
// that is not this node's, or one that cannot be told: releasing it by name here would
// release nothing, and forgetting it would leave it pinning its generation there.
var ErrOriginsElsewhere = errors.New("thinroot: origins are kept for another store")

// readOriginStores reads the record under dir: none written is none, and one that cannot be
// read is an error, never none.
func readOriginStores(dir string) (map[string]OriginRecord, error) {
	data, err := regularfile.ReadFile(filepath.Join(dir, originStoresFile), recordLimit,
		regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]OriginRecord{}, nil
	}

	if err != nil {
		return nil, fmt.Errorf("thinroot: read the record of the origins' stores: %w", err)
	}

	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()

	var file originStoresState
	if err := decoder.Decode(&file); err != nil || file.Origins == nil {
		return nil, fmt.Errorf("thinroot: the record of the origins' stores %s is not one",
			filepath.Join(dir, originStoresFile))
	}

	records := map[string]OriginRecord{}

	for _, r := range *file.Origins {
		if r.Name == "" || r.Generation == "" {
			return nil, fmt.Errorf("thinroot: the record of the origins' stores names an origin %q of %q, which "+
				"is none", r.Name, r.Generation)
		}

		if _, twice := records[r.Name]; twice {
			return nil, fmt.Errorf("thinroot: the record of the origins' stores names %s twice", r.Name)
		}

		records[r.Name] = r
	}

	return records, nil
}

// writeOriginStores installs records durably, by name, refusing what readOriginStores would:
// a record no reader takes would stop every origin's making and release until a person
// fixed it.
func writeOriginStores(dir string, records map[string]OriginRecord) error {
	list := make([]OriginRecord, 0, len(records))
	for name, r := range records {
		if r.Name == "" || r.Generation == "" || r.Name != name {
			return fmt.Errorf("thinroot: an origin record %+v names no origin or no generation, so it is not written",
				r)
		}

		list = append(list, r)
	}

	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })

	data, err := json.MarshalIndent(originStoresState{Origins: &list}, "", "  ")
	if err != nil {
		return err
	}

	if _, err := (durablefile.Installer{}).Install(dir, originStoresFile, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(data, '\n'))

		return err
	}); err != nil {
		return fmt.Errorf("thinroot: write the record of the origins' stores: %w", err)
	}

	return nil
}

// generationOf is the generation the registry records origin as holding.
func generationOf(reg *thinpool.Registry, origin string) (string, bool) {
	for _, o := range reg.Origins() {
		if o.Name == origin {
			return o.Generation, true
		}
	}

	return "", false
}

// readByAVolume reports whether a recorded volume reads origin.
func readByAVolume(reg *thinpool.Registry, origin string) bool {
	for _, v := range reg.Volumes() {
		if v.Origin == origin {
			return true
		}
	}

	return false
}

// placeOrigin answers the store origin is in, as records says, or, for one it records in no
// store (an older binary's, or one made while the configuration was replaced), now when
// now's listing of this node's origins names it, recording that; "" when that cannot be
// told. A listing that fails is an error, never an origin elsewhere.
func (d *Disk) placeOrigin(ctx context.Context, records map[string]OriginRecord, origin, generation,
	now string,
) (string, error) {
	if r, ok := records[origin]; ok && r.Store != "" {
		return r.Store, nil
	}

	listed, err := d.store.Origins(ctx, d.prefix)
	if err != nil {
		return "", fmt.Errorf("thinroot: list this node's origins to tell where %s is: %w", origin, err)
	}

	if !slices.Contains(listed, origin) {
		records[origin] = OriginRecord{Name: origin, Generation: generation}

		return "", nil
	}

	records[origin] = OriginRecord{Name: origin, Generation: generation, Store: now}

	return now, nil
}

// makeOrigin makes an origin of generation in this node's store and records it, the store's
// id asked before and after the clone, so a configuration replaced between them records
// none (#1503). The caller holds the lock.
func (d *Disk) makeOrigin(ctx context.Context, reg *thinpool.Registry, generation string) (string, error) {
	records, err := readOriginStores(d.dir)
	if err != nil {
		return "", err
	}

	before, err := d.store.StoreID(ctx)
	if err != nil {
		return "", fmt.Errorf("thinroot: name the store an origin of %s would be made in: %w", generation, err)
	}

	origin, err := d.store.CreateOrigin(ctx, d.prefix, generation)
	if err != nil {
		return "", err
	}

	store := before
	if after, err := d.store.StoreID(ctx); err != nil || after != before {
		store = ""
	}

	records[origin] = OriginRecord{Name: origin, Generation: generation, Store: store}

	// THE STORE BEFORE THE REGISTRY: an origin the registry names always has its store
	// recorded, and one a crash left recorded here alone is owed its release (Reclaim).
	if err := writeOriginStores(d.dir, records); err != nil {
		// AN ORIGIN NOTHING RECORDS is released now if it can be, and by Reclaim if not,
		// which lists the prefix.
		if releaseErr := d.store.ReleaseOrigin(context.WithoutCancel(ctx), origin); releaseErr != nil {
			return "", errors.Join(err, releaseErr)
		}

		return "", err
	}

	if err := reg.RecordOrigin(origin, generation); err != nil {
		// RECORDED HERE, OWED ITS RELEASE: released now if it can be, and by Reclaim if
		// not, which drops its record only once a release is answered in its store.
		if releaseErr := d.store.ReleaseOrigin(context.WithoutCancel(ctx), origin); releaseErr != nil {
			return "", errors.Join(err, releaseErr)
		}

		return "", err
	}

	return origin, nil
}

// keepOrigin moves origin out of the registry, unreleased, its record kept with the store it
// is in, or none: what a node with that store releases, or an operator forgets. The caller
// holds the lock and has found no volume reads it.
func (d *Disk) keepOrigin(reg *thinpool.Registry, records map[string]OriginRecord, origin, store,
	generation string,
) error {
	if err := d.oweOrigin(reg, records, origin, store, generation); err != nil {
		return err
	}

	d.log.Warn("kept an origin made in another store, or one that cannot be told, rather than release it here; a "+
		"node configured with that store releases it, or `billet node thin-pool forget-origin` forgets it",
		"origin", origin, "store", store, "generation", generation)

	return nil
}

// oweOrigin moves origin out of the registry, unreleased, its record saying the store it is in:
// owed a release, which Reclaim makes once that is this node's. The caller holds the lock and
// has found no volume reads it.
func (d *Disk) oweOrigin(reg *thinpool.Registry, records map[string]OriginRecord, origin, store,
	generation string,
) error {
	records[origin] = OriginRecord{Name: origin, Generation: generation, Store: store}

	// OWED BEFORE IT IS FORGOTTEN, so no crash leaves it named by nothing.
	if err := writeOriginStores(d.dir, records); err != nil {
		return err
	}

	return reg.ForgetOrigin(origin)
}

// originElsewhere answers whether origin, recorded in the registry, is in a store that is not
// this node's now or one that cannot be told, and the store it is in. The caller holds the
// lock; records is updated with what is learned of an origin it recorded in no store.
func (d *Disk) originElsewhere(ctx context.Context, reg *thinpool.Registry, records map[string]OriginRecord,
	origin string,
) (bool, string, error) {
	generation, _ := generationOf(reg, origin)

	now, err := d.store.StoreID(ctx)
	if err != nil {
		return false, "", fmt.Errorf("thinroot: name this node's store to tell where %s is: %w", origin, err)
	}

	store, err := d.placeOrigin(ctx, records, origin, generation, now)
	if err != nil {
		return false, "", err
	}

	return store != now, store, nil
}

// releaseIfUnread releases a recorded origin no recorded volume reads, only in the store it was
// made in (#1503): an origin of another store, or one that cannot be told, is kept instead. A
// release that may have been asked of another store (the configuration replaced while it
// ran) keeps the origin too, owed a release where it is.
func (d *Disk) releaseIfUnread(ctx context.Context, reg *thinpool.Registry, origin string) error {
	_, err := d.releaseUnread(ctx, reg, origin)

	return err
}

// releaseUnread is releaseIfUnread, answering whether origin was released; false with no
// error is an origin a volume reads, or one kept.
func (d *Disk) releaseUnread(ctx context.Context, reg *thinpool.Registry, origin string) (bool, error) {
	if readByAVolume(reg, origin) {
		return false, nil
	}

	// ONLY AN ORIGIN THE REGISTRY NAMES: one it no longer names was kept or released already,
	// and its record, if any, says so whole (its generation among it); asked again here, it
	// would be kept over that record with none.
	if _, named := generationOf(reg, origin); !named {
		return false, nil
	}

	records, err := readOriginStores(d.dir)
	if err != nil {
		return false, err
	}

	// ONE CLUSTER FOR THE RELEASE (#2369), once there is one to ask of: where the origin is, its release and the
	// store asked after it.
	ctx, err = boundStore(ctx, d.store)
	if err != nil {
		return false, fmt.Errorf("thinroot: bind the release of %s to this node's store: %w", origin, err)
	}

	elsewhere, store, err := d.originElsewhere(ctx, reg, records, origin)
	if err != nil {
		return false, err
	}

	generation, _ := generationOf(reg, origin)

	if elsewhere {
		return false, d.keepOrigin(reg, records, origin, store, generation)
	}

	if err := d.store.ReleaseOrigin(ctx, origin); err != nil {
		return false, err
	}

	if after, err := d.store.StoreID(ctx); err != nil || after != store {
		return false, d.keepOrigin(reg, records, origin, store, generation)
	}

	// THE REGISTRY'S FIRST, then the record: a crash between leaves a record whose release
	// Reclaim asks again, idempotently, before it drops it.
	if err := reg.ForgetOrigin(origin); err != nil {
		return false, err
	}

	delete(records, origin)

	return true, writeOriginStores(d.dir, records)
}

// releaseKept releases each origin owed a release (keptOrigins) that is in this node's store,
// now, and drops its record once the release is answered there; the ones of another store, or
// of one that cannot be told, stay, and are answered as kept. listed is this node's origins in
// its store, which places one recorded in no store.
func (d *Disk) releaseKept(ctx context.Context, reg *thinpool.Registry, records map[string]OriginRecord,
	now string, listed []string,
) ([]string, []OriginRecord, error) {
	var (
		failures []error
		released []string
		kept     []OriginRecord
	)

	changed := false

	for _, r := range keptOrigins(reg, records) {
		here := r.Store == now || (r.Store == "" && slices.Contains(listed, r.Name))
		if !here {
			kept = append(kept, r)

			continue
		}

		if err := d.store.ReleaseOrigin(ctx, r.Name); err != nil {
			failures = append(failures, fmt.Errorf("release origin %s: %w", r.Name, err))

			continue
		}

		// ANSWERED IN THIS STORE, or kept: a configuration replaced during the release leaves
		// its record for a release asked again.
		if after, err := d.store.StoreID(ctx); err != nil || after != now {
			kept = append(kept, r)

			continue
		}

		delete(records, r.Name)

		changed = true

		released = append(released, r.Name)
	}

	if changed {
		failures = append(failures, writeOriginStores(d.dir, records))
	}

	return released, kept, errors.Join(failures...)
}

// keptOrigins is records' origins the registry does not name: each owed a release.
func keptOrigins(reg *thinpool.Registry, records map[string]OriginRecord) []OriginRecord {
	named := map[string]bool{}
	for _, o := range reg.Origins() {
		named[o.Name] = true
	}

	var kept []OriginRecord

	for _, r := range records {
		if !named[r.Name] {
			kept = append(kept, r)
		}
	}

	sort.Slice(kept, func(i, j int) bool { return kept[i].Name < kept[j].Name })

	return kept
}

// KeptOrigins reads, under the volumes' lock shared as Recorded does, the origins under dir
// owed a release in a store, which the registry does not name: what billet check and the
// node's start count. A record or a registry that cannot be read is an error, never none.
func KeptOrigins(ctx context.Context, dir string) ([]OriginRecord, error) {
	var kept []OriginRecord

	err := readShared(ctx, dir, func() error {
		reg, err := thinpool.OpenRegistry(dir)
		if err != nil {
			return err
		}

		records, err := readOriginStores(dir)
		if err != nil {
			return err
		}

		kept = keptOrigins(reg, records)

		return nil
	})

	return kept, err
}

// ErrNotKept is a forget refused because the origin is not one owed a release that the
// registry no longer names: one the registry names is the pool's, released by Reclaim or
// Abandon where it was made, and one recorded nowhere is nothing of billet's to forget.
var ErrNotKept = errors.New("thinroot: the origin is not kept")

// ForgetOrigin forgets name, an origin kept for another store (#1503), on a node that is
// stopped: billet's record of it alone, under the volumes' lock, nothing released anywhere.
// It answers the record, the store it names among it, so a person can remove the origin
// there by hand while that store is. What a node with that store would release, an operator
// forgets once it is removed there or the store is gone for good, which only a person can
// tell.
func ForgetOrigin(ctx context.Context, dir, name string) (OriginRecord, error) {
	if !filepath.IsAbs(dir) {
		return OriginRecord{}, fmt.Errorf("thinroot: the state directory %q is not absolute", dir)
	}

	d := &Disk{dir: dir, log: slog.Default()}

	unlock, err := d.lock(ctx)
	if err != nil {
		return OriginRecord{}, err
	}
	defer unlock()

	reg, err := thinpool.OpenRegistry(dir)
	if err != nil {
		return OriginRecord{}, err
	}

	records, err := readOriginStores(dir)
	if err != nil {
		return OriginRecord{}, err
	}

	if _, named := generationOf(reg, name); named {
		return OriginRecord{}, fmt.Errorf("%w: the volume registry names %s, so it is the pool's: the node "+
			"releases it where it was made, or keeps it, itself", ErrNotKept, name)
	}

	record, ok := records[name]
	if !ok {
		return OriginRecord{}, fmt.Errorf("%w: nothing records an origin %s", ErrNotKept, name)
	}

	delete(records, name)

	if err := writeOriginStores(dir, records); err != nil {
		return OriginRecord{}, err
	}

	return record, nil
}
