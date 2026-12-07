package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
		return string(rootStore) + " " + r.store + "\n"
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
		if err := checkLabel(store, maxRootStore); err != nil || strings.ContainsAny(store, " \t") {
			return rootRecord{}, errors.New("its store is not one printable word")
		}

		return rootRecord{kind: rootStore, store: store}, nil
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

	links := filepath.Dir(p.reservationFile(id))
	if err := p.removePublishedLifecycleFile(p.reservationFile(id), links, "reservation", id); err != nil {
		return err
	}

	if err := os.MkdirAll(links, 0o700); err != nil {
		return fmt.Errorf("firecracker: create the reservation directory %s: %w", links, err)
	}

	if err := os.Link(p.lifecycleFile(id), p.reservationFile(id)); err != nil {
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

	return link.Mode().IsRegular() && os.SameFile(link, record), nil
}

// rootRecordOf reads what became of id's root disk: found false for a record no link binds
// to id's lifecycle record now, or none at all; errRootUnread for one that is there and
// cannot be read.
func (p *Provider) rootRecordOf(id string) (rootRecord, bool, error) {
	bound, err := p.rootRecordBound(id)
	if err != nil || !bound {
		return rootRecord{}, false, err
	}

	raw, err := os.ReadFile(p.rootRecordFile(id))
	if errors.Is(err, os.ErrNotExist) {
		return rootRecord{}, false, nil
	}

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

// lifecycleRoot is what a lifecycle-only cleanup does with id's root disk.
type lifecycleRoot struct {
	// skip: the root record says none was asked for, or it was let go of.
	skip bool
	// store: discard where the record says it was made, that store proved this node's.
	store string
}

// lifecycleRootOf decides, before anything is let go of, what a lifecycle-only cleanup does
// with id's root disk: nothing, a discard in the store its record names once that store is
// proved this node's, or, with no record a link binds, a discard by name as before. A record
// that cannot be read is errRootUnread, and a store not proved this node's errRootKept.
func (p *Provider) lifecycleRootOf(ctx context.Context, id string) (lifecycleRoot, error) {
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
		if err := p.rootStoreHolds(ctx, id, resources{RootStore: record.store}); err != nil {
			return lifecycleRoot{}, fmt.Errorf("%w: %w", errRootKept, err)
		}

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
		if err := p.discardRootOf(ctx, id, root.store); err != nil {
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
