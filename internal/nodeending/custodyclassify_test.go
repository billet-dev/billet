package nodeending

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/billet-dev/billet/internal/regularfile"
)

// recordFirst records a first process's custody secret in dir, answering the file's bytes after it
// (nil where the path holds no file) and the error.
func recordFirst(t *testing.T, dir string) ([]byte, error) {
	t.Helper()

	h, err := Begin(dir, nodeEntry("inv-1", 41), clock(epoch))
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}

	secret, err := NewCustodySecret()
	if err != nil {
		t.Fatalf("NewCustodySecret: %v", err)
	}

	_, err = h.Custody(secret, 8)

	after, rerr := os.ReadFile(filepath.Join(dir, CustodyFileName))
	if rerr != nil {
		after = nil
	}

	return after, err
}

// A CUSTODY FILE PROVED UNUSABLE IS REPLACED, AND ONE NOT PROVED SO IS KEPT (#2332): a link (its
// target untouched), a FIFO and a file past the bound are replaced; a directory, which no rename
// replaces, and a schema newer than this build's are errors that write nothing.
func TestACustodyFileIsReplacedOnlyOnProofItIsUnusable(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		plant    func(t *testing.T, path string)
		replaced bool
	}{
		{name: "a symlink", replaced: true, plant: func(t *testing.T, path string) {
			t.Helper()

			target := filepath.Join(t.TempDir(), "target")
			if err := os.WriteFile(target, []byte("the target"), 0o600); err != nil {
				t.Fatal(err)
			}

			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() {
				if got, err := os.ReadFile(target); err != nil || string(got) != "the target" {
					t.Errorf("the link's target reads %q (%v) after the replacement", got, err)
				}
			})
		}},
		{name: "a FIFO", replaced: true, plant: func(t *testing.T, path string) {
			t.Helper()

			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "past the bound", replaced: true, plant: func(t *testing.T, path string) {
			t.Helper()

			if err := os.WriteFile(path, bytes.Repeat([]byte(" "), maxBytes+1), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a directory", plant: func(t *testing.T, path string) {
			t.Helper()

			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a newer schema", plant: func(t *testing.T, path string) {
			t.Helper()

			if err := os.WriteFile(path, []byte(`{"schema":2,"entries":[]}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, CustodyFileName)
		tc.plant(t, path)

		// READ ONLY WHERE IT MUST BE KEPT, a regular file or a directory: reading a FIFO waits for a
		// writer that never comes.
		var before []byte
		if !tc.replaced {
			before, _ = os.ReadFile(path) //nolint:errcheck // a directory reads nothing, and nothing after
		}

		after, err := recordFirst(t, dir)

		if tc.replaced {
			if !errors.Is(err, ErrCustodyReplaced) {
				t.Errorf("%s: answered %v, want ErrCustodyReplaced", tc.name, err)
			}

			if info, lerr := os.Lstat(path); lerr != nil || !info.Mode().IsRegular() || len(after) == 0 {
				t.Errorf("%s: the path is %v (%v) after the replacement, want a custody file", tc.name, info, lerr)
			}

			continue
		}

		if err == nil || errors.Is(err, ErrCustodyReplaced) {
			t.Errorf("%s: answered %v, want an error that replaced nothing", tc.name, err)
		}

		if !bytes.Equal(before, after) {
			t.Errorf("%s: the path changed", tc.name)
		}
	}
}

// A CUSTODY FILE THAT COULD NOT BE READ IS KEPT (#2332): a good file whose open failed as a
// transient error does is an error, and its bytes are unchanged, since could-not-tell never
// replaces what may be good.
func TestACustodyFileThatCouldNotBeReadIsKept(t *testing.T) {
	dir := t.TempDir()

	if _, err := recordFirst(t, dir); err != nil {
		t.Fatalf("the first record: %v", err)
	}

	path := filepath.Join(dir, CustodyFileName)

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	openCustody = func(string, regularfile.Options) (*os.File, os.FileInfo, error) {
		return nil, nil, syscall.EIO
	}
	t.Cleanup(func() { openCustody = regularfile.Open })

	h, err := Begin(dir, nodeEntry("inv-2", 42), clock(epoch))
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}

	secret, err := NewCustodySecret()
	if err != nil {
		t.Fatalf("NewCustodySecret: %v", err)
	}

	if _, err := h.Custody(secret, 8); err == nil || errors.Is(err, ErrCustodyReplaced) ||
		!strings.Contains(err.Error(), syscall.EIO.Error()) {
		t.Fatalf("a read that failed answered %v, want its error and no replacement", err)
	}

	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("a read that failed changed the custody file (%v)", err)
	}
}
