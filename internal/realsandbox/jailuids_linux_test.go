//go:build linux

package realsandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/jailuid"
)

// A SANDBOX NEVER TAKES A UID A DEPLOYMENT ON ITS HOST HOLDS (#1336): its chroot base is its own,
// so a drawn block intersecting any registered range, whatever base registered it, moves to the
// next free one (wrapping to the lowest), and a block an operator pinned is refused rather than
// moved; a registry not there holds none, and one it cannot read refuses rather than reading as
// empty.
func TestASandboxNeverTakesARegisteredRange(t *testing.T) {
	t.Parallel()

	const deployment = "0123456789abcdef0123456789abcdef"

	registered := func(t *testing.T, r jailuid.Range) jailuid.Registry {
		t.Helper()

		reg := jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}

		base, err := jailuid.BaseOf(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}

		if err := reg.Register(deployment, r, base, func(jailuid.Range) (bool, error) { return false, nil }); err != nil {
			t.Fatal(err)
		}

		return reg
	}

	first := DefaultJailUIDMin
	second := DefaultJailUIDMin + DefaultJailUIDCount
	last := DefaultJailUIDMin + ((config.MaxJailUID+1-DefaultJailUIDMin)/DefaultJailUIDCount-1)*DefaultJailUIDCount

	t.Run("no registry", func(t *testing.T) {
		t.Parallel()

		reg := jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}

		if got, err := sandboxJailUIDs(reg, second, false); err != nil || got != second {
			t.Fatalf("sandboxJailUIDs = %d, %v, want the drawn %d", got, err, second)
		}
	})

	t.Run("the drawn block taken", func(t *testing.T) {
		t.Parallel()

		reg := registered(t, jailuid.Range{Min: first + 10, Count: 4})

		if got, err := sandboxJailUIDs(reg, first, false); err != nil || got != second {
			t.Fatalf("sandboxJailUIDs = %d, %v, want the next free block %d", got, err, second)
		}
	})

	t.Run("the last block taken", func(t *testing.T) {
		t.Parallel()

		reg := registered(t, jailuid.Range{Min: last, Count: 1})

		if got, err := sandboxJailUIDs(reg, last, false); err != nil || got != first {
			t.Fatalf("sandboxJailUIDs = %d, %v, want the lowest free block %d", got, err, first)
		}
	})

	t.Run("a pinned block taken", func(t *testing.T) {
		t.Parallel()

		reg := registered(t, jailuid.Range{Min: first + 10, Count: 4})

		if _, err := sandboxJailUIDs(reg, first, true); err == nil || !strings.Contains(err.Error(), deployment) {
			t.Fatalf("a pinned block intersecting %s's range = %v, want refused naming it", deployment, err)
		}

		if got, err := sandboxJailUIDs(reg, second, true); err != nil || got != second {
			t.Fatalf("a pinned free block = %d, %v, want it kept", got, err)
		}
	})

	t.Run("an unreadable registry", func(t *testing.T) {
		t.Parallel()

		reg := jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}
		if err := os.Mkdir(reg.Dir, 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(reg.Dir, "stray"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := sandboxJailUIDs(reg, second, false); err == nil {
			t.Fatal("a registry it could not read was taken as holding nothing")
		}
	})
}
