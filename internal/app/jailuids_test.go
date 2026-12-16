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

// openNodeFailing opens a node these tests give no store, which must fail at its provider
// or before it: a node that started would be one whose registration a test cannot see.
func openNodeFailing(t *testing.T, cfg *config.Config, opts NodeOptions) {
	t.Helper()

	if n, err := OpenNode(t.Context(), cfg, opts); err == nil {
		t.Errorf("OpenNode with no store started")

		if cerr := n.Close(); cerr != nil {
			t.Error(cerr)
		}
	}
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

	other, err := jailuid.BaseOf(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if err := reg.Register(otherDeployment, jailuid.Range{Min: 900512, Count: 64}, other, func(jailuid.Range) (bool, error) {
		return false, nil
	}); err != nil {
		t.Fatal(err)
	}

	_, err = OpenNode(t.Context(), firecrackerNodeConfig(t, 900000), NodeOptions{JailUIDs: reg})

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
		firecracker bool
		probe       bool
		registered  bool
	}{
		"a firecracker node":     {firecracker: true, registered: true},
		"its probe":              {firecracker: true, probe: true},
		"another backend's node": {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			reg := jailRegistry(t)

			cfg := openNodeConfig(t, t.TempDir(), t.TempDir())
			if tc.firecracker {
				cfg = firecrackerNodeConfig(t, 900000)
			}

			// WHATEVER THE PROVIDER THEN SAYS: the registration is before it.
			openNodeFailing(t, cfg, NodeOptions{JailUIDs: reg, Probe: tc.probe})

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

	openNodeFailing(t, cfg, NodeOptions{JailUIDs: reg})

	claims := filepath.Join(cfg.Node.Firecracker.ChrootBase, ".billet-uids")
	if err := os.MkdirAll(claims, 0o700); err != nil {
		t.Fatal(err)
	}

	// A LIVE CLAIM: on 900003, naming a jail under one of the base's exec directories.
	const jail = "billet-0123456789abcdef0123456789abcdef"

	claim := filepath.Join(claims, "900003")
	if err := os.WriteFile(claim, []byte(jail+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(cfg.Node.Firecracker.ChrootBase, "firecracker-v1.16.1", jail), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg.Node.Firecracker.JailUIDMin = 910000

	ranges := func() []jailuid.Range {
		t.Helper()

		openNodeFailing(t, cfg, NodeOptions{JailUIDs: reg})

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

// AN IMAGE'S PROBE OR COMPLETION IS REFUSED WHERE ITS NODE WOULD BE (#1336): its microVMs run
// as the node's jail uids, so it builds no provider beside a deployment on another base
// holding an intersecting range, and registers nothing. Not parallel: it steers the registry
// every probe reads.
func TestAnImagesProbeIsRefusedWhereItsNodeWouldBe(t *testing.T) {
	reg := jailRegistry(t)
	was := probeJailUIDs
	probeJailUIDs = func() jailuid.Registry { return reg }

	t.Cleanup(func() { probeJailUIDs = was })

	other, err := jailuid.BaseOf(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if err := reg.Register(otherDeployment, jailuid.Range{Min: 900000, Count: 1024}, other,
		func(jailuid.Range) (bool, error) { return false, nil }); err != nil {
		t.Fatal(err)
	}

	_, err = NewProbeProvider(firecrackerNodeConfig(t, 900000), "probe-owner", "0123456789abcdef0123456789abcdef")

	var overlap *jailuid.OverlapError
	if !errors.As(err, &overlap) {
		t.Fatalf("NewProbeProvider beside an intersecting range on another base = %v, want the registry's refusal", err)
	}

	if entries, err := reg.Read(); err != nil || len(entries) != 1 {
		t.Fatalf("a probe changed the registry: %+v, %v", entries, err)
	}
}

// A DEPLOYMENT ON THE SAME CHROOT BASE NEVER REFUSES ANOTHER'S RANGE: their uid claims are one
// directory's, which is every two default deployments on a host, and an upgrade must start
// both as it found them.
func TestADeploymentOnTheSameBaseIsNotRefused(t *testing.T) {
	t.Parallel()

	reg := jailRegistry(t)
	cfg := firecrackerNodeConfig(t, 900000)

	shared, err := jailuid.BaseOf(cfg.Node.Firecracker.ChrootBase)
	if err != nil {
		t.Fatal(err)
	}

	if err := reg.Register(otherDeployment, jailuid.Range{Min: 900000, Count: 1024}, shared,
		func(jailuid.Range) (bool, error) { return false, nil }); err != nil {
		t.Fatal(err)
	}

	release, err := registerJailUIDs(cfg, "0123456789abcdef0123456789abcdef", reg, false)
	if err != nil {
		t.Fatalf("a deployment on the same base: %v", err)
	}

	release()
}

// A RUNNING NODE HOLDS ITS DEPLOYMENT'S LIFETIME LOCK, so a forget is refused while it runs even
// between jobs, when nothing runs as its uids; a probe only checks, writing and holding
// nothing, and is refused where the node would be; and an OpenNode that failed after its
// registration let the lock go.
func TestARunningNodeHoldsItsJailUIDsAndAProbeOnlyChecks(t *testing.T) {
	t.Parallel()

	const deployment = "0123456789abcdef0123456789abcdef"

	unused := func(jailuid.Range, jailuid.Base) error { return nil }

	reg := jailRegistry(t)
	cfg := firecrackerNodeConfig(t, 900000)

	if _, err := registerJailUIDs(cfg, deployment, reg, true); err != nil {
		t.Fatalf("a probe on an empty registry: %v", err)
	}

	if entries, err := reg.Read(); err != nil || len(entries) != 0 {
		t.Fatalf("a probe registered %+v, %v", entries, err)
	}

	release, err := registerJailUIDs(cfg, deployment, reg, false)
	if err != nil {
		t.Fatal(err)
	}

	if err := reg.Forget(deployment, unused); !errors.Is(err, jailuid.ErrRunning) {
		t.Fatalf("forget while its node runs = %v, want ErrRunning", err)
	}

	release()

	other := firecrackerNodeConfig(t, 900512)

	_, err = registerJailUIDs(other, otherDeployment, reg, true)

	var overlap *jailuid.OverlapError
	if !errors.As(err, &overlap) {
		t.Fatalf("a probe beside an intersecting range on another base = %v, want refused", err)
	}

	// AN OPENNODE THAT FAILED AFTER ITS REGISTRATION (here, building its store) LET IT GO.
	failed := firecrackerNodeConfig(t, 920000)

	if _, err := OpenNode(t.Context(), failed, NodeOptions{JailUIDs: reg}); err == nil {
		t.Fatal("OpenNode with no node.ceph started")
	}

	failedID, err := state.DeploymentID(failed.Node.StateDir)
	if err != nil {
		t.Fatal(err)
	}

	if err := reg.Forget(failedID, unused); err != nil {
		t.Fatalf("forget after a failed OpenNode = %v, want its hold let go", err)
	}
}
