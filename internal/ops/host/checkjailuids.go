package host

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/jailuid"
	"github.com/billet-dev/billet/internal/state"
)

// checkJailUIDs is `billet check`'s word on the host's jail-uid registry (#1336): what this
// node's start would be told registering its range there, fatal where it would be refused,
// as the node refuses to start, and where the registry cannot be read, since the node could
// not tell either. A chroot base not made yet is one no deployment shares.
func checkJailUIDs(env cli.Env, cfg *config.Config, registry jailuid.Registry) error {
	fc := cfg.Node.Firecracker

	// THIS NODE'S OWN ENTRY PASSED OVER, as its start passes it: none on a host whose node
	// never claimed an identity.
	deployment, _, err := state.PeekDeploymentID(cfg.Node.StateDir)
	if err != nil {
		return fmt.Errorf("billet check: read this node's deployment identity: %w", err)
	}

	base, err := jailuid.BaseOf(fc.ChrootBase)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("billet check: %w", err)
	}

	r := jailuid.Range{Min: fc.JailUIDMin, Count: fc.JailUIDCount}

	entries, err := registry.CheckStart(deployment, r, base)
	if err != nil {
		var overlap *jailuid.OverlapError
		if errors.As(err, &overlap) {
			return fmt.Errorf("billet check: this node would be refused at its start: %w", err)
		}

		return fmt.Errorf("billet check: could not read this host's jail-uid registry, so cannot tell whether "+
			"this node's start would be refused: %w", err)
	}

	others := 0

	for _, e := range entries {
		if e.Deployment != deployment {
			others++
		}
	}

	_, err = fmt.Fprintf(env.Stdout, "         jail uids %s intersect no other deployment's on another chroot base "+
		"(%d other registered on this host)\n", r, others)

	return err
}
