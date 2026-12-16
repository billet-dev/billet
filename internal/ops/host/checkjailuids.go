package host

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/jailuid"
)

// checkJailUIDs is `billet check`'s word on the host's jail-uid registry (#1336): what this
// node's start would be told registering its range there, fatal where it would be refused,
// as the node refuses to start, and where root cannot read the registry, since the node
// could not tell either. A check run without root, refused the registry or the node's
// identity, says it could not tell and fails nothing, as its egress does: the node runs as
// root. A chroot base not made yet is one no deployment shares.
func checkJailUIDs(env cli.Env, cfg *config.Config, registry jailuid.Registry) error {
	fc := cfg.Node.Firecracker
	r := jailuid.Range{Min: fc.JailUIDMin, Count: fc.JailUIDCount}

	// THIS NODE'S OWN ENTRY PASSED OVER, as its start passes it, its identity read where the
	// node reads it: none on a host whose node never claimed one.
	deployment, _, err := app.PeekNodeDeploymentID(cfg)
	if err != nil {
		return couldNotTellJailUIDs(env, r, fmt.Errorf("read this node's deployment identity: %w", err))
	}

	base, err := jailuid.BaseOf(fc.ChrootBase)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return couldNotTellJailUIDs(env, r, err)
	}

	entries, err := registry.CheckStart(deployment, r, base)
	if err != nil {
		if overlap, refused := errors.AsType[*jailuid.OverlapError](err); refused {
			return fmt.Errorf("billet check: this node would be refused at its start: %w", overlap)
		}

		return couldNotTellJailUIDs(env, r, fmt.Errorf("read this host's jail-uid registry: %w", err))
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

// couldNotTellJailUIDs answers a registry or an identity check could not read: said, and
// nothing failed, where it was refused for want of root; fatal otherwise, as the node's
// start, which runs as root, would be refused.
func couldNotTellJailUIDs(env cli.Env, r jailuid.Range, err error) error {
	if errors.Is(err, fs.ErrPermission) && os.Geteuid() != 0 {
		_, werr := fmt.Fprintf(env.Stdout, "         jail uids %s: could not tell whether another deployment "+
			"holds them (reading the host's registry needs root)\n", r)

		return werr
	}

	return fmt.Errorf("billet check: cannot tell whether this node's start would be refused for its jail uids: %w",
		err)
}
