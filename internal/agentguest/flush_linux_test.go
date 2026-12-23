package agentguest

import (
	"errors"
	"path/filepath"
	"testing"
)

// A TARGET THAT HOLDS NO CEPHFS HOME IS NONE TO FLUSH: a plain directory, whose own filesystem
// is the guest's root disk and is never flushed for it, and no directory at all.
func TestOnlyACephFSHomeIsFlushed(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	for name, target := range map[string]string{
		"a plain directory":   dir,
		"no directory":        filepath.Join(dir, "none"),
		"no directory above":  filepath.Join(dir, "none", "home"),
		"another file system": "/proc",
	} {
		if err := FlushHome(target); !errors.Is(err, ErrNoHome) {
			t.Errorf("a flush of %s = %v, want ErrNoHome", name, err)
		}
	}
}
