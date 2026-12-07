package host

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
)

// ownAddressSource is what reportOwnAddress reads: a node's own addresses as recorded, and one
// answer of its probe.
type ownAddressSource interface {
	Recorded() ([]egress.OwnAddressSeen, error)
	Ask(ctx context.Context) (netip.Addr, error)
	// Path is where the record is kept, which an operator moves aside when it cannot be read.
	Path() string
}

// reportOwnAddress says what a node with node.egress.own_address refuses to every workspace
// (#1437): how many own addresses it holds and when the newest was learned, that more than one
// is held, or that none is and no workspace or browser session starts; and, unless the network is
// skipped, whether its probe answers now and whether that answer is held. NEVER THE ADDRESS,
// which on a node at home is its owner's, unless show asks for it on this terminal. Advisory:
// what the node itself learns at its sweeps is what it refuses.
func reportOwnAddress(ctx context.Context, env cli.Env, cfg *config.Config, show, skipNetwork bool) {
	own := app.OwnAddresses(cfg)
	if own == nil {
		return
	}

	reportOwnAddressFrom(ctx, env, own, show, skipNetwork)
}

func reportOwnAddressFrom(ctx context.Context, env cli.Env, own ownAddressSource, show, skipNetwork bool) {
	const label = "own addr"

	recorded, err := own.Recorded()

	switch {
	case err != nil:
		printFinding(env, label, []string{fmt.Sprintf("COULD NOT TELL what this node's record holds of its own "+
			"address: %v; the running node refuses what it learns, never writes over the record, and starts no "+
			"workspace or browser session while it cannot read it. If the record is damaged, or a newer billet's, "+
			"move it aside (mv %q %q); the node learns its address again at its probe's next answer",
			err, own.Path(), own.Path()+".unread")})
	case len(recorded) == 0:
		printFinding(env, label, []string{"NONE RECORDED: a node that has learned none starts no workspace, at " +
			"any level, and no browser session until its probe answers one public IPv4 address (the running node " +
			"may hold one not yet written)"})
	default:
		newest := recorded[0].LastSeen
		for _, r := range recorded[1:] {
			if r.LastSeen.After(newest) {
				newest = r.LastSeen
			}
		}

		line := fmt.Sprintf("%d in the node's record, the newest recorded at %s", len(recorded),
			newest.UTC().Format(time.RFC3339))
		if len(recorded) > 1 {
			line += "; more than one is held (several uplinks, or an address that changed within a week)"
		}

		// STALE (#1509): an address the provider changed while the probe was silent is not refused, so the
		// node says could-not-tell and starts nothing new, while every address it holds stays refused.
		//
		// AND A NEWEST RECORDED AFTER NOW (#1509) says nothing of how fresh it is: recorded while the clock ran
		// ahead, it would otherwise read as fresh until the clock caught up.
		switch age := time.Since(newest); {
		case age < -time.Minute:
			line = fmt.Sprintf("COULD NOT TELL how fresh it is: %s, after now; the clock ran ahead when it was "+
				"recorded, or runs behind now. A node whose probe has not answered since starts no workspace or "+
				"browser session, and still refuses every address it holds. If the clock is right now, move the "+
				"record aside (mv %q %q), or every later answer is dated after it", line, own.Path(),
				own.Path()+".unread")
		case age > egress.OwnAddressFreshFor:
			line = fmt.Sprintf("STALE: %s; the newest is %s old, more than %s, so the node cannot say it refuses "+
				"the address in use, starts no workspace or browser session until its probe answers again, and "+
				"still refuses every address it holds", line, age.Round(time.Second), egress.OwnAddressFreshFor)
		}

		printFinding(env, label, []string{line})
	}

	if show {
		for _, r := range recorded {
			printFinding(env, label, []string{fmt.Sprintf("%s, recorded at %s", r.Address,
				r.LastSeen.UTC().Format(time.RFC3339))})
		}
	}

	if skipNetwork {
		return
	}

	readErr := err

	answer, err := own.Ask(ctx)

	switch {
	case err != nil:
		printFinding(env, label, []string{fmt.Sprintf("its probe did not answer: %v", err)})
	case readErr != nil:
		printFinding(env, label, []string{"its probe answers one public address; whether the record holds it could " +
			"not be told"})
	case slices.ContainsFunc(recorded, func(r egress.OwnAddressSeen) bool { return r.Address == answer }):
		printFinding(env, label, []string{"its probe answers one public address, which the record holds"})
	default:
		printFinding(env, label, []string{"its probe answers a public address its record does not hold; the node " +
			"adds it when its own probe answers it"})
	}

	if show && err == nil {
		printFinding(env, label, []string{fmt.Sprintf("the probe answers %s", answer)})
	}
}
