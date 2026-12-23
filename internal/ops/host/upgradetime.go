package host

import (
	"fmt"
	"os"
	"time"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/hostupgrade"
)

// sayHowLong says, before anything stops, what this host's control plane stops for, and
// how long the last upgrade here took over it, or that it is not known (#2514). The
// caller holds the transaction lock, and root is the descriptor that lock validated.
//
// THE LAST ONE'S OWN TIME, NEVER AN ESTIMATE: what an upgrade takes depends on the
// host's disk and memory as much as on the ledger. It decides nothing.
func sayHowLong(env cli.Env, root *os.File, journal *hostupgrade.Journal) {
	if !journal.ControlPlane {
		return
	}

	ledger := ""
	if journal.LedgerBytes > 0 {
		ledger = "its " + mib(journal.LedgerBytes) + " ledger is checked, copied and migrated, and "
	}

	fmt.Fprintf(env.Stdout, "This host's control plane then stops while %sthe new release is installed and proved.\n",
		ledger)

	found, unread, err := decidedRecoveries(root)
	if err != nil {
		fmt.Fprintf(env.Stdout, "How long that takes is not known: the earlier upgrades here could not be read: %v\n\n",
			err)

		return
	}

	if unread > 0 {
		fmt.Fprintf(env.Stdout, "%d earlier upgrade(s) here could not be read and are left out of what follows.\n", unread)
	}

	for _, last := range found {
		took, ok := last.journal.StopToStart()
		if !ok {
			continue
		}

		with := ""
		if last.journal.LedgerBytes > 0 {
			with = ", with a ledger of " + mib(last.journal.LedgerBytes)
		}

		fmt.Fprintf(env.Stdout, "The last timed upgrade here, %s -> %s on %s, took %s from that stop to its services "+
			"being started%s.\n\n", last.journal.FromVersion, last.journal.ToVersion,
			last.at.UTC().Format(time.DateOnly), took.Round(time.Second), with)

		return
	}

	which := "no earlier upgrade kept here"
	if unread > 0 {
		which = "none of the earlier upgrades that could be read"
	}

	fmt.Fprintf(env.Stdout, "How long that takes is not known: %s recorded it.\n\n", which)
}
