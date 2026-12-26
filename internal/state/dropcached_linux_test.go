package state

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// inMemory is how many of path's pages this host holds in memory.
func inMemory(t *testing.T, path string) int {
	t.Helper()

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	mapped, err := unix.Mmap(int(f.Fd()), 0, int(st.Size()), unix.PROT_READ, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := unix.Munmap(mapped); err != nil {
			t.Error(err)
		}
	}()

	pages := make([]byte, (len(mapped)+os.Getpagesize()-1)/os.Getpagesize())
	if _, _, errno := unix.Syscall(unix.SYS_MINCORE, uintptr(unsafe.Pointer(&mapped[0])), uintptr(len(mapped)),
		uintptr(unsafe.Pointer(&pages[0]))); errno != 0 {
		t.Fatal(errno)
	}

	held := 0
	for _, p := range pages {
		held += int(p & 1)
	}

	return held
}

// THE KERNEL REALLY LETS IT GO, whole, and what the file holds is untouched.
func TestADroppedFileLeavesMemory(t *testing.T) {
	t.Parallel()

	// NOT t.TempDir, which CI puts in memory.
	file, err := os.CreateTemp("/var/tmp", "billet-drop-")
	if err != nil {
		t.Fatal(err)
	}
	path := file.Name()
	t.Cleanup(func() {
		if err := errors.Join(file.Close(), os.Remove(path)); err != nil {
			t.Error(err)
		}
	})

	var fs unix.Statfs_t
	if err := unix.Statfs(filepath.Dir(path), &fs); err != nil {
		t.Fatal(err)
	}
	if fs.Type == unix.TMPFS_MAGIC {
		if os.Getenv("CI") != "" {
			t.Fatal("/var/tmp is a tmpfs, so CI proves nothing here")
		}
		t.Skip("/var/tmp is a tmpfs, which has nowhere else to keep a file")
	}

	body := make([]byte, 8<<20)
	for i := range body {
		body[i] = byte(i >> 12)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fsyncFile(path); err != nil {
		t.Fatal(err)
	}
	before := inMemory(t, path)
	if before == 0 {
		t.Fatal("a file just written is not in memory, so this proves nothing")
	}

	if err := dropCached(path); err != nil {
		t.Fatal(err)
	}
	// ADVICE, so a page the kernel is using at that moment may stay.
	if held := inMemory(t, path); held > before/100 {
		t.Errorf("%d pages of %d are still in memory", held, before)
	}

	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, body) {
		t.Errorf("the file did not read back as it was written (%v)", err)
	}
}

// A FIFO PUT AT THE LEDGER'S PATH IS REFUSED, not waited on: this returns or hangs.
func TestAFIFOIsNotDropped(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "ledger")
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := dropCached(path); err == nil {
		t.Error("a FIFO was opened to be dropped")
	}
}
