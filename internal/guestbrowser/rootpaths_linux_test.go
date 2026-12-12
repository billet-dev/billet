package guestbrowser

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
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

	fonts := t.TempDir()
	if err := os.MkdirAll(filepath.Join(fonts, "truetype"), 0o755); err != nil || os.Chmod(fonts, 0o755) != nil {
		t.Fatal(err)
	}

	if err := proveRootPaths(chrome, xvfb, marker, owner, []string{fonts, filepath.Join(fonts, "none")}, dir); err != nil {
		t.Fatalf("a guest whose paths are root's (a font directory absent among them): %v", err)
	}

	if taken, err := pathTaken(marker, owner, chrome); err != nil || !taken {
		t.Errorf("Chrome's path after the proof: taken %t, %v", taken, err)
	}

	// EACH REFUSAL BY ITS OWN CHECK: the words its error carries.
	for why, c := range map[string]struct {
		change func(chrome, xvfb, marker, dir, fonts string) (string, string, string, []string, []string)
		says   string
	}{
		"an Xvfb another account may change": {func(c, x, m, d, f string) (string, string, string, []string, []string) {
			if err := os.Chmod(x, 0o777); err != nil {
				t.Fatal(err)
			}

			return c, x, m, []string{d}, []string{f}
		}, "not root's alone"},
		"no Xvfb": {func(c, x, m, d, f string) (string, string, string, []string, []string) {
			return c, x + "-none", m, []string{d}, []string{f}
		}, "no program root may run"},
		"a second directory another account may write": {func(c, x, m, d, f string) (string, string, string, []string, []string) {
			bad := t.TempDir()
			if err := os.Chmod(bad, 0o777); err != nil {
				t.Fatal(err)
			}

			return c, x, m, []string{d, bad}, []string{f}
		}, "may be written by another account"},
		"a directory not there": {func(c, x, m, d, f string) (string, string, string, []string, []string) {
			return c, x, m, []string{filepath.Join(d, "none")}, []string{f}
		}, "no such file"},
		"a Chrome not there": {func(c, x, m, d, f string) (string, string, string, []string, []string) {
			return c + "-none", x, m, []string{d}, []string{f}
		}, "Chrome's path"},
		"a proof another account could write beside": {func(c, x, m, d, f string) (string, string, string, []string, []string) {
			if err := os.Chmod(filepath.Dir(m), 0o777); err != nil {
				t.Fatal(err)
			}

			return c, x, m, []string{d}, []string{f}
		}, "Chrome's path"},
		"a font directory another account may write": {func(c, x, m, d, f string) (string, string, string, []string, []string) {
			if err := os.Chmod(filepath.Join(f, "truetype"), 0o777); err != nil {
				t.Fatal(err)
			}

			return c, x, m, []string{d}, []string{f}
		}, "the fonts at"},
	} {
		ch, x, m, d := rootPathsTree(t)

		f := t.TempDir()
		if err := os.MkdirAll(filepath.Join(f, "truetype"), 0o755); err != nil || os.Chmod(f, 0o755) != nil {
			t.Fatal(err)
		}

		ch, x, m, dirs, fonts := c.change(ch, x, m, d, f)

		err := proveRootPaths(ch, x, m, owner, fonts, dirs...)
		if !errors.Is(err, ErrRootPathsUnproved) || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v, want ErrRootPathsUnproved saying %q", why, err, c.says)
		}
	}
}

// THE DIRECTORIES THE AGENT MAKES UNDER ARE PROVED AS FAR AS THEY ARE THERE: one not there yet is
// proved by its nearest ancestor, and an ancestor another account may write refuses.
func TestTheDirectoriesTheAgentMakesUnderAreProvedAsFarAsTheyAreThere(t *testing.T) {
	t.Parallel()

	owner := uint32(os.Getuid())

	base := t.TempDir()
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := proveRootDirs(owner, filepath.Join(base, "run", "billet"), base); err != nil {
		t.Errorf("directories not there yet under one that is root's: %v", err)
	}

	open := t.TempDir()
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}

	if err := proveRootDirs(owner, base, filepath.Join(open, "run", "billet")); !errors.Is(err, ErrRootPathsUnproved) ||
		!strings.Contains(err.Error(), "may be written by another account") {
		t.Errorf("a directory not there yet under one any account may write: %v, want it refused", err)
	}
}
