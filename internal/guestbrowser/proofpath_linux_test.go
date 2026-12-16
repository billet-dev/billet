//go:build linux

package guestbrowser

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// A PROOF PATH BROKEN ABOVE ITS DIRECTORY IS NO PROOF, NEVER A FAILED READ (#1139): a name above the
// proof's directory that is a file, or a link (one in a loop among them), is a directory the engine
// does not trust, judged on the way down before anything below it is looked up; a fork showing such a
// path is not unique (ErrNotUnique, which its node ends at once), and a path to Chrome taken that way
// is not taken, rather than a read that failed (ErrInternal), which its node asks again until its
// bound. A name that is not there is still not there.
func TestAProofPathBrokenAboveItsDirectoryIsNoProof(t *testing.T) {
	t.Parallel()

	me := uint32(os.Getuid())

	for name, c := range map[string]struct {
		make  func(t *testing.T, base string) string
		trust error
	}{
		"a file above it": {make: func(t *testing.T, base string) string {
			t.Helper()

			file := filepath.Join(base, "file")
			if err := os.WriteFile(file, nil, 0o600); err != nil {
				t.Fatal(err)
			}

			return filepath.Join(file, "state", "proof")
		}, trust: errUntrustedDir},
		"a link loop above it": {make: func(t *testing.T, base string) string {
			t.Helper()

			loop := filepath.Join(base, "loop")
			if err := os.Symlink(loop, loop); err != nil {
				t.Fatal(err)
			}

			return filepath.Join(loop, "state", "proof")
		}, trust: errUntrustedDir},
		"a name not there above it": {make: func(t *testing.T, base string) string {
			t.Helper()

			return filepath.Join(base, "missing", "state", "proof")
		}, trust: fs.ErrNotExist},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			base := t.TempDir()
			if err := os.Chmod(base, 0o711); err != nil {
				t.Fatal(err)
			}

			proof := c.make(t, base)

			if err := trusted(filepath.Dir(proof), me); !errors.Is(err, c.trust) {
				t.Errorf("trusted answered %v, want %v", err, c.trust)
			}

			if err := proveUnique(proof, me); !errors.Is(err, ErrNotUnique) {
				t.Errorf("proveUnique answered %v, want the fork not unique", err)
			}

			if taken, err := pathTaken(proof, me, "/opt/google/chrome/chrome"); err != nil || taken {
				t.Errorf("pathTaken answered %v, %v, want not taken and no error", taken, err)
			}
		})
	}
}
