package host

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
)

// finishedHeldAfter is how long after its result a job may still hold its lease before check warns: a
// completion's destroy is retried at most five minutes apart.
const finishedHeldAfter = 10 * time.Minute

// reportFinishedLeases warns of each lease still held though GitHub reported its job's result a while ago.
// It decides nothing and fails nothing; a ledger that could not be read is said.
func reportFinishedLeases(ctx context.Context, env cli.Env, a *alloc.Allocator) {
	held, err := a.FinishedStillHeld(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "leases   could not read whether a finished job still holds its lease: %v\n", err)

		return
	}

	writeFinishedLeases(env.Stdout, held, time.Now())
}

func writeFinishedLeases(out io.Writer, held []alloc.FinishedLease, now time.Time) {
	for i := range held {
		h := &held[i]
		when := "at a time this ledger cannot tell"

		// A HOLD'S END STARTS ITS DESTROY, so the wait is counted from there.
		if at, err := time.Parse(time.RFC3339Nano, h.KeptUntil); err == nil && now.Sub(at) < finishedHeldAfter {
			continue
		}

		// A TIME THAT DOES NOT PARSE IS SAID, not taken for a recent one.
		if at, err := time.Parse(time.RFC3339Nano, h.ResultAt); err == nil {
			if now.Sub(at) < finishedHeldAfter {
				continue
			}

			when = now.Sub(at).Round(time.Second).String() + " ago"
		}

		asking := "nothing is asking its node to end it"
		switch {
		case h.Owed && h.Phase == alloc.PhaseTeardown:
			asking = "the control plane is waiting for its node to prove the compute gone"
		case h.Owed:
			asking = "the control plane keeps asking, at least every five minutes"
		}

		fmt.Fprintf(out, "leases   WARN lease %s (%s) on node %s is still held in %s, and GitHub reported its "+
			"job %s %s; %s: see \"A finished job still held\" in the status and leases guide\n",
			h.ID, h.Tier, h.Node, h.Phase, h.Result, when, asking)
	}
}
