package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ONE FILE, ONE KEY, WHATEVER IT IS CALLED (#2015). Key paths are compared lexically and absolutely at load,
// which by design cannot see two directories linked to one place, or two links to one file. Where a host is
// at hand the files themselves are compared, as the kernel would reach them: two existing paths by their
// identity (one inode, through any link), and a missing one by the directory it would be created under (its
// deepest existing ancestor, by identity, so a bind mount or a link is seen through) and the names beneath
// it, since a restored host's second App's key is legitimately absent and its path can still be another
// App's file. Names beneath one directory that differ only in case may be one file on a case-insensitive
// volume, which is could-not-tell.

// maxKeyPathLinks bounds the dangling links one key path's resolution follows, as the kernel's own limit does.
const maxKeyPathLinks = 40

// keyLocation is where the kernel would reach a key path: an existing file, or the deepest existing ancestor
// of a missing one and the names beneath it.
type keyLocation struct {
	file     os.FileInfo
	ancestor os.FileInfo
	beneath  []string
}

// SharedKeyFiles is every pair of paths that are one file on this host, said by their fields, and every
// path this host could not tell about, which decides nothing by itself.
func SharedKeyFiles(paths []KeyPath) ([]string, []string) {
	type located struct {
		where string
		at    keyLocation
	}

	var (
		found          []located
		shared, unread []string
	)
	for _, p := range paths {
		at, err := locateKeyPath(p.Path)
		if err != nil {
			unread = append(unread, p.Where)

			continue
		}
		found = append(found, located{p.Where, at})
	}

	for i := range found {
		for j := i + 1; j < len(found); j++ {
			a, b := found[i], found[j]
			switch {
			case a.at.file != nil && b.at.file != nil:
				if os.SameFile(a.at.file, b.at.file) {
					shared = append(shared, fmt.Sprintf("%s and %s are one file on this host", a.where, b.where))
				}
			case a.at.file == nil && b.at.file == nil && os.SameFile(a.at.ancestor, b.at.ancestor):
				an, bn := strings.Join(a.at.beneath, "/"), strings.Join(b.at.beneath, "/")
				switch {
				case an == bn:
					shared = append(shared, fmt.Sprintf("%s and %s are one file on this host", a.where, b.where))
				case strings.HasPrefix(bn+"/", an+"/") || strings.HasPrefix(an+"/", bn+"/"):
					// ONE IS THE OTHER'S DIRECTORY: the name would have to be a file and a directory at once.
					shared = append(shared, fmt.Sprintf("%s and %s are a file and the directory it would be "+
						"created in, on this host", a.where, b.where))
				case strings.EqualFold(an, bn), foldedPrefix(an, bn), !isASCII(an) || !isASCII(bn):
					// COULD-NOT-TELL, NEVER DISTINCT, where the volume's own rules may fold the names together:
					// one file under case folding, one the other's directory under it, or non-ASCII names a
					// normalization-insensitive volume (APFS) may hold as one, which this compares no further.
					unread = append(unread, a.where, b.where)
				}
			}
			// A MISSING PATH IS NEVER AN EXISTING FILE: the kernel would reach the file at its name, and the path
			// would exist.
		}
	}
	slices.Sort(unread)

	return shared, slices.Compact(unread)
}

// foldedPrefix says whether one path is the other's directory once case is folded.
func foldedPrefix(a, b string) bool {
	la, lb := strings.ToLower(a)+"/", strings.ToLower(b)+"/"

	return strings.HasPrefix(la, lb) || strings.HasPrefix(lb, la)
}

// isASCII says whether s is ASCII alone, whose names no volume normalizes.
func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}

	return true
}

// locateKeyPath is where the kernel would open or create raw, a relative path read from the working
// directory as the kernel reads it, never from a cleaned spelling, so a `..` follows the link before it.
func locateKeyPath(raw string) (keyLocation, error) {
	if raw == "" || strings.HasSuffix(raw, string(filepath.Separator)) {
		return keyLocation{}, errors.New("not a file's path")
	}
	// FROM ".", NEVER $PWD: os.Getwd may answer a name for the working directory whose parent is not the
	// kernel's, as at a bind mount's root.
	if !filepath.IsAbs(raw) {
		raw = "." + string(filepath.Separator) + raw
	}

	return locate(raw, 0)
}

// locate is locateKeyPath for a raw that is absolute or begins at ".", following at most maxKeyPathLinks dangling links.
func locate(raw string, links int) (keyLocation, error) {
	if links > maxKeyPathLinks {
		return keyLocation{}, errors.New("too many links")
	}

	info, err := os.Stat(raw)
	switch {
	case err == nil:
		return keyLocation{file: info}, nil
	case !errors.Is(err, fs.ErrNotExist):
		return keyLocation{}, err
	}

	// A DANGLING LINK is created at its target.
	if l, err := os.Lstat(raw); err == nil && l.Mode()&fs.ModeSymlink != 0 {
		target, err := os.Readlink(raw)
		if err != nil {
			return keyLocation{}, err
		}
		if !filepath.IsAbs(target) {
			dir, _ := splitRaw(raw)
			target = dir + string(filepath.Separator) + target
		}

		return locate(target, links+1)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return keyLocation{}, err
	}

	dir, name := splitRaw(raw)
	switch name {
	case ".":
		return locate(dir, links)
	case "", "..":
		return keyLocation{}, fmt.Errorf("a missing path ending in %q", name)
	}

	parent, err := locate(dir, links)
	switch {
	case err != nil:
		return keyLocation{}, err
	case parent.file != nil && !parent.file.IsDir():
		return keyLocation{}, errors.New("a missing path under a file")
	case parent.file != nil:
		return keyLocation{ancestor: parent.file, beneath: []string{name}}, nil
	default:
		return keyLocation{ancestor: parent.ancestor, beneath: append(slices.Clone(parent.beneath), name)}, nil
	}
}

// splitRaw splits raw at its last separator without cleaning it, so a `..` stays where the kernel reads it:
// the directory, its repeated separators dropped as the kernel drops them (the root for a name under it), and
// the name.
func splitRaw(raw string) (string, string) {
	i := strings.LastIndexByte(raw, filepath.Separator)
	dir := strings.TrimRight(raw[:max(i, 0)], string(filepath.Separator))
	if dir == "" {
		dir = string(filepath.Separator)
	}

	return dir, raw[i+1:]
}
