package app

import (
	"fmt"
	"os"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/jailuid"
	"github.com/billet-dev/billet/internal/provider/firecracker"
)

// registerJailUIDs registers a Firecracker node's jail-uid range in the host's registry
// on its chroot base (#1336), refusing its start where a deployment on another base holds
// an intersecting range or the registry cannot be read: two deployments that claim their
// uids apart could hand one uid to two microVMs, which can signal and trace each other.
// It holds the deployment's lifetime lock there first, answering its release, so a
// forget can tell this running node from one that has gone. A range this deployment held
// before stays registered while a live uid claim under its base holds one of its uids.
// A probe only checks, writing and holding nothing; every other backend runs no jail uid
// and does neither.
func registerJailUIDs(cfg *config.Config, deployment string, registry jailuid.Registry, probe bool) (func(), error) {
	if cfg.Node.Provider != config.ProviderFirecracker || cfg.Node.Firecracker == nil {
		return noRelease, nil
	}

	if registry.Dir == "" {
		registry = jailuid.Host()
	}

	fc := cfg.Node.Firecracker
	r := jailuid.Range{Min: fc.JailUIDMin, Count: fc.JailUIDCount}

	// THE BASE EVERY CLAIM WILL BE UNDER, made as the provider and the unit make it where
	// a first start finds none, so its identity can be read before anything is claimed in
	// it.
	if err := os.MkdirAll(fc.ChrootBase, 0o700); err != nil {
		return nil, fmt.Errorf("billet: make the chroot base %s: %w", fc.ChrootBase, err)
	}

	base, err := jailuid.BaseOf(fc.ChrootBase)
	if err != nil {
		return nil, fmt.Errorf("billet: register this deployment's jail uids on the host: %w", err)
	}

	if probe {
		if err := registry.Check(deployment, r, base); err != nil {
			return nil, fmt.Errorf("billet: this deployment's jail uids on the host: %w", err)
		}

		return noRelease, nil
	}

	release, err := registry.Hold(deployment)
	if err != nil {
		return nil, fmt.Errorf("billet: hold this deployment's jail uids on the host: %w", err)
	}

	held := func(r jailuid.Range) (bool, error) {
		return firecracker.UIDClaimedIn(fc.ChrootBase, r.Min, r.Count)
	}

	if err := registry.Register(deployment, r, base, held); err != nil {
		release()

		return nil, fmt.Errorf("billet: register this deployment's jail uids on the host: %w", err)
	}

	return release, nil
}

// checkJailUIDs refuses what runs a deployment's microVMs beside its node (an image's
// probe or completion) where its node would be refused (#1336), writing nothing.
func checkJailUIDs(cfg *config.Config, deployment string) error {
	_, err := registerJailUIDs(cfg, deployment, probeJailUIDs(), true)

	return err
}

// probeJailUIDs is the registry an image's probe checks: the host's, or a test's.
var probeJailUIDs = jailuid.Host

// noRelease is the release of nothing held: a probe's, or a node of another backend's.
func noRelease() {}
