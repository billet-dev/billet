package guestbrowser

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrRootPathsUnproved is a MicroVM guest whose programs or directories root could not prove its
// own: Chrome's path not taken, Chrome or Xvfb a program another account could change, or a
// directory another account could write.
var ErrRootPathsUnproved = errors.New("guestbrowser: the guest's own paths are not proved root's")

// ProveRootPaths is a MicroVM agent's proof, as real root, of what the engine in its namespace
// cannot prove (ADR-057): it reads root's files as the overflow account, so never as root's.
// Chrome's path is taken for it (Harden), its proof read back, and Chrome and Xvfb are each a
// program root owns on a path no other account may change; and each of dirs is a directory root
// owns whose every ancestor no other account may write. The engine does not walk them again.
// Could-not-tell refuses. Its proof of Chrome's taking is written at marker. The font directories
// the engine's digest and Chrome's fontconfig read (fonts, FontDirs in a guest) are held to the
// same rule, each that is there and every directory below it, since a font tree another account
// could change is one a launch's identity is learned from. Xvfb is held to its rule whether or not
// a launch is headful: an image carries it.
func ProveRootPaths(chrome, xvfb, marker string, fonts []string, dirs ...string) error {
	return proveRootPaths(chrome, xvfb, marker, 0, fonts, dirs...)
}

// ProveRootDirs proves, as root, that the nearest existing ancestor of each of dirs, itself
// included, is a directory root owns that no other account may write: what a MicroVM's agent
// asks before it makes anything under them.
func ProveRootDirs(dirs ...string) error { return proveRootDirs(0, dirs...) }

func proveRootDirs(owner uint32, dirs ...string) error {
	for _, dir := range dirs {
		at := dir

		for {
			_, err := os.Lstat(at)
			if err == nil {
				break
			}

			if !errors.Is(err, os.ErrNotExist) || at == "/" {
				return fmt.Errorf("%w: %s: %w", ErrRootPathsUnproved, at, err)
			}

			at = filepath.Dir(at)
		}

		if err := trusted(at, owner); err != nil {
			return fmt.Errorf("%w: %s: %w", ErrRootPathsUnproved, at, err)
		}
	}

	return nil
}

// proveRootPaths is ProveRootPaths for names owned by owner (root but in tests), its proof of
// Chrome's taking at marker, and the font directories fonts.
func proveRootPaths(chrome, xvfb, marker string, owner uint32, fonts []string, dirs ...string) error {
	if err := harden(chrome, owner, marker); err != nil {
		return fmt.Errorf("%w: Chrome's path: %w", ErrRootPathsUnproved, err)
	}

	switch taken, err := pathTaken(marker, owner, chrome); {
	case err != nil:
		return fmt.Errorf("%w: whether Chrome's path was taken: %w", ErrRootPathsUnproved, err)
	case !taken:
		return fmt.Errorf("%w: Chrome's path was not taken", ErrRootPathsUnproved)
	}

	for _, program := range []string{chrome, xvfb} {
		switch ok, err := executable(program, owner); {
		case err != nil:
			return fmt.Errorf("%w: %s: %w", ErrRootPathsUnproved, program, err)
		case !ok:
			return fmt.Errorf("%w: %s is no program root may run", ErrRootPathsUnproved, program)
		}
	}

	for _, dir := range dirs {
		if err := trusted(dir, owner); err != nil {
			return fmt.Errorf("%w: %s: %w", ErrRootPathsUnproved, dir, err)
		}
	}

	// THE FONTS, each directory that is there and every directory below it: an image carries
	// only some of them.
	for _, dir := range fonts {
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		}

		err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}

			if d.IsDir() {
				return trusted(path, owner)
			}

			return nil
		})
		if err != nil {
			return fmt.Errorf("%w: the fonts at %s: %w", ErrRootPathsUnproved, dir, err)
		}
	}

	return nil
}
