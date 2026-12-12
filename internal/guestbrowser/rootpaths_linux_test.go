package guestbrowser

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// rootPathsTree is a guest as ProveRootPaths reads it: an image's Chrome, an Xvfb its owner owns
// and no other account may change, a directory for the proof, and a directory of the session's.
func rootPathsTree(t *testing.T) (chrome, xvfb, marker, dir string) {
	t.Helper()

	_, chrome = chromeTree(t)

	bin := t.TempDir()
	xvfb = filepath.Join(bin, "Xvfb")

	if err := forkSafeWriteFile(xvfb, []byte("x"), 0o755); err != nil || os.Chmod(xvfb, 0o755) != nil || os.Chmod(bin, 0o755) != nil {
		t.Fatal(err)
	}

	run := t.TempDir()
	if err := os.Chmod(run, 0o755); err != nil {
		t.Fatal(err)
	}

	dir = t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	return chrome, xvfb, filepath.Join(run, "browser-path"), dir
}

// A MICROVM GUEST'S OWN PATHS ARE PROVED ROOT'S, OR NOTHING STARTS: an image's Chrome is taken and
// proved, Chrome and Xvfb programs only root may change, and each directory one no other account
// may write; an Xvfb another account may change, an Xvfb not there, or a directory another account
// may write is refused, as could-not-tell is.
func TestAMicroVMGuestsOwnPathsAreProvedRoots(t *testing.T) {
	t.Parallel()

	owner := uint32(os.Getuid())

	chrome, xvfb, marker, dir := rootPathsTree(t)
	if err := proveRootPaths(chrome, xvfb, marker, owner, dir); err != nil {
		t.Fatalf("a guest whose paths are root's: %v", err)
	}

	if taken, err := pathTaken(marker, owner, chrome); err != nil || !taken {
		t.Errorf("Chrome's path after the proof: taken %t, %v", taken, err)
	}

	for why, change := range map[string]func(chrome, xvfb, dir string) (string, string, string){
		"an Xvfb another account may change": func(c, x, d string) (string, string, string) {
			if err := os.Chmod(x, 0o777); err != nil {
				t.Fatal(err)
			}

			return c, x, d
		},
		"no Xvfb": func(c, x, d string) (string, string, string) { return c, x + "-none", d },
		"a directory another account may write": func(c, x, d string) (string, string, string) {
			if err := os.Chmod(d, 0o777); err != nil {
				t.Fatal(err)
			}

			return c, x, d
		},
		"a directory not there": func(c, x, d string) (string, string, string) { return c, x, filepath.Join(d, "none") },
		"a Chrome not there":    func(c, x, d string) (string, string, string) { return c + "-none", x, d },
	} {
		c, x, m, d := rootPathsTree(t)
		c, x, d = change(c, x, d)

		if err := proveRootPaths(c, x, m, owner, d); !errors.Is(err, ErrRootPathsUnproved) {
			t.Errorf("%s: %v, want ErrRootPathsUnproved", why, err)
		}
	}
}
