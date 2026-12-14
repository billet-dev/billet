package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ONE FILE, ONE KEY, WHATEVER IT IS CALLED (#2015). Key paths are compared lexically and absolutely at load,
// which by design cannot see two directories linked to one place, or two links to one file. Where a host is
// at hand the files themselves are compared: two existing paths by their identity (one inode, through any
// link), and a missing one by where the kernel would create it, its existing ancestors and any dangling link
// resolved in order, since a restored host's second App's key is legitimately absent and its path can still
// be another App's file.

// maxKeyPathLinks bounds the links one key path's resolution follows, as the kernel's own limit does.
const maxKeyPathLinks = 40

// SharedKeyFiles is every pair of paths that are one file on this host, said by their fields, and every
// path this host could not tell about (neither resolved nor proved absent), which decides nothing.
func SharedKeyFiles(paths []KeyPath) ([]string, []string) {
	type file struct {
		KeyPath
		info     os.FileInfo
		resolved string
	}

	var (
		files          []file
		shared, unread []string
	)
	for _, p := range paths {
		resolved, err := resolveKeyPath(p.Path, 0)
		if err != nil {
			unread = append(unread, p.Where)

			continue
		}
		f := file{KeyPath: p, resolved: resolved}
		switch info, err := os.Stat(p.Path); {
		case err == nil:
			f.info = info
		case !errors.Is(err, fs.ErrNotExist):
			unread = append(unread, p.Where)

			continue
		}
		files = append(files, f)
	}

	for i := range files {
		for j := i + 1; j < len(files); j++ {
			a, b := files[i], files[j]
			if a.resolved == b.resolved || a.info != nil && b.info != nil && os.SameFile(a.info, b.info) {
				shared = append(shared, fmt.Sprintf("%s and %s are one file on this host", a.Where, b.Where))
			}
		}
	}

	return shared, unread
}

// resolveKeyPath is the absolute, link-free path the kernel would open or create for raw: an existing path
// resolved whole (each `..` after the link before it, as the kernel walks it), a dangling link followed to
// its target, and a missing name joined to its directory resolved the same way.
func resolveKeyPath(raw string, links int) (string, error) {
	if links > maxKeyPathLinks {
		return "", errors.New("too many links")
	}

	info, err := os.Lstat(raw)
	switch {
	case err == nil && info.Mode()&fs.ModeSymlink != 0:
		if _, err := os.Stat(raw); err == nil {
			return resolvedAbsolute(raw)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		target, err := os.Readlink(raw)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			dir, _ := splitRaw(raw)
			target = dir + string(filepath.Separator) + target
		}

		return resolveKeyPath(target, links+1)
	case err == nil:
		return resolvedAbsolute(raw)
	case errors.Is(err, fs.ErrNotExist):
		dir, base := splitRaw(raw)
		if base == "" || base == "." || base == ".." {
			return "", fmt.Errorf("a missing path ending in %q", base)
		}
		resolved, err := resolveKeyPath(dir, links)
		if err != nil {
			return "", err
		}

		return filepath.Join(resolved, base), nil
	default:
		return "", err
	}
}

// resolvedAbsolute is an existing path with every link resolved, made absolute.
func resolvedAbsolute(raw string) (string, error) {
	resolved, err := filepath.EvalSymlinks(raw)
	if err != nil {
		return "", err
	}

	return filepath.Abs(resolved)
}

// splitRaw splits raw at its last separator without cleaning it, so a `..` stays where the kernel reads it:
// the directory (the current one for a bare name, the root for a name under it) and the name.
func splitRaw(raw string) (string, string) {
	raw = strings.TrimRight(raw, string(filepath.Separator))
	i := strings.LastIndexByte(raw, filepath.Separator)
	switch {
	case i < 0:
		return ".", raw
	case i == 0:
		return string(filepath.Separator), raw[1:]
	default:
		return raw[:i], raw[i+1:]
	}
}
