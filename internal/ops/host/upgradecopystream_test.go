package host

import (
	"bytes"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// streamedSource is what the copy is handed: larger than the bound the test sets on what
// the copy may allocate, so a copy that holds its source is told apart by many times over.
const (
	streamedSource = 64 << 20
	streamedBound  = 8 << 20
)

// A ROLLBACK'S LEDGER COPY IS STREAMED, NEVER HELD (#1595): a reference controller's ledger
// is 1,169,920,000 bytes on a host of 2 GiB, and the copy runs while the services are
// stopped. The real copy of a 64 MiB source allocates less than 8 MiB in all, and what it
// publishes is the source byte for byte. NOT PARALLEL: what the process allocated is read
// around the copy alone, and a parallel test's allocations would be counted with it.
func TestTheTransactionsCopyStreamsItsSource(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "billet.db")
	to := filepath.Join(dir, "restored", "billet.db")

	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		t.Fatal(err)
	}

	want := writeStreamedSource(t, from)

	owner, err := os.Stat(from)
	if err != nil {
		t.Fatal(err)
	}

	runtime.GC()

	var before, after runtime.MemStats

	runtime.ReadMemStats(&before)

	if err := copyFileOwnedBy(from, to, owner); err != nil {
		t.Fatalf("copyFileOwnedBy: %v", err)
	}

	runtime.ReadMemStats(&after)

	if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= streamedBound {
		t.Fatalf("copying a %d-byte source allocated %d bytes, want under %d: the copy holds its source",
			streamedSource, allocated, streamedBound)
	}

	if got := streamedDigestOf(t, to); !bytes.Equal(got, want) {
		t.Fatal("the published copy is not the source byte for byte")
	}

	info, err := os.Stat(to)
	if err != nil || info.Size() != streamedSource || info.Mode().Perm() != 0o600 {
		t.Fatalf("the copy was not published whole at 0600 (err %v, info %v)", err, info)
	}
}

// writeStreamedSource writes streamedSource bytes a megabyte at a time, each megabyte
// different, so a copy that dropped or repeated one is caught, and returns their digest.
func writeStreamedSource(t *testing.T, path string) []byte {
	t.Helper()

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	h := sha256.New()
	chunk := make([]byte, 1<<20)

	for i := range streamedSource / len(chunk) {
		for j := range chunk {
			chunk[j] = byte(i*31 + j*7)
		}

		if _, err := io.MultiWriter(f, h).Write(chunk); err != nil {
			t.Fatal(err)
		}
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	return h.Sum(nil)
}

// streamedDigestOf streams a file into its SHA-256.
func streamedDigestOf(t *testing.T, path string) []byte {
	t.Helper()

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}

	return h.Sum(nil)
}

// A UNIT MASKED BY A LINK TO /dev/null IS COPIED AS os.ReadFile COPIED IT (#1595): the
// preserved paths include the units under /etc/systemd/system, where a mask is such a
// link, and a copy that refused a device would leave a masked host unable to upgrade.
func TestTheTransactionsCopyTakesAMaskedUnit(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "billet-node.service")
	to := filepath.Join(dir, "preserved", "billet-node.service")

	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(os.DevNull, from); err != nil {
		t.Fatal(err)
	}

	if err := copyFile(from, to); err != nil {
		t.Fatalf("copying a masked unit: %v", err)
	}

	info, err := os.Stat(to)
	if err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
		t.Fatalf("the masked unit's copy is not an empty file (err %v, info %v)", err, info)
	}
}

// A COPY THAT FAILED LEAVES NO STAGING FILE BEHIND (#1595): a ledger's copy that ran out of
// space would otherwise hold its partial bytes in the identity directory. A destination
// whose rename must fail (a directory in its place) stands in for any failure after the
// staging file is made.
func TestAFailedTransactionCopyLeavesNoStagingFile(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "billet.db")
	to := filepath.Join(dir, "restored", "billet.db")

	if err := os.MkdirAll(filepath.Join(to, "occupied"), 0o700); err != nil {
		t.Fatal(err)
	}

	f, err := os.OpenFile(from, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.WriteString("ledger"); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if err := copyFile(from, to); err == nil {
		t.Fatal("a copy onto a non-empty directory's name was published")
	}

	if _, err := os.Lstat(to + ".billet-upgrade"); !os.IsNotExist(err) {
		t.Fatalf("the failed copy left its staging file (lstat: %v)", err)
	}
}
