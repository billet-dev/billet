package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/billet-dev/billet/internal/provider"
)

// A lease's root record (#1494): what became of its root disk, kept beside its lifecycle
// record so a cleanup that finds the record without its jail (cleanupLifecycleOnly) acts
// on what the launch recorded rather than on whatever store the node is configured with
// now. The jail records the same (resources.RootStore, RootDiscarded); this outlives it.
//
// TWO FILES OF THEIR OWN, never a field in the lifecycle record, which an older binary
// parses as one or two fields and refuses otherwise: the state under rootRecordDirName,
// and under reservationDirName a hard link to the lifecycle record it describes. The
// state is believed only while that link is the lifecycle record (os.SameFile): an older
// binary that released the record and reserved the name again made another, and a state
// left from before describes nothing it made, so it is read as absent, the cleanup
// discarding by name as it did before this was recorded. Neither directory's name holds
// "firecracker", so no walk of the chroot base takes either for a jailer's (execDirs).
const (
	rootRecordDirName  = ".billet-instance-roots"
	reservationDirName = ".billet-instance-reservations"
)

// rootKind is what a root record says of its lease's root disk.
type rootKind string

const (
	// rootNone: no root disk was asked for; written at the reservation.
	rootNone rootKind = "none"
	// rootStore: a root disk may be in the store the record names; written before the
	// clone is asked for, and again whenever the launch moves it.
	rootStore rootKind = "store"
	// rootByName: a root disk may exist, made by a disk that names no store, so it is
	// discarded by name.
	rootByName rootKind = "byname"
	// rootReleased: the root disk was let go of; written before the jail is removed.
	rootReleased rootKind = "released"
)

type rootRecord struct {
	kind  rootKind
	store string
}

func (r rootRecord) encode() string {
	if r.kind == rootStore {
		return string(rootStore) + " " + strconv.Quote(r.store) + "\n"
	}

	return string(r.kind) + "\n"
}

// errRootUnread means a root record is there and could not be read: could-not-tell, which
// keeps the lifecycle record and everything it names for a person, never a guess.
var errRootUnread = errors.New("firecracker: a root record could not be read")

// errRootKept means a lifecycle-only cleanup keeps the lease's record because its root
// disk was made in a store that is not this node's now, or that could not be told.
var errRootKept = errors.New("firecracker: a root disk recorded in another store is kept")

func parseRootRecord(raw []byte) (rootRecord, error) {
	text := string(raw)
	if len(text) < 2 || !strings.HasSuffix(text, "\n") || strings.Count(text, "\n") != 1 {
		return rootRecord{}, errors.New("not one newline-terminated line")
	}

	line := strings.TrimSuffix(text, "\n")

	switch kind, store, _ := strings.Cut(line, " "); rootKind(kind) {
	case rootNone, rootByName, rootReleased:
		if line != kind {
			return rootRecord{}, fmt.Errorf("%s takes nothing after it", kind)
		}

		return rootRecord{kind: rootKind(kind)}, nil
	case rootStore:
		// QUOTED, SO ANY STORE'S ID READS BACK AS IT WAS: a cache pool's name may hold a space or
		// a byte that is not ASCII, which config.CheckCeph accepts. Only the canonical quoting
		// is read, so one id has one spelling.
		id, err := strconv.Unquote(store)
		if err != nil || id == "" || len(id) > maxRootStore || strconv.Quote(id) != store {
			return rootRecord{}, errors.New("its store is not one quoted id")
		}

		return rootRecord{kind: rootStore, store: id}, nil
	}

	return rootRecord{}, errors.New("it says nothing a root record says")
}

// maxRootStore bounds a store's id in a root record, which RootStoreID's ids fit.
const maxRootStore = 512

func (p *Provider) rootRecordFile(id string) string {
	return filepath.Join(p.cfg.ChrootBase, rootRecordDirName, id)
}

func (p *Provider) reservationFile(id string) string {
	return filepath.Join(p.cfg.ChrootBase, reservationDirName, id)
}

// recordRoot writes what became of id's root disk and binds it to id's lifecycle record,
// which the caller holds lockLease for. The state first, renamed into place; then the
// link, so a crash between leaves a state no link binds, read as absent.
func (p *Provider) recordRoot(id string, record rootRecord) error {
	// ONLY WHAT READS BACK AS IT IS: a store's id this could not parse would leave a record
	// every cleanup refuses, so the launch is refused before its clone instead.
	back, err := parseRootRecord([]byte(record.encode()))
	if err != nil {
		return fmt.Errorf("firecracker: the root record of %s cannot name %s: %w", id, bounded(record.store), err)
	}

	if back != record {
		return fmt.Errorf("firecracker: the root record of %s cannot name %s: it reads back as %s", id,
			bounded(record.store), bounded(back.store))
	}

	dir := filepath.Dir(p.rootRecordFile(id))

	if err := p.replaceFile(dir, p.rootRecordFile(id), record.encode(), "root record", id); err != nil {
		return err
	}

	bound, err := p.rootRecordBound(id)
	if err != nil {
		return err
	}

	if bound {
		return nil
	}

	return p.linkReservation(id, p.lifecycleFile(id))
}

// bindRootRecord writes a reservation's root record, none, and binds it to staged, its
// lifecycle record's staged file, before that file is published under its name, so this
// binary's reservation is never there unbound. What a crash left of another reservation
// goes first, its link before its state.
func (p *Provider) bindRootRecord(id, staged string) error {
	if err := p.forgetRoot(id); err != nil {
		return err
	}

	if err := p.replaceFile(filepath.Dir(p.rootRecordFile(id)), p.rootRecordFile(id),
		rootRecord{kind: rootNone}.encode(), "root record", id); err != nil {
		return err
	}

	return p.linkReservation(id, staged)
}

// linkReservation makes id's reservation a link to target, durably, replacing any there.
func (p *Provider) linkReservation(id, target string) error {
	links := filepath.Dir(p.reservationFile(id))
	if err := p.removePublishedLifecycleFile(p.reservationFile(id), links, "reservation", id); err != nil {
		return err
	}

	if err := os.MkdirAll(links, 0o700); err != nil {
		return fmt.Errorf("firecracker: create the reservation directory %s: %w", links, err)
	}

	if err := os.Link(target, p.reservationFile(id)); err != nil {
		return fmt.Errorf("firecracker: bind the root record of %s to its lifecycle record: %w", id, err)
	}

	if err := p.syncDir(links); err != nil {
		return fmt.Errorf("firecracker: sync the reservation of %s: %w", id, err)
	}

	return p.syncDirectoryAncestors(links)
}

// rootRecordBound reports whether id's reservation link is its lifecycle record now.
func (p *Provider) rootRecordBound(id string) (bool, error) {
	link, err := os.Lstat(p.reservationFile(id))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("%w: %s's reservation: %w", errRootUnread, id, err)
	}

	record, err := os.Lstat(p.lifecycleFile(id))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("%w: %s's lifecycle record: %w", errRootUnread, id, err)
	}

	// SOMETHING THERE THAT IS NOT A FILE was made by nothing of billet's: could-not-tell.
	if !link.Mode().IsRegular() {
		return false, fmt.Errorf("%w: %s's reservation is not a file", errRootUnread, id)
	}

	return os.SameFile(link, record), nil
}

// rootRecordOf reads what became of id's root disk: found false for a record no link binds
// to id's lifecycle record now, or none at all; errRootUnread for one bound that cannot be
// read, or is not there.
func (p *Provider) rootRecordOf(id string) (rootRecord, bool, error) {
	bound, err := p.rootRecordBound(id)
	if err != nil || !bound {
		return rootRecord{}, false, err
	}

	// A BOUND RECORD WITH NO STATE is none billet leaves: the state is written before the link
	// and removed after it, so what removed it is not billet, and it is could-not-tell.
	raw, err := os.ReadFile(p.rootRecordFile(id))
	if err != nil {
		return rootRecord{}, false, fmt.Errorf("%w: %s: %w", errRootUnread, id, err)
	}

	record, err := parseRootRecord(raw)
	if err != nil {
		return rootRecord{}, false, fmt.Errorf("%w: %s: %w", errRootUnread, id, err)
	}

	return record, true, nil
}

// markRootReleased records that id's root disk is let go of, just before its jail is
// removed. A record that cannot be written stops nothing: the one there names the store
// the disk was made in, so a later cleanup discards there, once that store is proved,
// what is already gone.
func (p *Provider) markRootReleased(id string) {
	if err := p.recordRoot(id, rootRecord{kind: rootReleased}); err != nil {
		p.log.Warn("could not record that a microVM's root disk is let go of; a cleanup after its jail is gone "+
			"discards it again where it was made", "runner", id, "error", err)
	}
}

// forgetRoot removes id's root record and its link, once its lifecycle record is gone or
// before one is made: a record of another reservation describes nothing of the next.
func (p *Provider) forgetRoot(id string) error {
	return errors.Join(
		p.removePublishedLifecycleFile(p.reservationFile(id), filepath.Dir(p.reservationFile(id)), "reservation", id),
		p.removePublishedLifecycleFile(p.rootRecordFile(id), filepath.Dir(p.rootRecordFile(id)), "root record", id),
	)
}

// sweepRootRecords removes what a crash, a failed removal or an older binary's teardown left
// of a root record: one and its reservation whose lifecycle record is gone, link first, and a
// root record staged and never renamed into place. The caller holds lockLifecycle, so no
// reservation or root record of any lease is being written. Lease names are not reused, so
// nothing else would remove them; one that cannot be removed is said and kept for the next.
func (p *Provider) sweepRootRecords() {
	// THE LIFECYCLE RECORD'S ABSENCE MADE DURABLE FIRST, once, before the first root record is
	// forgotten: a removal whose directory was never flushed, which a crash undoes, would
	// bring a lifecycle record back with nothing bound to it, cleaned up by name. One that
	// cannot be flushed forgets nothing this pass.
	var synced, unsynced bool

	durablyGone := func() bool {
		if !synced && !unsynced {
			if err := p.syncLifecycleDir(); err != nil {
				p.log.Warn("could not flush the lifecycle records' directory, so no root record is swept this pass",
					"error", err)

				unsynced = true
			} else {
				synced = true
			}
		}

		return synced
	}

	for _, dir := range []string{reservationDirName, rootRecordDirName} {
		entries, err := os.ReadDir(filepath.Join(p.cfg.ChrootBase, dir))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil {
			p.log.Warn("could not list the root records to sweep them", "dir", dir, "error", err)

			continue
		}

		for _, entry := range entries {
			name := entry.Name()

			if strings.HasPrefix(name, ".") && dir == rootRecordDirName && entry.Type().IsRegular() {
				if err := os.Remove(filepath.Join(p.cfg.ChrootBase, dir, name)); err != nil &&
					!errors.Is(err, os.ErrNotExist) {
					p.log.Warn("could not remove a root record staged and never placed", "name", name, "error", err)
				}

				continue
			}

			if _, ours := provider.LeaseOf(name); !ours {
				continue
			}

			if _, err := os.Lstat(p.lifecycleFile(name)); !errors.Is(err, os.ErrNotExist) {
				continue
			}

			if !durablyGone() {
				continue
			}

			if err := p.forgetRoot(name); err != nil {
				p.log.Warn("could not remove a root record whose lifecycle record is gone", "runner", name,
					"error", err)
			}
		}
	}
}

// lifecycleRoot is what a lifecycle-only cleanup does with id's root disk.
type lifecycleRoot struct {
	// skip: the root record says none was asked for, or it was let go of.
	skip bool
	// store: discard where the record says it was made, once that store is proved this node's.
	store string
}

// lifecycleRootOf reads what a lifecycle-only cleanup does with id's root disk: nothing, a
// discard in the store its record names, or, with no record a link binds, a discard by name
// as before. A record that cannot be read is errRootUnread.
func (p *Provider) lifecycleRootOf(id string) (lifecycleRoot, error) {
	record, found, err := p.rootRecordOf(id)
	if err != nil {
		return lifecycleRoot{}, err
	}

	if !found {
		return lifecycleRoot{}, nil
	}

	switch record.kind {
	case rootNone, rootReleased:
		return lifecycleRoot{skip: true}, nil
	case rootStore:
		return lifecycleRoot{store: record.store}, nil
	case rootByName:
		return lifecycleRoot{}, nil
	}

	return lifecycleRoot{}, fmt.Errorf("%w: %s says %q", errRootUnread, id, record.kind)
}

// discardLifecycleRoot lets go of id's root disk as root says, and reports it alongside
// whatever else failed.
func (p *Provider) discardLifecycleRoot(ctx context.Context, id string, root lifecycleRoot, failures []error) error {
	switch {
	case root.skip:
		if len(failures) > 0 {
			return errors.Join(failures...)
		}

		p.log.Info("destroyed a microVM; its root disk was let go of before, or never made", "runner", id)

		return nil
	case root.store != "":
		// PROVED RIGHT BEFORE THE DISCARD, which on a disk that discards by name alone asks
		// nothing again: a store not proved this node's keeps the lifecycle record.
		pinned, err := p.lifecycleStoreHolds(ctx, id, root.store)
		if err != nil {
			return rootKeptOr(failures, err)
		}

		if err := p.discardRootOf(pinned, id, root.store); err != nil {
			failures = append(failures,
				fmt.Errorf("firecracker: discard the root disk of %s in %s: %w", id, root.store, err))
		}

		if len(failures) > 0 {
			return errors.Join(failures...)
		}

		p.log.Info("destroyed a microVM", "runner", id)

		return nil
	}

	return p.discardWith(ctx, id, failures)
}

// rootKeptOr is a cleanup's answer when its root disk is kept (errRootUnread, errRootKept):
// that alone when nothing else failed, and otherwise what else failed alone, which a List
// does not pass by; the root disk is decided again by the cleanup that retries it.
func rootKeptOr(failures []error, kept error) error {
	if len(failures) > 0 {
		return errors.Join(failures...)
	}

	return kept
}

// lifecycleStoreHolds answers nil when id's root disk, its jail gone and its root record
// naming store, would be discarded where it was made; errRootKept otherwise, or when that
// cannot be told.
//
// AND ANSWERS CTX BOUND TO THAT STORE (#2369), where the disk binds, for the discard that follows.
func (p *Provider) lifecycleStoreHolds(ctx context.Context, id, store string) (context.Context, error) {
	kept := func(err error) error {
		return fmt.Errorf("%w: %s's root disk was made in %s and is not discarded here; its lifecycle record is "+
			"kept until a node with that store destroys it, or a person removes the disk there and runs "+
			"`billet node forget-root %s`: %w", errRootKept, id, store, id, err)
	}

	if pinner, ok := p.disk.(RootStorePinner); ok {
		pinned, err := pinner.PinRootStore(ctx, id, store)
		if err != nil {
			return ctx, kept(err)
		}

		return pinned, nil
	}

	stores, ok := p.disk.(RootStores)
	if !ok {
		return ctx, fmt.Errorf("%w: %s's root disk was made in %s, and this node's root disk cannot say where it is "+
			"kept now; its lifecycle record is kept until a node with that store destroys it", errRootKept, id, store)
	}

	if err := stores.RootStoreHolds(ctx, id, store); err != nil {
		return ctx, kept(err)
	}

	return ctx, nil
}

// replaceFile writes contents to path, a file in dir, as writeResources writes a jail's:
// staged beside, synced, renamed over, the directory synced.
func (p *Provider) replaceFile(dir, path, contents, kind, id string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("firecracker: create the %s directory %s: %w", kind, dir, err)
	}

	staged, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-")
	if err != nil {
		return fmt.Errorf("firecracker: stage the %s of %s: %w", kind, id, err)
	}

	defer os.Remove(staged.Name())

	if _, err := staged.WriteString(contents); err != nil {
		return errors.Join(fmt.Errorf("firecracker: write the %s of %s: %w", kind, id, err), staged.Close())
	}

	if err := p.syncFile(staged); err != nil {
		return errors.Join(fmt.Errorf("firecracker: sync the %s of %s: %w", kind, id, err), staged.Close())
	}

	if err := staged.Close(); err != nil {
		return fmt.Errorf("firecracker: close the staged %s of %s: %w", kind, id, err)
	}

	if err := os.Rename(staged.Name(), path); err != nil {
		return fmt.Errorf("firecracker: record the %s of %s: %w", kind, id, err)
	}

	if err := p.syncDir(dir); err != nil {
		return fmt.Errorf("firecracker: sync the %s of %s: %w", kind, id, err)
	}

	return p.syncDirectoryAncestors(dir)
}

// ForgetRoot forgets the root disk id's lifecycle record keeps for a store that is not this node's
// (#1383), answering that store: what a node configured with it would discard, which a person forgets
// once it is removed there by hand, or the store is gone for good. Under the lease's lock, with no jail
// of the lease there, the record this deployment's and its root recorded in a store this node's does
// not hold, it marks the root released and nothing else: the node's next List finishes the lease's
// lifecycle cleanup, which proves its cgroup empty before it lets go of anything, and discards nothing
// anywhere. Every other state refuses, and so does a store that cannot be told.
func (p *Provider) ForgetRoot(ctx context.Context, id string) (string, error) {
	if _, ours := provider.LeaseOf(id); !ours {
		return "", fmt.Errorf("firecracker: %s names no lease", bounded(id))
	}

	unlock, err := p.lockLease(ctx, id)
	if err != nil {
		return "", err
	}
	defer unlock()

	if j, found, err := p.findJail(id); err != nil {
		return "", err
	} else if found {
		return "", fmt.Errorf("firecracker: a jail of %s is still there (%s): this forgets a root disk kept after "+
			"its jail is gone, and a lease with its jail is the node's to destroy", id, j.dir())
	}

	record, err := lifecycleRecordOf(p.lifecycleFile(id))
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("firecracker: %s has no lifecycle record, so nothing of it is kept", id)
	}

	if err != nil {
		return "", fmt.Errorf("firecracker: read the lifecycle record of %s: %w", id, err)
	}

	if record.owner != p.owner {
		return "", fmt.Errorf("firecracker: %s is deployment %s's, not this one's", id, bounded(record.owner))
	}

	root, err := p.lifecycleRootOf(id)
	if err != nil {
		return "", err
	}

	if root.store == "" {
		return "", fmt.Errorf("firecracker: %s's record keeps no root disk for another store, so there is "+
			"nothing to forget; the node's next List or a Destroy finishes it", id)
	}

	stores, ok := p.disk.(RootStores)
	if !ok {
		return "", fmt.Errorf("firecracker: this node's root disk cannot say which store it holds, so whether "+
			"%s's root disk in %s is kept cannot be told", id, root.store)
	}

	// HELD HERE IS THE NODE'S TO DISCARD, and a store that cannot be told is no proof it is not.
	if err := stores.RootStoreHolds(ctx, id, root.store); err == nil {
		return "", fmt.Errorf("firecracker: %s's root disk was made in %s, which this node holds; a Destroy "+
			"discards it there", id, root.store)
	}

	now, err := stores.RootStoreID(ctx)
	if err != nil {
		return "", fmt.Errorf("firecracker: which store this node holds could not be told, so whether %s's root "+
			"disk in %s is kept cannot be either: %w", id, root.store, err)
	}

	if now == root.store {
		return "", fmt.Errorf("firecracker: %s's root disk was made in %s, which this node holds; a Destroy "+
			"discards it there", id, root.store)
	}

	if err := p.recordRoot(id, rootRecord{kind: rootReleased}); err != nil {
		return "", err
	}

	return root.store, nil
}
