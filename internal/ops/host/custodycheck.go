package host

import (
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeending"
)

// checkCustodyKept says whether this host's custody file has dropped a proved holder's secret (#2391): a
// node keeps the secrets of at most 16 earlier processes that became proved custody claims' holders, and a
// lease fenced to one whose secret was dropped can no longer be exited by a later process of the host, so
// `billet leases` names it unrenewed until an operator proves its compute gone. The file is its node's user's
// alone (root's on Linux, the agent's user on a Mac), so a check run as anyone else says it could not tell;
// it decides nothing, and fails nothing. A kept entry may be stale (its process held nothing, or its lease
// ended since), so a drop is said with when, and checked against billet leases.
func checkCustodyKept(env cli.Env, cfg *config.Config, dropped func(string) (nodeending.KeptDropped, error)) {
	d, err := dropped(cfg.Node.StateDir)

	switch {
	case err != nil:
		fmt.Fprintf(env.Stdout, "custody  whether a proved holder's custody secret was dropped cannot be told "+
			"(run billet check as the node's user): %v\n", err)
	case d.Count > 0:
		fmt.Fprintf(env.Stdout, "custody  %d kept custody secret(s) have been dropped since the file began, past "+
			"the most this host keeps, the last at %s; one may have been stale: only if billet leases names a lease "+
			"fenced and unrenewed on this node can a later node process not exit it, and an operator then proves its "+
			"compute gone\n", d.Count, d.Last.Format(time.RFC3339))
	default:
		fmt.Fprintf(env.Stdout, "custody  every proved holder's custody secret is kept\n")
	}
}

// hostCustodyDropped reads the node's own custody file.
var hostCustodyDropped = nodeending.CustodyDropped
