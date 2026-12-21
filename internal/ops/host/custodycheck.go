package host

import (
	"fmt"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeending"
)

// checkCustodyKept says whether this host's custody file has dropped a proved holder's secret (#2391): a
// node keeps the secrets of at most 16 earlier processes that became proved custody claims' holders, and a
// lease fenced to one whose secret was dropped can no longer be exited by a later process of the host, so
// `billet leases` names it unrenewed until an operator proves its compute gone. The file is root's alone, so
// a check run as another user says it could not tell; it decides nothing, and fails nothing.
func checkCustodyKept(env cli.Env, cfg *config.Config, root bool, dropped func(string) (int, error)) {
	if !root {
		fmt.Fprintf(env.Stdout, "custody  whether a proved holder's custody secret was dropped cannot be read "+
			"without root; run billet check as root\n")

		return
	}

	n, err := dropped(cfg.Node.StateDir)

	switch {
	case err != nil:
		fmt.Fprintf(env.Stdout, "custody  whether a proved holder's custody secret was dropped cannot be told: %v\n",
			err)
	case n > 0:
		fmt.Fprintf(env.Stdout, "custody  %d proved holder(s)' custody secrets were dropped, past the most this "+
			"host keeps: a lease fenced to one cannot be exited by a later node process; billet leases names it "+
			"unrenewed, and an operator proves its compute gone\n", n)
	default:
		fmt.Fprintf(env.Stdout, "custody  every proved holder's custody secret is kept\n")
	}
}

// hostCustodyDropped reads the node's own custody file.
var hostCustodyDropped = nodeending.CustodyDropped
