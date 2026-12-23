package state

import (
	"bytes"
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

	path := filepath.Join(t.TempDir(), "ledger")

	var fs unix.Statfs_t
	if err := unix.Statfs(filepath.Dir(path), &fs); err != nil {
		t.Fatal(err)
	}
	if fs.Type == unix.TMPFS_MAGIC {
		t.Skip("a tmpfs has nowhere else to keep a file")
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
	if held := inMemory(t, path); held == 0 {
		t.Fatal("a file just written is not in memory, so this proves nothing")
	}

	if err := dropCached(path); err != nil {
		t.Fatal(err)
	}
	if held := inMemory(t, path); held != 0 {
		t.Errorf("%d pages are still in memory", held)
	}

	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, body) {
		t.Errorf("the file did not read back as it was written (%v)", err)
	}
}
