// Package homeempty empties an owner's home for its removal (#1465): everything under the
// home's root removed by descriptor, following no link and never leaving the root's
// filesystem, within its caller's bound, counted, and the root read back. On Linux it also
// mounts an EFS home through its tunnel's loopback listener in a mount namespace of its own.
// A leaf: the standard library and x/sys/unix.
package homeempty

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// Outcome is what became of a home's emptying: a closed set.
type Outcome string

const (
	// Emptied is a home whose root was read back holding nothing.
	Emptied Outcome = "emptied"
	// Partial is a home whose bound ran out with more left: emptied again, it goes on.
	Partial Outcome = "partial"
	// Stuck is a home holding an entry that could not be removed, or one on another
	// filesystem than its root's, which emptied again would not be either.
	Stuck Outcome = "stuck"
)

// Result is a home's emptying: its outcome and how many entries it removed.
type Result struct {
	Outcome Outcome
	Removed int64
}

// Empty removes everything under the directory root, a descriptor its caller opened and
// closes, and leaves root itself: each directory emptied and removed depth first, by
// descriptor, following no link; one it may not enter or write made its owner's (0700)
// first, since every operation through an owner's access point is that owner's; an entry
// on another filesystem than root's left, and the home said stuck. It stops at ctx's end,
// partial. Anything it could not read is an error, never an outcome.
func Empty(ctx context.Context, root int) (Result, error) {
	var self unix.Stat_t
	if err := unix.Fstat(root, &self); err != nil {
		return Result{}, fmt.Errorf("homeempty: read the home's root: %w", err)
	}

	if self.Mode&unix.S_IFMT != unix.S_IFDIR {
		return Result{}, errors.New("homeempty: the home's root is not a directory")
	}

	e := emptier{dev: devOf(&self)}

	if err := e.children(ctx, root, &self); err != nil {
		return Result{}, err
	}

	// READ BACK, ONE NAME: only a root holding nothing is emptied.
	left, err := anyName(root)
	if err != nil {
		return Result{}, fmt.Errorf("homeempty: read the home's root back: %w", err)
	}

	switch {
	case !left:
		return Result{Outcome: Emptied, Removed: e.removed}, nil
	case e.stuck:
		return Result{Outcome: Stuck, Removed: e.removed}, nil
	default:
		// ITS BOUND RAN OUT, or something was made meanwhile: asked again, it goes on.
		return Result{Outcome: Partial, Removed: e.removed}, nil
	}
}

// emptier is one emptying's state.
type emptier struct {
	dev     uint64
	removed int64
	stuck   bool
}

// children removes every entry of the directory dir, whose stat is st.
func (e *emptier) children(ctx context.Context, dir int, st *unix.Stat_t) error {
	// A DIRECTORY ITS OWNER MAY NOT WRITE OR ENTER is made so, which the owner may.
	if st.Mode&0o700 != 0o700 {
		if err := unix.Fchmod(dir, 0o700); err != nil {
			return e.stuckOr(err, "make a directory its owner's")
		}
	}

	// IN BATCHES, the bound asked between them: a directory too large to read whole within it is
	// still gone on with.
	dup, err := unix.Openat(dir, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return e.stuckOr(err, "read a directory")
	}

	f := os.NewFile(uintptr(dup), "home-dir")
	defer f.Close()

	for ctx.Err() == nil {
		batch, err := f.Readdirnames(readBatch)
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return e.stuckOr(err, "read a directory")
		}

		for _, n := range batch {
			if ctx.Err() != nil {
				return nil
			}

			if err := e.entry(ctx, dir, n); err != nil {
				return err
			}
		}
	}

	return nil
}

// readBatch is how many names a directory is read in at a time.
const readBatch = 256

// entry removes the entry name of dir, emptying it first when it is a directory.
func (e *emptier) entry(ctx context.Context, dir int, name string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}

		return fmt.Errorf("homeempty: read an entry: %w", err)
	}

	// ANOTHER FILESYSTEM is never entered or removed.
	if devOf(&st) != e.dev {
		e.stuck = true

		return nil
	}

	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return e.unlink(dir, name, 0)
	}

	sub, err := e.openDir(dir, name, &st)
	if err != nil {
		return e.stuckOr(err, "open a directory")
	}

	var subSt unix.Stat_t

	err = unix.Fstat(sub, &subSt)
	if err == nil && (subSt.Dev != st.Dev || subSt.Ino != st.Ino) {
		// IT CHANGED SINCE IT WAS READ: left for the next emptying.
		_ = unix.Close(sub)

		return nil
	}

	if err == nil {
		err = e.children(ctx, sub, &subSt)
	}

	_ = unix.Close(sub)

	if err != nil || ctx.Err() != nil {
		return err
	}

	return e.unlink(dir, name, unix.AT_REMOVEDIR)
}

// openDir opens dir's directory name following no link, made enterable first when it is not:
// through a descriptor pinned to the directory st read, never by its name, which a link put there
// meanwhile would have the change follow.
func (e *emptier) openDir(dir int, name string, st *unix.Stat_t) (int, error) {
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

	fd, err := unix.Openat(dir, name, flags, 0)
	if !errors.Is(err, unix.EACCES) {
		return fd, err
	}

	if err := chmodPinned(dir, name, st); err != nil {
		return -1, err
	}

	return unix.Openat(dir, name, flags, 0)
}

// unlink removes dir's entry name, counted; one already gone is none.
func (e *emptier) unlink(dir int, name string, flags int) error {
	err := unix.Unlinkat(dir, name, flags)

	switch {
	case err == nil:
		e.removed++

		return nil
	case errors.Is(err, unix.ENOENT):
		return nil
	case flags&unix.AT_REMOVEDIR != 0 && errors.Is(err, unix.ENOTEMPTY):
		// SOMETHING WAS MADE IN IT MEANWHILE, or it could not be emptied: the read back says.
		return nil
	default:
		return e.stuckOr(err, "remove an entry")
	}
}

// stuckOr is a refusal the owner's own access cannot pass (EACCES, EPERM, EROFS, EBUSY) as
// the home stuck, and anything else as could-not-tell.
func (e *emptier) stuckOr(err error, what string) error {
	if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.EROFS) ||
		errors.Is(err, unix.EBUSY) {
		e.stuck = true

		return nil
	}

	return fmt.Errorf("homeempty: %s: %w", what, err)
}

// anyName says whether the directory fd holds any name, read through a descriptor of its own, one
// name at most.
func anyName(fd int) (bool, error) {
	dup, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}

	f := os.NewFile(uintptr(dup), "home-dir-"+strconv.Itoa(fd))
	defer f.Close()

	switch _, err := f.Readdirnames(1); {
	case errors.Is(err, io.EOF):
		return false, nil
	case err != nil:
		return false, err
	}

	return true, nil
}
