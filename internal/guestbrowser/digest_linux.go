//go:build linux

package guestbrowser

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/regularfile"
)

// CHROME'S DIRECTORY, DIGESTED (#1109): what a completion's guest says it installed, and what a
// browser golden's guest compares at its hold. Version 1 is a SHA-256 over every file and link
// below the directory, in a depth-first walk that takes each directory's names in byte order,
// each its kind, its path below the directory and what it holds: a file's size and the SHA-256
// of its bytes, a link's target as it reads. Every field is length-prefixed, so no two sets of
// files and links spell the same bytes.
//
// NOT IN IT: modes, owners, times and extended attributes, so Harden, which changes modes alone,
// leaves it as it was; and a directory but by what it holds, since Chrome run as root makes an
// empty extensions directory in its own (measured 2026-12-15, Chrome 159), and an empty directory
// loads nothing.

const (
	// maxDigested bounds the entries the digest takes, as Harden's walk is bounded.
	maxDigested = maxHardened
	// maxDigestedBytes bounds the bytes of files it reads: Chrome's directory holds about half a
	// gigabyte.
	maxDigestedBytes = 8 << 30
	// maxDigestDepth bounds how deep below the directory it goes.
	maxDigestDepth = 64
)

// The kinds of entry, as the digest spells them.
const (
	digestFile = 'f'
	digestLink = 'l'
)

// Digest is version 1 of the digest of the directory dir (#1109), in lower-case hex: an
// absolute, clean path, each name on it opened from the last without following a link. It
// answers an error, never a digest of part of it, for a directory past its bounds, one that holds
// another mount, or a name that is neither a file, a directory nor a link.
func Digest(dir string) (string, error) { return digest(dir, maxDigested, maxDigestedBytes) }

// digest is Digest within bounds of entries and bytes of its caller's.
func digest(dir string, entries int, bytes int64) (string, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return "", fmt.Errorf("guestbrowser: %s is not an absolute, clean path", dir)
	}

	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("guestbrowser: open /: %w", err)
	}

	if dir != "/" {
		for _, name := range strings.Split(strings.TrimPrefix(dir, "/"), "/") {
			next, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			_ = unix.Close(fd)

			if err != nil {
				return "", fmt.Errorf("guestbrowser: open %s on the path of %s: %w", name, dir, err)
			}

			fd = next
		}
	}

	defer unix.Close(fd)

	top, err := mountOf(fd)
	if err != nil {
		return "", err
	}

	d := &digesting{sum: sha256.New(), mount: top, left: entries, bytes: bytes}

	if err := d.dir(fd, "", 0); err != nil {
		return "", err
	}

	return hex.EncodeToString(d.sum.Sum(nil)), nil
}

// digesting is one walk of a directory being digested: the sum, the mount it stays on, and how
// many more entries and bytes it takes.
type digesting struct {
	sum   hash.Hash
	mount regularfile.Mount
	left  int
	bytes int64
}

// record writes one entry: its kind, its path, and what it holds.
func (d *digesting) record(kind byte, path string, holds []byte) {
	var n [8]byte

	_, _ = d.sum.Write([]byte{kind})
	binary.BigEndian.PutUint64(n[:], uint64(len(path)))
	_, _ = d.sum.Write(n[:])
	_, _ = d.sum.Write([]byte(path))
	binary.BigEndian.PutUint64(n[:], uint64(len(holds)))
	_, _ = d.sum.Write(n[:])
	_, _ = d.sum.Write(holds)
}

// dir digests every name in the directory fd, at rel, in byte order.
func (d *digesting) dir(fd int, rel string, depth int) error {
	if depth >= maxDigestDepth {
		return errors.New("guestbrowser: the directory digested is deeper than its bound")
	}

	if err := d.onMount(fd); err != nil {
		return err
	}

	dup, err := unix.Dup(fd)
	if err != nil {
		return fmt.Errorf("guestbrowser: read a directory digested: %w", err)
	}

	f := os.NewFile(uintptr(dup), "digested-directory")
	defer f.Close()

	var names []string

	for {
		entries, err := f.ReadDir(256)

		for _, e := range entries {
			d.left--
			if d.left < 0 {
				return errors.New("guestbrowser: the directory digested holds more than its bound")
			}

			names = append(names, e.Name())
		}

		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return fmt.Errorf("guestbrowser: read a directory digested: %w", err)
		}
	}

	// BYTE ORDER, whatever order the filesystem lists them in.
	slices.Sort(names)

	for _, name := range names {
		path := name
		if rel != "" {
			path = rel + "/" + name
		}

		if err := d.entry(f, path, name, depth); err != nil {
			return err
		}
	}

	return nil
}

// entry digests the name in the directory dir, at path, by a descriptor of its own.
func (d *digesting) entry(dir *os.File, path, name string, depth int) error {
	fd := int(dir.Fd())

	var st unix.Stat_t
	if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("guestbrowser: read a name in the directory digested: %w", err)
	}

	if !d.mount.Holds(regularfile.Mount{Dev: st.Dev}) {
		return errors.New("guestbrowser: the directory digested holds another filesystem's mount")
	}

	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		buf := make([]byte, maxLink)

		n, err := unix.Readlinkat(fd, name, buf)
		if err != nil {
			return fmt.Errorf("guestbrowser: read a link in the directory digested: %w", err)
		}

		if n >= len(buf) {
			return errors.New("guestbrowser: a link in the directory digested is longer than its bound")
		}

		d.record(digestLink, path, buf[:n])

		return nil
	case unix.S_IFDIR:
		child, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("guestbrowser: open a directory in the directory digested: %w", err)
		}
		defer unix.Close(child)

		return d.dir(child, path, depth+1)
	case unix.S_IFREG:
		return d.file(dir, path, name)
	default:
		return errors.New("guestbrowser: the directory digested holds a name that is neither a file, a " +
			"directory nor a link")
	}
}

// file digests the regular file name in the directory dir, at path: its size and the SHA-256 of
// its bytes, read from the descriptor opened, which must hold a regular file of the size it
// says and nothing past it.
//
// OPENED AS THE ONE OPEN THAT OPENS NO DEVICE (regularfile.OpenAt), so a name swapped for one
// since it was read is refused before anything of it is opened.
func (d *digesting) file(dir *os.File, path, name string) error {
	f, info, err := regularfile.OpenAt(dir, name)
	if err != nil {
		return fmt.Errorf("guestbrowser: open a file in the directory digested: %w", err)
	}
	defer f.Close()

	if err := d.onMount(int(f.Fd())); err != nil {
		return err
	}

	// NONE MAY BE WRITING IT: a read lease is refused while any open file description, or a shared
	// mapping, holds the file for writing, so a process that opened it before its path was taken,
	// and would write after the digest, is refused here rather than digested past. The lease goes
	// with the descriptor, closed once the file is read; a later open for writing is the path's to
	// refuse.
	if _, err := unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_RDLCK); err != nil {
		if errors.Is(err, unix.EAGAIN) {
			return errors.New("guestbrowser: a file in the directory digested is open for writing")
		}

		return fmt.Errorf("guestbrowser: hold a file in the directory digested against its writers: %w", err)
	}

	size := info.Size()

	d.bytes -= size
	if d.bytes < 0 {
		return errors.New("guestbrowser: the directory digested holds more bytes than its bound")
	}

	sum := sha256.New()

	// ONE BYTE PAST ITS SIZE, so a file that grew while it was read is told apart.
	n, err := io.Copy(sum, io.LimitReader(f, size+1))
	if err != nil {
		return fmt.Errorf("guestbrowser: read a file in the directory digested: %w", err)
	}

	if n != size {
		return errors.New("guestbrowser: a file in the directory digested changed while it was read")
	}

	holds := make([]byte, 8, 8+sha256.Size)
	binary.BigEndian.PutUint64(holds, uint64(size))
	holds = sum.Sum(holds)

	d.record(digestFile, path, holds)

	return nil
}

// onMount refuses what fd holds unless it is on the digested directory's mount.
func (d *digesting) onMount(fd int) error {
	m, err := mountOf(fd)
	if err != nil {
		return err
	}

	if !d.mount.Holds(m) {
		return errors.New("guestbrowser: the directory digested holds another mount")
	}

	return nil
}
