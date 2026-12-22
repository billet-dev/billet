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

		if err := forkSafeWriteFile(full, []byte(body), 0o644); err != nil {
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
// so its encoding never moves under either. Each file and link is its kind, its path's length and
// its path, and the length and bytes of what it holds, in a depth-first walk that takes each
// directory's names in byte order: d's file comes before d.x, which a sort of whole paths would
// put first ('.' is below '/'), as Chrome's resources directory and resources.pak are. An empty
// directory is in it as nothing. The value is pinned as well, computed apart from billet.
func TestTheDigestIsVersionOneAsSpelled(t *testing.T) {
	t.Parallel()

	const pinned = "dcdf37c398391609ed8be974357ed939cad9c197beb63888bb14dd1500926d99"

	dir := filepath.Join(t.TempDir(), "chrome")
	for _, sub := range []string{"d", "e"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	for name, body := range map[string]string{"d/f": "xy", "B": "", "d.x": "z"} {
		if err := forkSafeWriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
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
	spelled = append(spelled, entry('f', "B", file(""))...)
	spelled = append(spelled, entry('f', "d/f", file("xy"))...)
	spelled = append(spelled, entry('f', "d.x", file("z"))...)
	spelled = append(spelled, entry('l', "l", []byte("d/f"))...)

	want := sha256.Sum256(spelled)
	if hex.EncodeToString(want[:]) != pinned {
		t.Fatalf("the spelling is %s, not the pinned %s", hex.EncodeToString(want[:]), pinned)
	}

	if got := digestOf(t, dir); got != pinned {
		t.Fatalf("the digest is %s, want version 1's %s", got, pinned)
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
		"an empty directory added, as Chrome run as root adds one": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.Mkdir(filepath.Join(dir, "extensions"), 0o755); err != nil {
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

			if err := forkSafeWriteFile(filepath.Join(dir, "chrome"), []byte("ELF chromf"), 0o644); err != nil {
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

			if err := forkSafeWriteFile(filepath.Join(dir, "lib", "libinject.so"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"a file added in a new directory": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.Mkdir(filepath.Join(dir, "extensions"), 0o755); err != nil {
				t.Fatal(err)
			}

			if err := forkSafeWriteFile(filepath.Join(dir, "extensions", "x.json"), []byte("{}"), 0o644); err != nil {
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
		"a directory made a link to where it was": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.RemoveAll(filepath.Join(dir, "locales")); err != nil {
				t.Fatal(err)
			}

			if err := os.Symlink("/tmp", filepath.Join(dir, "locales")); err != nil {
				t.Fatal(err)
			}
		},
		"an empty directory made a link": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.Remove(filepath.Join(dir, "MEIPreload", "a", "b.txt")); err != nil {
				t.Fatal(err)
			}

			if err := os.Remove(filepath.Join(dir, "MEIPreload", "a")); err != nil {
				t.Fatal(err)
			}

			if err := os.Symlink("/etc", filepath.Join(dir, "MEIPreload", "a")); err != nil {
				t.Fatal(err)
			}
		},
		"a link made a file of its target's bytes": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.Remove(filepath.Join(dir, "libEGL.so")); err != nil {
				t.Fatal(err)
			}

			if err := forkSafeWriteFile(filepath.Join(dir, "libEGL.so"), []byte("egl"), 0o644); err != nil {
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

// SIXTY-FOUR DIRECTORIES DEEP IS TAKEN, AND ONE MORE IS NOT: past its bound it is an error, never
// a digest of what it reached.
func TestTheDigestTakesSixtyFourDirectoriesDeepAndNoMore(t *testing.T) {
	t.Parallel()

	for levels, ok := range map[int]bool{maxDigestDepth - 1: true, maxDigestDepth: false} {
		dir := filepath.Join(t.TempDir(), "chrome")

		deepest := filepath.Join(append([]string{dir}, strings.Split(strings.Repeat("d/", levels), "/")...)...)
		if err := os.MkdirAll(deepest, 0o755); err != nil {
			t.Fatal(err)
		}

		if err := forkSafeWriteFile(filepath.Join(deepest, "f"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}

		sum, err := Digest(dir)
		if ok != (err == nil) || (err != nil && (sum != "" || !strings.Contains(err.Error(), "deeper than its bound"))) {
			t.Errorf("%d directories deep answered %q, %v, want taken %v", levels, sum, err, ok)
		}
	}
}

// A FILE ANOTHER HOLDS OPEN FOR WRITING IS REFUSED, never digested past (#1109): it could change after
// the digest, whatever its path's modes say; closed, it is digested.
func TestTheDigestRefusesAFileOpenForWriting(t *testing.T) {
	t.Parallel()

	dir := digestTree(t)

	sum, err := digestWhileWritten(t, dir, filepath.Join(dir, "locales", "fr.pak"))
	if err == nil || sum != "" || !strings.Contains(err.Error(), "open for writing") {
		t.Errorf("a directory with a file open for writing answered %q, %v, want it refused", sum, err)
	}

	if _, err := Digest(dir); err != nil {
		t.Errorf("once the writer closed, the directory answered %v, want it digested", err)
	}
}

// digestWhileWritten is dir's digest while path is open for writing, the writer gone when it returns.
//
// UNDER syscall.ForkLock, as forkSafeWriteFile is: a child another parallel test forked meanwhile would
// hold the writer's descriptor after its close, and the next digest would rightly refuse it (#2484).
func digestWhileWritten(t *testing.T, dir, path string) (string, error) {
	t.Helper()

	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}

	sum, err := Digest(dir)

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	return sum, err
}
