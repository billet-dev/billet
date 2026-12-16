package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/jailuid"
)

const initOtherDeployment = "fedcba9876543210fedcba9876543210"

func neverHeldByInit(jailuid.Range) (bool, error) { return false, nil }

// INIT WRITES THE RANGE IT CHOSE INTO A CONFIG THAT LOADS (#1336): on a host where the default's
// range is another deployment's under another chroot base, the generated node.firecracker carries
// the next free jail_uid_min, which the configuration accepts. Not parallel: it steers the
// registry every init reads.
func TestInitWritesTheJailUIDRangeItChose(t *testing.T) {
	reg := jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}
	was := initJailUIDs
	initJailUIDs = func() jailuid.Registry { return reg }

	t.Cleanup(func() { initJailUIDs = was })

	other, err := jailuid.BaseOf(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if err := reg.Register(initOtherDeployment, jailuid.Range{Min: config.DefaultJailUIDMin,
		Count: config.DefaultJailUIDCount}, other, neverHeldByInit); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "billet.yaml")

	if err := Init(t.Context(), processEnv(), []string{
		"--config", path, "--org", "acme", "--provider", "firecracker",
	}); err != nil {
		t.Fatalf("init: %v", err)
	}

	cfg := loadWrittenConfig(t, path)

	want := config.DefaultJailUIDMin + config.DefaultJailUIDCount
	if cfg.Node == nil || cfg.Node.Firecracker == nil || cfg.Node.Firecracker.JailUIDMin != want {
		t.Fatalf("the generated node.firecracker is %+v, want jail_uid_min %d", cfg.Node, want)
	}
}

// `billet init` GIVES A NEW FIRECRACKER NODE A JAIL-UID RANGE NO OTHER DEPLOYMENT ON ITS HOST
// HOLDS UNDER ANOTHER CHROOT BASE (#1336): none written where the default's is free, or shared
// on the same base; the lowest free block where it is not, a base not yet made sharing nothing;
// and a refusal where the registry cannot be read or no block is left.
func TestInitChoosesAJailUIDRangeNoOtherDeploymentHolds(t *testing.T) {
	t.Parallel()

	defaultRange := jailuid.Range{Min: config.DefaultJailUIDMin, Count: config.DefaultJailUIDCount}

	register := func(t *testing.T, reg jailuid.Registry, r jailuid.Range, base string) {
		t.Helper()

		b, err := jailuid.BaseOf(base)
		if err != nil {
			t.Fatal(err)
		}

		if err := reg.Register(initOtherDeployment, r, b, neverHeldByInit); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("no registry", func(t *testing.T) {
		t.Parallel()

		reg := jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}

		if got, err := chooseJailUIDMin(reg, t.TempDir()); err != nil || got != 0 {
			t.Fatalf("chooseJailUIDMin = %d, %v, want none written", got, err)
		}
	})

	t.Run("the default held on another base", func(t *testing.T) {
		t.Parallel()

		reg := jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}
		register(t, reg, defaultRange, t.TempDir())

		want := config.DefaultJailUIDMin + config.DefaultJailUIDCount
		if got, err := chooseJailUIDMin(reg, t.TempDir()); err != nil || got != want {
			t.Fatalf("chooseJailUIDMin = %d, %v, want %d", got, err, want)
		}
	})

	t.Run("the default free beside another's", func(t *testing.T) {
		t.Parallel()

		reg := jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}
		register(t, reg, jailuid.Range{Min: config.DefaultJailUIDMin + config.DefaultJailUIDCount, Count: 64}, t.TempDir())

		if got, err := chooseJailUIDMin(reg, t.TempDir()); err != nil || got != 0 {
			t.Fatalf("chooseJailUIDMin = %d, %v, want none written: the default is free", got, err)
		}
	})

	t.Run("the default held on the same base", func(t *testing.T) {
		t.Parallel()

		reg := jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}
		shared := t.TempDir()
		register(t, reg, defaultRange, shared)

		if got, err := chooseJailUIDMin(reg, shared); err != nil || got != 0 {
			t.Fatalf("chooseJailUIDMin = %d, %v, want none written: the claims are shared", got, err)
		}
	})

	t.Run("its base not made yet", func(t *testing.T) {
		t.Parallel()

		reg := jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}
		register(t, reg, jailuid.Range{Min: config.DefaultJailUIDMin + 5, Count: 1}, t.TempDir())

		want := config.DefaultJailUIDMin + config.DefaultJailUIDCount
		if got, err := chooseJailUIDMin(reg, filepath.Join(t.TempDir(), "jailer")); err != nil || got != want {
			t.Fatalf("chooseJailUIDMin = %d, %v, want %d", got, err, want)
		}
	})

	t.Run("no block left", func(t *testing.T) {
		t.Parallel()

		reg := jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}
		register(t, reg, jailuid.Range{Min: config.DefaultJailUIDMin,
			Count: config.MaxJailUID - config.DefaultJailUIDMin + 1}, t.TempDir())

		if _, err := chooseJailUIDMin(reg, t.TempDir()); err == nil || !strings.Contains(err.Error(), "is free") {
			t.Fatalf("chooseJailUIDMin on a full host = %v, want refused", err)
		}
	})

	t.Run("a registry it cannot read", func(t *testing.T) {
		t.Parallel()

		reg := jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}
		if err := os.Mkdir(reg.Dir, 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(reg.Dir, "stray"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := chooseJailUIDMin(reg, t.TempDir()); err == nil {
			t.Fatal("chooseJailUIDMin read an unreadable registry as holding nothing")
		}
	})
}
