package guestcheckout

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// DefaultBarrierDir is where a guest's barrier keeps its journal and the lock of its owner's
// home (#514): under /run, which is the guest's memory, so a restored suspension carries its
// journal in what it restores, and root's alone.
const DefaultBarrierDir = "/run/billet/barrier"

// journalFile is the journal's name in its directory.
const journalFile = "journal"

// maxJournal bounds what is read of a journal: every cgroup it may name at its longest.
const maxJournal = 1 << 20

// FileJournal is the barrier's journal in a directory of its own, which only UID owns and
// only it may enter: replaced whole by a rename, so a reader never sees half of one.
type FileJournal struct {
	Dir string
	UID uint32
}

var _ JournalStore = FileJournal{}

// Load answers the journal, a never-written one as idle; one that cannot be read whole, or
// is not one the barrier writes, is an error.
func (f FileJournal) Load() (Journal, error) {
	if err := ownedDir(f.Dir, f.UID); errors.Is(err, os.ErrNotExist) {
		return Journal{Phase: PhaseIdle}, nil
	} else if err != nil {
		return Journal{}, err
	}

	// NEVER WAITING ON A FIFO, and judged through the descriptor that is read: a regular file
	// its owner alone may write, of a journal's size.
	file, err := os.OpenFile(filepath.Join(f.Dir, journalFile), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return Journal{Phase: PhaseIdle}, nil
	} else if err != nil {
		return Journal{}, fmt.Errorf("guestcheckout: open the barrier's journal: %w", err)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return Journal{}, fmt.Errorf("guestcheckout: stat the barrier's journal: %w", err)
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || info.Size() > maxJournal || !ok || st.Uid != f.UID ||
		info.Mode().Perm()&0o022 != 0 {
		return Journal{}, errors.New("guestcheckout: the barrier's journal is not its owner's file of a journal's " +
			"size")
	}

	raw, err := io.ReadAll(io.LimitReader(file, maxJournal+1))
	if err != nil {
		return Journal{}, fmt.Errorf("guestcheckout: read the barrier's journal: %w", err)
	}

	// EACH MEMBER ONCE, AT EVERY LEVEL: a second phase would otherwise override the first.
	if !uniqueMembers(raw) {
		return Journal{}, errors.New("guestcheckout: the barrier's journal names a member twice, or is not JSON")
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var j Journal
	if err := dec.Decode(&j); err != nil {
		return Journal{}, errors.New("guestcheckout: the barrier's journal is not one JSON journal")
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Journal{}, errors.New("guestcheckout: the barrier's journal holds more than one JSON value")
	}

	if err := j.check(); err != nil {
		return Journal{}, err
	}

	return j, nil
}

// Store replaces the journal whole: written to a file of its own in the directory, synced,
// renamed over the journal, and the directory synced, before it answers.
func (f FileJournal) Store(j Journal) error {
	if err := j.check(); err != nil {
		return err
	}

	raw, err := json.Marshal(j)
	if err != nil {
		return fmt.Errorf("guestcheckout: encode the barrier's journal: %w", err)
	}

	// NEVER ONE ITS READER WOULD REFUSE: what is not written is never acted on.
	if len(raw) > maxJournal {
		return fmt.Errorf("guestcheckout: a barrier journal of %d bytes, more than %d", len(raw), maxJournal)
	}

	if err := os.MkdirAll(f.Dir, 0o700); err != nil {
		return fmt.Errorf("guestcheckout: make the barrier's directory: %w", err)
	}

	if err := ownedDir(f.Dir, f.UID); err != nil {
		return err
	}

	staged, err := os.CreateTemp(f.Dir, ".journal-*")
	if err != nil {
		return fmt.Errorf("guestcheckout: stage the barrier's journal: %w", err)
	}

	name := staged.Name()

	_, werr := staged.Write(raw)
	serr := staged.Sync()
	cerr := staged.Close()

	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(name)

		return fmt.Errorf("guestcheckout: stage the barrier's journal: %w", err)
	}

	if err := os.Rename(name, filepath.Join(f.Dir, journalFile)); err != nil {
		_ = os.Remove(name)

		return fmt.Errorf("guestcheckout: replace the barrier's journal: %w", err)
	}

	return syncDir(f.Dir)
}

// uniqueMembers says raw is one JSON value in which no object names a member twice, at any
// depth.
func uniqueMembers(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))

	ok := uniqueValue(dec)
	if !ok {
		return false
	}

	_, err := dec.Token()

	return errors.Is(err, io.EOF)
}

// uniqueValue reads one JSON value from dec, answering false for an object that names a
// member twice anywhere in it, or for anything that is not JSON.
func uniqueValue(dec *json.Decoder) bool {
	tok, err := dec.Token()
	if err != nil {
		return false
	}

	switch tok {
	case json.Delim('{'):
		seen := map[string]bool{}

		for dec.More() {
			key, err := dec.Token()
			name, ok := key.(string)

			if err != nil || !ok || seen[name] {
				return false
			}

			seen[name] = true

			if !uniqueValue(dec) {
				return false
			}
		}

		_, err := dec.Token()

		return err == nil
	case json.Delim('['):
		for dec.More() {
			if !uniqueValue(dec) {
				return false
			}
		}

		_, err := dec.Token()

		return err == nil
	default:
		return true
	}
}

// syncDir syncs a directory, so a rename in it is durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("guestcheckout: open %s to sync it: %w", dir, err)
	}

	serr := d.Sync()
	cerr := d.Close()

	if err := errors.Join(serr, cerr); err != nil {
		return fmt.Errorf("guestcheckout: sync %s: %w", dir, err)
	}

	return nil
}

// ownedDir refuses dir unless it is a directory, not a link, that uid owns and no one else
// may enter.
func ownedDir(dir string, uid uint32) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}

	st, ok := info.Sys().(*syscall.Stat_t)

	switch {
	case !info.IsDir():
		return fmt.Errorf("guestcheckout: %s is not a directory", dir)
	case !ok || st.Uid != uid:
		return fmt.Errorf("guestcheckout: %s is not its owner's", dir)
	case info.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("guestcheckout: %s may be entered by another than its owner", dir)
	}

	return nil
}
