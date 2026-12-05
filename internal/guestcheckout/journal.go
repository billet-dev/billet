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

	file, err := os.OpenFile(filepath.Join(f.Dir, journalFile), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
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

	if !info.Mode().IsRegular() || info.Size() > maxJournal {
		return Journal{}, errors.New("guestcheckout: the barrier's journal is not a file of a journal's size")
	}

	raw, err := io.ReadAll(io.LimitReader(file, maxJournal+1))
	if err != nil {
		return Journal{}, fmt.Errorf("guestcheckout: read the barrier's journal: %w", err)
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
