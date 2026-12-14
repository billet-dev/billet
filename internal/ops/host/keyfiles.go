package host

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// ONE FILE, ONE KEY, WHATEVER IT IS CALLED (#2015). Config compares App key paths lexically and absolutely,
// which by design cannot see two directories linked to one place, or two links to one file. Where a host is at
// hand the files themselves are compared: two existing paths by their identity (one inode, through any link),
// and a missing one by its directory resolved through every link, since a restored host's second App's key is
// legitimately absent and its path can still be another App's file.

// keyFile is a declared key path as this host resolves it.
type keyFile struct {
	config.KeyPath
	info     os.FileInfo
	resolved string
}

// sharedKeyFiles is every pair of declared App key paths that are one file on this host, said by their fields,
// and every path whose file this host could not tell about (neither read nor proved absent), which decides
// nothing.
func sharedKeyFiles(paths []config.KeyPath) ([]string, []string) {
	var (
		files          []keyFile
		shared, unread []string
	)
	for _, p := range paths {
		f := keyFile{KeyPath: p}
		abs, err := filepath.Abs(p.Path)
		if err != nil {
			unread = append(unread, p.Where)

			continue
		}
		switch info, err := os.Stat(abs); {
		case err == nil:
			f.info = info
			if f.resolved, err = filepath.EvalSymlinks(abs); err != nil {
				unread = append(unread, p.Where)

				continue
			}
		case errors.Is(err, fs.ErrNotExist):
			dir, derr := filepath.EvalSymlinks(filepath.Dir(abs))
			if derr != nil {
				if !errors.Is(derr, fs.ErrNotExist) {
					unread = append(unread, p.Where)
				}

				continue
			}
			f.resolved = filepath.Join(dir, filepath.Base(abs))
		default:
			unread = append(unread, p.Where)

			continue
		}
		files = append(files, f)
	}

	for i := range files {
		for j := i + 1; j < len(files); j++ {
			a, b := files[i], files[j]
			same := a.resolved == b.resolved || a.info != nil && b.info != nil && os.SameFile(a.info, b.info)
			if same {
				shared = append(shared, fmt.Sprintf("%s and %s are one file on this host", a.Where, b.Where))
			}
		}
	}

	return shared, unread
}

// checkKeyFilesDistinct says whether the config's App key paths are distinct files on this host, and answers
// a verdict when two are one.
func checkKeyFilesDistinct(env cli.Env, cfg *config.Config) error {
	paths := cfg.KeyPaths()
	if len(paths) < 2 {
		return nil
	}

	shared, unread := sharedKeyFiles(paths)
	if len(unread) > 0 {
		fmt.Fprintf(env.Stdout, "key files   could not tell whether %s name another App's key file\n",
			strings.Join(unread, ", "))
	}
	if len(shared) > 0 {
		fmt.Fprintf(env.Stdout, "key files   FAILED: %s\n", strings.Join(shared, "; "))

		return fmt.Errorf("two App keys are one file, and every App holds its own key: %s", strings.Join(shared, "; "))
	}
	fmt.Fprintf(env.Stdout, "key files   %d App keys, each a file of its own\n", len(paths))

	return nil
}
