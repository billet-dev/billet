package homeempty

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// openRoot opens dir as Empty's caller does.
func openRoot(t *testing.T, dir string) int {
	t.Helper()

	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = unix.Close(fd) })

	return fd
}

// write makes the file path, and its directories, holding body.
func write(t *testing.T, path, body string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// AN OWNER'S HOME IS EMPTIED WHOLE AND ITS ROOT KEPT (#1465): nested directories, ones its owner
// had made unreadable or unwritable, and a link, removed as itself, its target outside the home
// untouched; every entry counted, and the root read back holding nothing.
func TestAHomeIsEmptiedWhole(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	outside := filepath.Join(t.TempDir(), "keep")
	write(t, outside, "not the home's")

	write(t, filepath.Join(home, ".claude", "credentials.json"), "{}")
	write(t, filepath.Join(home, ".config", "gh", "hosts.yml"), "x")
	write(t, filepath.Join(home, "locked", "inner", "f"), "x")
	write(t, filepath.Join(home, "sealed", "f"), "x")

	if err := os.Symlink(outside, filepath.Join(home, "link")); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(filepath.Join(home, "locked", "inner"), 0o000); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(filepath.Join(home, "sealed"), 0o500); err != nil {
		t.Fatal(err)
	}

	res, err := Empty(t.Context(), openRoot(t, home))
	if err != nil || res.Outcome != Emptied {
		t.Fatalf("Empty = %+v, %v, want emptied", res, err)
	}

	// .claude, its file, .config, gh, hosts.yml, locked, inner, f, sealed, f, link.
	if res.Removed != 11 {
		t.Errorf("removed %d entries, want 11", res.Removed)
	}

	if left, err := os.ReadDir(home); err != nil || len(left) != 0 {
		t.Errorf("the home holds %v (%v), want nothing", left, err)
	}

	if body, err := os.ReadFile(outside); err != nil || string(body) != "not the home's" {
		t.Errorf("a link's target outside the home read %q, %v, want it untouched", body, err)
	}
}

// AN EMPTYING WHOSE BOUND RAN OUT IS PARTIAL, AND ASKED AGAIN IT GOES ON (#1465): what it removed
// is gone, the rest is left, and a second run empties it.
func TestAnEmptyingWhoseBoundRanOutGoesOn(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	for _, n := range []string{"a", "b", "c"} {
		write(t, filepath.Join(home, n, "f"), "x")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	res, err := Empty(ctx, openRoot(t, home))
	if err != nil || res.Outcome != Partial || res.Removed != 0 {
		t.Fatalf("an ended bound: Empty = %+v, %v, want partial with nothing removed", res, err)
	}

	res, err = Empty(t.Context(), openRoot(t, home))
	if err != nil || res.Outcome != Emptied || res.Removed != 6 {
		t.Fatalf("asked again: Empty = %+v, %v, want emptied, 6 removed", res, err)
	}

	// AND AN EMPTY HOME IS EMPTIED, removing nothing.
	res, err = Empty(t.Context(), openRoot(t, home))
	if err != nil || res != (Result{Outcome: Emptied}) {
		t.Errorf("an empty home: Empty = %+v, %v, want emptied, nothing removed", res, err)
	}
}

// A ROOT THAT IS NOT A DIRECTORY IS NO HOME (#1465): refused, nothing removed.
func TestARootThatIsNoDirectoryIsRefused(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "file")
	write(t, path, "x")

	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)

	if res, err := Empty(t.Context(), fd); err == nil {
		t.Errorf("a file as a home's root: Empty = %+v, want refused", res)
	}
}
