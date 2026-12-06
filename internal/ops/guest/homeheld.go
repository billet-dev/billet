package guest

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/guestcheckout"
)

// defaultHeldHome is where the receiver keeps the documents of the owner's home it mounted
// (#514): under /run, which is the guest's memory and never a disk, root's alone. An aborted
// suspend unmounted the home, and its VM runs on with the same compute and the same key, so
// the checkout service mounts it again from the confirmed document and no credential crosses
// the wire for it. A resume's guest is pushed its new compute's home, which replaces it.
//
// IT GIVES GUEST ROOT NOTHING IT DID NOT HAVE: root mounted the home with the same key, and
// can read it from the mount's own client.
const defaultHeldHome = "/run/billet/home"

// The documents kept: the one a mount is being made from, and the last one whose mount was
// verified, which only a verified replacement takes the place of.
const (
	heldPending   = "pending"
	heldConfirmed = "confirmed"
)

// maxHeldHome bounds a document read back: a home's document is a few hundred bytes.
const maxHeldHome = 64 << 10

// heldHome is the directory the documents are kept in, and the uid that must own it: root's,
// or a test's own. Every file in it is reached through the directory's descriptor, never a
// path walked again, and no link is followed.
type heldHome struct {
	dir string
	uid uint32
}

// open makes the directory 0700 if it is not there, and answers its descriptor once it is
// proved a directory, not a link, that uid owns and no one else may enter.
func (h heldHome) open() (int, error) {
	if err := guestcheckout.PrivateDir(h.dir); err != nil {
		return -1, fmt.Errorf("make %s: %w", h.dir, err)
	}

	fd, err := unix.Open(h.dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open %s: %w", h.dir, err)
	}

	if err := ownedFD(fd, h.dir, h.uid); err != nil {
		_ = unix.Close(fd)

		return -1, err
	}

	return fd, nil
}

// ownedFD refuses fd unless it is a directory uid owns and no one else may enter.
func ownedFD(fd int, name string, uid uint32) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("stat %s: %w", name, err)
	}

	switch {
	case st.Mode&unix.S_IFMT != unix.S_IFDIR:
		return fmt.Errorf("%s is not a directory", name)
	case st.Uid != uid:
		return fmt.Errorf("%s is not its owner's", name)
	case st.Mode&0o077 != 0:
		return fmt.Errorf("%s may be entered by another than its owner", name)
	}

	return nil
}

// keep keeps document as the pending one, replaced whole by a rename so a reader never sees
// half of one: kept before its mount, so a home this guest mounted always has its document.
func (h heldHome) keep(document []byte) error {
	dir, err := h.open()
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dir) }()

	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fmt.Errorf("name the home's staged document: %w", err)
	}

	staged := ".document-" + hex.EncodeToString(suffix[:])

	fd, err := unix.Openat(dir, staged, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("stage the home's document: %w", err)
	}

	f := os.NewFile(uintptr(fd), staged)

	_, werr := f.Write(document)
	serr := f.Sync()
	cerr := f.Close()

	if err := errors.Join(werr, serr, cerr); err != nil {
		return fmt.Errorf("stage the home's document: %w", errors.Join(err, unix.Unlinkat(dir, staged, 0)))
	}

	if err := unix.Renameat(dir, staged, dir, heldPending); err != nil {
		return fmt.Errorf("keep the home's document: %w", errors.Join(err, unix.Unlinkat(dir, staged, 0)))
	}

	return unix.Fsync(dir)
}

// confirm makes the pending document the confirmed one, once its mount was verified: the
// last confirmed one stays until then.
func (h heldHome) confirm() error {
	dir, err := h.open()
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dir) }()

	if err := unix.Renameat(dir, heldPending, dir, heldConfirmed); err != nil {
		return fmt.Errorf("confirm the home's document: %w", err)
	}

	return unix.Fsync(dir)
}

// pending says a document was kept and not yet confirmed: a mount from it under way, or one a
// receiver that stopped left. What is pending is could-not-tell to everything but the
// receiver that keeps it.
func (h heldHome) pending() (bool, error) {
	if _, err := os.Lstat(h.dir); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	dir, err := h.open()
	if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(dir) }()

	var st unix.Stat_t

	switch err := unix.Fstatat(dir, heldPending, &st, unix.AT_SYMLINK_NOFOLLOW); {
	case errors.Is(err, unix.ENOENT):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("look up the home's pending document: %w", err)
	}

	return true, nil
}

// dropPending removes the pending document, once nothing was mounted from it.
func (h heldHome) dropPending() error {
	dir, err := h.open()
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dir) }()

	if err := unix.Unlinkat(dir, heldPending, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("remove the home's pending document: %w", err)
	}

	return unix.Fsync(dir)
}

// confirmed is the confirmed document, and false when none was ever confirmed.
func (h heldHome) confirmed() ([]byte, bool, error) { return h.read(heldConfirmed) }

// pendingDocument is the document kept and not yet confirmed, and false when none is.
func (h heldHome) pendingDocument() ([]byte, bool, error) { return h.read(heldPending) }

// read is the document kept under name, and false when none is.
func (h heldHome) read(name string) ([]byte, bool, error) {
	if _, err := os.Lstat(h.dir); errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}

	dir, err := h.open()
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = unix.Close(dir) }()

	// NEVER WAITING ON A FIFO, and judged through the descriptor that is read: a regular file
	// its owner alone may reach, of a document's size.
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, fmt.Errorf("open the home's document: %w", err)
	}

	f := os.NewFile(uintptr(fd), name)
	defer func() { _ = f.Close() }()

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, false, fmt.Errorf("stat the home's document: %w", err)
	}

	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size == 0 || st.Size > maxHeldHome || st.Uid != h.uid ||
		st.Mode&0o077 != 0 {
		return nil, false, errors.New("the home's document is not its owner's file of a document's size")
	}

	document := make([]byte, st.Size)
	if _, err := f.ReadAt(document, 0); err != nil {
		return nil, false, fmt.Errorf("read the home's document: %w", err)
	}

	return document, true, nil
}
