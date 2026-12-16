package app

import (
	"fmt"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/jailuid"
	"github.com/billet-dev/billet/internal/provider/firecracker"
)

// registerJailUIDs registers a Firecracker node's jail-uid range in the host's registry
// (#1336), refusing its start where another deployment's range intersects it or the
// registry cannot be read: two deployments' microVMs under one uid can signal and trace
// each other. A range this deployment held before stays registered while a uid claim
// under its chroot base may still hold one of its uids. Every other backend runs no jail
// uid and registers nothing.
func registerJailUIDs(cfg *config.Config, deployment string, registry jailuid.Registry) error {
	if cfg.Node.Provider != config.ProviderFirecracker || cfg.Node.Firecracker == nil {
		return nil
	}

	if registry.Dir == "" {
		registry = jailuid.Host()
	}

	fc := cfg.Node.Firecracker

	held := func(r jailuid.Range) (bool, error) {
		return firecracker.UIDClaimedIn(fc.ChrootBase, r.Min, r.Count)
	}

	if err := registry.Register(deployment, jailuid.Range{Min: fc.JailUIDMin, Count: fc.JailUIDCount}, held); err != nil {
		return fmt.Errorf("billet: register this deployment's jail uids on the host: %w", err)
	}

	return nil
}
