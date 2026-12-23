package host

import (
	"fmt"
	"os"
	"time"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/hostupgrade"
)

// sayHowLongDown says, before anything stops, how large the ledger is and how long the
// last upgrade here kept the control plane down, or that it is not known (#2514). The
// caller holds the transaction lock, and root is the descriptor that lock validated.
//
// THE LAST ONE'S OWN TIME, NEVER AN ESTIMATE: what an upgrade takes depends on the
// host's disk and memory as much as on the ledger. It decides nothing.
func sayHowLongDown(env cli.Env, root *os.File, journal *hostupgrade.Journal) {
	if !journal.ControlPlane {
		return
	}

	if journal.LedgerBytes > 0 {
		fmt.Fprintf(env.Stdout, "The control plane is down while its %s ledger is checked, copied and migrated.\n",
			mib(journal.LedgerBytes))
	} else {
		fmt.Fprintf(env.Stdout, "The control plane is down while the new release is installed and proved.\n")
	}

	found, err := decidedRecoveries(root)
	if err != nil {
		fmt.Fprintf(env.Stdout, "How long that takes is not known: the earlier upgrades here could not be read: %v\n\n",
			err)

		return
	}

	for _, last := range found {
		down, ok := last.journal.ControlPlaneDown()
		if !ok {
			continue
		}

		with := ""
		if last.journal.LedgerBytes > 0 {
			with = ", with a ledger of " + mib(last.journal.LedgerBytes)
		}

		fmt.Fprintf(env.Stdout, "The last timed upgrade here, %s -> %s on %s, kept it down for %s%s.\n\n",
			last.journal.FromVersion, last.journal.ToVersion, last.at.UTC().Format(time.DateOnly),
			down.Round(time.Second), with)

		return
	}

	fmt.Fprintf(env.Stdout, "How long that takes is not known: no earlier upgrade kept here recorded it.\n\n")
}
