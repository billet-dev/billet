package app

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/jailuid"
	"github.com/billet-dev/billet/internal/state"
)

const otherDeployment = "fedcba9876543210fedcba9876543210"

// firecrackerNodeConfig is openNodeConfig for a Firecracker node with the jail-uid range
// [minUID, minUID+1024), whose provider is never reached by these tests' refusals.
func firecrackerNodeConfig(t *testing.T, minUID int) *config.Config {
	t.Helper()

	cfg := openNodeConfig(t, t.TempDir(), t.TempDir())
	cfg.Node.Provider = config.ProviderFirecracker
	cfg.Node.Firecracker = &config.FirecrackerConfig{ChrootBase: t.TempDir(), JailUIDMin: minUID, JailUIDCount: 1024}

	return cfg
}

func jailRegistry(t *testing.T) jailuid.Registry {
	t.Helper()

	return jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}
}

// A FIRECRACKER NODE WHOSE JAIL UIDS ANOTHER DEPLOYMENT HOLDS DOES NOT START (#1336), and is
// refused before its provider is built, so no microVM of it ever runs as a uid another
// deployment's may: the refusal is the registry's, which names the other deployment, never
// anything the provider would have said.
func TestAFirecrackerNodeWhoseJailUIDsAnotherDeploymentHoldsDoesNotStart(t *testing.T) {
	t.Parallel()

	reg := jailRegistry(t)

	if err := reg.Register(otherDeployment, jailuid.Range{Min: 900512, Count: 64}, func(jailuid.Range) (bool, error) {
		return false, nil
	}); err != nil {
		t.Fatal(err)
	}

	_, err := OpenNode(t.Context(), firecrackerNodeConfig(t, 900000), NodeOptions{JailUIDs: reg})

	var overlap *jailuid.OverlapError
	if !errors.As(err, &overlap) || overlap.Other != otherDeployment {
		t.Fatalf("OpenNode beside an intersecting range = %v, want the registry's refusal naming %s", err, otherDeployment)
	}
}

// A FIRECRACKER NODE WITH A RANGE OF ITS OWN REGISTERS IT before its provider, under its own
// deployment's name; a probe beside it, and a node of another backend, register nothing.
func TestAFirecrackerNodeRegistersItsJailUIDs(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		cfg        func(t *testing.T) *config.Config
		probe      bool
		registered bool
	}{
		"a firecracker node": {cfg: func(t *testing.T) *config.Config { return firecrackerNodeConfig(t, 900000) },
			registered: true},
		"its probe": {cfg: func(t *testing.T) *config.Config { return firecrackerNodeConfig(t, 900000) }, probe: true},
		"another backend's node": {cfg: func(t *testing.T) *config.Config {
			return openNodeConfig(t, t.TempDir(), t.TempDir())
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			reg := jailRegistry(t)
			cfg := tc.cfg(t)

			// WHATEVER THE PROVIDER THEN SAYS: the registration is before it.
			_, _ = OpenNode(t.Context(), cfg, NodeOptions{JailUIDs: reg, Probe: tc.probe})

			entries, err := reg.Read()
			if err != nil {
				t.Fatal(err)
			}

			if !tc.registered {
				if len(entries) != 0 {
					t.Fatalf("registered %+v", entries)
				}

				return
			}

			deployment, err := state.DeploymentID(cfg.Node.StateDir)
			if err != nil {
				t.Fatal(err)
			}

			want := []jailuid.Range{{Min: 900000, Count: 1024}}
			if len(entries) != 1 || entries[0].Deployment != deployment || !slices.Equal(entries[0].Ranges, want) {
				t.Fatalf("registered %+v, want %s holding %v", entries, deployment, want)
			}
		})
	}
}

// A RANGE THIS DEPLOYMENT HELD BEFORE STAYS ITS OWN WHILE A UID CLAIM UNDER ITS CHROOT BASE
// HOLDS ONE OF ITS UIDS: a node restarted with a new range still owns the uid its running
// microVM runs as, and lets the old range go once no claim holds any of it.
func TestAnEarlierRangeIsKeptWhileAClaimHoldsOneOfItsUIDs(t *testing.T) {
	t.Parallel()

	reg := jailRegistry(t)
	cfg := firecrackerNodeConfig(t, 900000)

	_, _ = OpenNode(t.Context(), cfg, NodeOptions{JailUIDs: reg})

	claims := filepath.Join(cfg.Node.Firecracker.ChrootBase, ".billet-uids")
	if err := os.MkdirAll(claims, 0o700); err != nil {
		t.Fatal(err)
	}

	claim := filepath.Join(claims, "900003")
	if err := os.WriteFile(claim, []byte("billet-0123\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg.Node.Firecracker.JailUIDMin = 910000

	ranges := func() []jailuid.Range {
		t.Helper()

		_, _ = OpenNode(t.Context(), cfg, NodeOptions{JailUIDs: reg})

		entries, err := reg.Read()
		if err != nil || len(entries) != 1 {
			t.Fatalf("Read = %+v, %v", entries, err)
		}

		return entries[0].Ranges
	}

	if got, want := ranges(), []jailuid.Range{{Min: 910000, Count: 1024}, {Min: 900000, Count: 1024}}; !slices.Equal(got, want) {
		t.Fatalf("with a claim on 900003 registered %v, want %v", got, want)
	}

	if err := os.Remove(claim); err != nil {
		t.Fatal(err)
	}

	if got, want := ranges(), []jailuid.Range{{Min: 910000, Count: 1024}}; !slices.Equal(got, want) {
		t.Fatalf("with no claim left registered %v, want %v", got, want)
	}
}
