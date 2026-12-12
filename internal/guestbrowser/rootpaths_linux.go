package guestbrowser

import (
	"errors"
	"fmt"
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
// Could-not-tell refuses. Its proof of Chrome's taking is written at marker.
func ProveRootPaths(chrome, xvfb, marker string, dirs ...string) error {
	return proveRootPaths(chrome, xvfb, marker, 0, dirs...)
}

// proveRootPaths is ProveRootPaths for names owned by owner (root but in tests), its proof of
// Chrome's taking at marker.
func proveRootPaths(chrome, xvfb, marker string, owner uint32, dirs ...string) error {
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

	return nil
}
