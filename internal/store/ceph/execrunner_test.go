package ceph

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// AN RBD THAT NEVER STARTED SAYS SO, AND ONE THAT RAN AND FAILED DOES NOT (#1443): a binary that is
// not there never starts, and nothing it would have sent reached a cluster; one that started and
// exited with a status is a command that ran.
func TestAnRBDThatNeverStartedSaysSo(t *testing.T) {
	t.Parallel()

	if _, err := execRunner(t.Context(), filepath.Join(t.TempDir(), "no-rbd-here"), []string{"ls"}); !errors.Is(err, ErrNotStarted) {
		t.Errorf("a binary that is not there = %v, want ErrNotStarted", err)
	}

	failing := filepath.Join(t.TempDir(), "rbd")
	if err := os.WriteFile(failing, []byte("#!/bin/sh\necho 'rbd: no' >&2\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := execRunner(t.Context(), failing, []string{"ls"}); err == nil || errors.Is(err, ErrNotStarted) {
		t.Errorf("an rbd that ran and failed = %v, want a failure that is not ErrNotStarted", err)
	}
}
