package host

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
)

// reportFencedLeases warns of each open lease a proved custody claim gave to a superseded node
// process that has stopped renewing it (#2340). The plane hands none back to another process on
// time alone, so each stays charged, its compute unconfirmed, until an operator acts; this is where
// one is told, rather than finding a slot taken. A ledger that could not be read is said, and
// fails nothing.
func reportFencedLeases(ctx context.Context, env cli.Env, a *alloc.Allocator) {
	fenced, err := a.FencedUnrenewed(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "leases   could not read the leases fenced to a custody claimant: %v\n", err)

		return
	}

	writeFencedLeases(env.Stdout, fenced, time.Now())
}

func writeFencedLeases(out io.Writer, fenced []alloc.FencedLease, now time.Time) {
	for i := range fenced {
		f := &fenced[i]
		fmt.Fprintf(out, "leases   WARN lease %s on node %s is held by process %s on its proved custody claim "+
			"(since %s), and nothing has renewed it for %s: prove its compute gone and run "+
			"`billet leases release %s --force`, or restart the controller so its node's current process "+
			"adopts it\n", f.ID, f.Node, f.Holder, f.ProvedAt, since(f.LastRenewed, now), f.ID)
	}
}

// since is how long ago a ledger time was, or the time as written where it does not parse.
func since(at string, now time.Time) string {
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return at
	}

	return now.Sub(t).Round(time.Second).String()
}
