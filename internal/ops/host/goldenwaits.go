package host

import (
	"context"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
)

// goldensWaitingNamed bounds how many waiting goldens a report names; the rest are counted.
const goldensWaitingNamed = 10

// waitingGoldensLedger is what reportWaitingGoldens reads.
type waitingGoldensLedger interface {
	WaitingGoldens(ctx context.Context) ([]alloc.WaitingGolden, error)
}

// reportWaitingGoldens says which goldens' builds their hosts cannot say of (#2402): for how long, what each holds
// meanwhile, how to end it and its host's last answer. It decides nothing: a read that fails is said, never
// failed, and none is nothing said.
func reportWaitingGoldens(ctx context.Context, env cli.Env, a waitingGoldensLedger, now time.Time) {
	waiting, err := a.WaitingGoldens(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "goldens  the goldens whose builds wait could not be read: %v\n", err)

		return
	}

	for i := range waiting {
		if i == goldensWaitingNamed {
			fmt.Fprintf(env.Stdout, "goldens  and %d more\n", len(waiting)-goldensWaitingNamed)

			return
		}

		g := &waiting[i]

		held := "for a time this ledger cannot tell"
		if !g.Since.IsZero() {
			held = "for " + now.Sub(g.Since).Round(time.Second).String()
		}

		fmt.Fprintf(env.Stdout, "goldens  golden %s has been trying to start %s, holding %d vCPU and %s on %s: %s\n",
			g.ID, held, g.VCPU, g.Memory, g.Node, g.Detail)
	}
}
