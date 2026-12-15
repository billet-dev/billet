//go:build linux

package guestbrowser

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// digestTree makes a small stand-in for Chrome's directory under a directory of the test's own.
func digestTree(t *testing.T) string {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "chrome")

	for path, body := range map[string]string{
		"chrome":             "ELF chrome",
		"locales/en-US.pak":  "en",
		"locales/fr.pak":     "fr",
		"lib/libEGL.so":      "egl",
		"MEIPreload/a/b.txt": "deep",
	} {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Symlink("lib/libEGL.so", filepath.Join(dir, "libEGL.so")); err != nil {
		t.Fatal(err)
	}

	return dir
}

func digestOf(t *testing.T, dir string) string {
	t.Helper()

	sum, err := Digest(dir)
	if err != nil {
		t.Fatalf("Digest(%s): %v", dir, err)
	}

	return sum
}

// VERSION 1, SPELLED OUT BY HAND (#1109): a completion records it and a fork's hold compares it,
// so its encoding never moves under either. Each entry is its kind, its path's length and its
// path, and the length and bytes of what it holds, in a depth-first walk in byte order.
func TestTheDigestIsVersionOneAsSpelled(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "chrome")
	if err := os.MkdirAll(filepath.Join(dir, "d"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "d", "f"), []byte("xy"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "B"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("d/f", filepath.Join(dir, "l")); err != nil {
		t.Fatal(err)
	}

	field := func(b []byte) []byte {
		n := binary.BigEndian.AppendUint64(nil, uint64(len(b)))

		return append(n, b...)
	}

	entry := func(kind byte, path string, holds []byte) []byte {
		out := []byte{kind}
		out = append(out, field([]byte(path))...)

		return append(out, field(holds)...)
	}

	file := func(body string) []byte {
		sum := sha256.Sum256([]byte(body))

		return append(binary.BigEndian.AppendUint64(nil, uint64(len(body))), sum[:]...)
	}

	var spelled []byte
	spelled = append(spelled, entry('d', "", nil)...)
	spelled = append(spelled, entry('f', "B", file(""))...)
	spelled = append(spelled, entry('d', "d", nil)...)
	spelled = append(spelled, entry('f', "d/f", file("xy"))...)
	spelled = append(spelled, entry('l', "l", []byte("d/f"))...)

	want := sha256.Sum256(spelled)

	if got := digestOf(t, dir); got != hex.EncodeToString(want[:]) {
		t.Fatalf("the digest is %s, want version 1's %s", got, hex.EncodeToString(want[:]))
	}
}

// MODES, OWNERS' BITS AND TIMES ARE NOT IN IT, so taking Chrome's path leaves it as it was; what
// a name holds, its name, its kind and a link's target are.
func TestTheDigestIsOfWhatTheDirectoryHoldsAlone(t *testing.T) {
	t.Parallel()

	base := digestOf(t, digestTree(t))

	same := map[string]func(t *testing.T, dir string){
		"modes changed": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.Chmod(filepath.Join(dir, "chrome"), 0o4777); err != nil {
				t.Fatal(err)
			}

			if err := os.Chmod(filepath.Join(dir, "locales"), 0o777|os.ModeSticky); err != nil {
				t.Fatal(err)
			}
		},
		"times changed": func(t *testing.T, dir string) {
			t.Helper()

			old := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
			if err := os.Chtimes(filepath.Join(dir, "chrome"), old, old); err != nil {
				t.Fatal(err)
			}
		},
		"made in another order": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.Rename(filepath.Join(dir, "locales", "fr.pak"), filepath.Join(dir, "fr.tmp")); err != nil {
				t.Fatal(err)
			}

			if err := os.Rename(filepath.Join(dir, "fr.tmp"), filepath.Join(dir, "locales", "fr.pak")); err != nil {
				t.Fatal(err)
			}
		},
	}

	differs := map[string]func(t *testing.T, dir string){
		"a file's bytes": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.WriteFile(filepath.Join(dir, "chrome"), []byte("ELF chromf"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"a file renamed": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.Rename(filepath.Join(dir, "locales", "fr.pak"), filepath.Join(dir, "locales", "fs.pak")); err != nil {
				t.Fatal(err)
			}
		},
		"a file added": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.WriteFile(filepath.Join(dir, "lib", "libinject.so"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"an empty directory added": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.Mkdir(filepath.Join(dir, "extensions"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"a link's target": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.Remove(filepath.Join(dir, "libEGL.so")); err != nil {
				t.Fatal(err)
			}

			if err := os.Symlink("/tmp/libEGL.so", filepath.Join(dir, "libEGL.so")); err != nil {
				t.Fatal(err)
			}
		},
		"a link made a file of its target's bytes": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.Remove(filepath.Join(dir, "libEGL.so")); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(dir, "libEGL.so"), []byte("egl"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"a file moved to a directory of its name's prefix": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.Rename(filepath.Join(dir, "lib", "libEGL.so"), filepath.Join(dir, "libEGL.so.real")); err != nil {
				t.Fatal(err)
			}
		},
	}

	for name, change := range same {
		t.Run("same/"+name, func(t *testing.T) {
			t.Parallel()

			dir := digestTree(t)
			change(t, dir)

			if got := digestOf(t, dir); got != base {
				t.Fatalf("the digest moved, %s against %s", got, base)
			}
		})
	}

	for name, change := range differs {
		t.Run("differs/"+name, func(t *testing.T) {
			t.Parallel()

			dir := digestTree(t)
			change(t, dir)

			if got := digestOf(t, dir); got == base {
				t.Fatalf("the digest did not move: %s", got)
			}
		})
	}
}

// A DIRECTORY IT CANNOT DIGEST WHOLE IS AN ERROR, never a digest of part of it.
func TestTheDigestRefusesWhatItCannotTakeWhole(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		make    func(t *testing.T, dir string) string
		entries int
		bytes   int64
		want    string
	}{
		"a fifo": {make: func(t *testing.T, dir string) string {
			t.Helper()

			if err := syscall.Mkfifo(filepath.Join(dir, "lib", "pipe"), 0o644); err != nil {
				t.Fatal(err)
			}

			return dir
		}, want: "neither a file, a directory nor a link"},
		"a link on its path": {make: func(t *testing.T, dir string) string {
			t.Helper()

			link := filepath.Join(filepath.Dir(dir), "via")
			if err := os.Symlink(dir, link); err != nil {
				t.Fatal(err)
			}

			return link
		}, want: "on the path of"},
		"a relative path": {make: func(t *testing.T, _ string) string { t.Helper(); return "opt/google/chrome" },
			want: "not an absolute, clean path"},
		"more entries than its bound": {make: func(t *testing.T, dir string) string { t.Helper(); return dir }, entries: 5,
			want: "more than its bound"},
		"more bytes than its bound": {make: func(t *testing.T, dir string) string { t.Helper(); return dir }, bytes: 10,
			want: "more bytes than its bound"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			entries, bytes := maxDigested, int64(maxDigestedBytes)
			if c.entries != 0 {
				entries = c.entries
			}

			if c.bytes != 0 {
				bytes = c.bytes
			}

			sum, err := digest(c.make(t, digestTree(t)), entries, bytes)
			if err == nil || !strings.Contains(err.Error(), c.want) || sum != "" {
				t.Fatalf("got %q, %v, want a refusal containing %q", sum, err, c.want)
			}
		})
	}
}

// THE BOUNDS ARE BOUNDS, NOT A REFUSAL OF ANY DIRECTORY: one at its bound is digested.
func TestTheDigestTakesADirectoryAtItsBounds(t *testing.T) {
	t.Parallel()

	dir := digestTree(t)

	// Ten names below it, and 10+2+2+3+4 bytes in its files.
	if _, err := digest(dir, 10, 21); err != nil {
		t.Fatalf("a directory at its bounds was refused: %v", err)
	}

	if _, err := digest(dir, 9, 21); err == nil {
		t.Fatal("a directory one name past its bound was digested")
	}

	if _, err := digest(dir, 10, 20); err == nil {
		t.Fatal("a directory one byte past its bound was digested")
	}
}
