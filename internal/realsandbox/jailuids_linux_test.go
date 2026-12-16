//go:build linux

package realsandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/jailuid"
)

// A SANDBOX NEVER TAKES A UID A DEPLOYMENT ON ITS HOST HOLDS (#1336): its chroot base is its own,
// so any registered range intersecting its block is refused, whatever base registered it; a
// registry not there holds none, and one it cannot read refuses rather than reading as empty.
func TestASandboxRefusesARegisteredRange(t *testing.T) {
	t.Parallel()

	reg := jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}
	block := jailuid.Range{Min: DefaultJailUIDMin, Count: DefaultJailUIDCount}

	if err := refuseRegisteredUIDs(reg, block); err != nil {
		t.Fatalf("no registry: %v", err)
	}

	base, err := jailuid.BaseOf(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	const deployment = "0123456789abcdef0123456789abcdef"

	if err := reg.Register(deployment, jailuid.Range{Min: DefaultJailUIDMin + 10, Count: 4}, base,
		func(jailuid.Range) (bool, error) { return false, nil }); err != nil {
		t.Fatal(err)
	}

	if err := refuseRegisteredUIDs(reg, block); err == nil || !strings.Contains(err.Error(), deployment) {
		t.Fatalf("a block intersecting %s's range = %v, want refused naming it", deployment, err)
	}

	next := jailuid.Range{Min: DefaultJailUIDMin + DefaultJailUIDCount, Count: DefaultJailUIDCount}
	if err := refuseRegisteredUIDs(reg, next); err != nil {
		t.Fatalf("a block beside it: %v", err)
	}

	// A FILE THE REGISTRY DID NOT WRITE: could-not-tell, which refuses.
	if err := os.WriteFile(filepath.Join(reg.Dir, "stray"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := refuseRegisteredUIDs(reg, next); err == nil {
		t.Fatal("a registry it could not read was taken as holding nothing")
	}
}
