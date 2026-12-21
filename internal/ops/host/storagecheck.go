package host

import (
	"context"
	"fmt"
	"strings"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// storageCharges is what reportWorkspaceStorage reads of the ledger.
type storageCharges interface {
	WorkspaceStorageCharges(ctx context.Context) (alloc.StorageCharges, error)
}

// reportWorkspaceStorage says what open workspaces' checkouts are charged and against which storage
// limit (#516, ADR-017): that storage is not limited where server.workspaces sets no limit, and,
// where one is set, every workspace whose charge cannot be told, by which every create and fork is
// refused until it is read. It decides nothing: a read that fails is said, never failed.
func reportWorkspaceStorage(ctx context.Context, env cli.Env, cfg *config.Config, a storageCharges) {
	if cfg == nil || cfg.Server == nil || cfg.Server.Workspaces == nil {
		return
	}

	charges, err := a.WorkspaceStorageCharges(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "storage  what workspaces' disks are charged could not be read: %v\n", err)

		return
	}

	charged := config.ByteSize(charges.Charged).Approx()
	goldens := config.ByteSize(charges.GoldensCharged).Approx()
	deployment := config.ByteSize(charges.Total()).Approx()
	limits := cfg.Server.Workspaces

	switch {
	case !limits.LimitsStorage():
		fmt.Fprintf(env.Stdout, "storage  workspaces' storage is not limited (server.workspaces.max_storage and "+
			"max_storage_per_owner are unset); open workspaces' disks are charged %s, goldens' %s\n", charged,
			goldens)
	default:
		line := "storage  open workspaces' disks are charged " + charged + " and goldens' " + goldens

		// A GOLDEN HAS NO OWNER, so the deployment's limit alone sums it (#516 stage 4).
		if limits.MaxStorage > 0 {
			line += ", together " + deployment + " of server.workspaces.max_storage " + limits.MaxStorage.Approx() +
				" (a rebuild's golden is charged once its disk is read, beside the one it replaces until that " +
				"one's removal is proved, so it needs room for both)"
		}

		if limits.MaxStoragePerOwner > 0 {
			line += "; each owner is held to server.workspaces.max_storage_per_owner " +
				limits.MaxStoragePerOwner.Approx()
		}

		fmt.Fprintln(env.Stdout, line)
	}

	// A NODE THAT SAID NO CHECKOUT SIZE: every workspace placed on it is refused under a limit.
	if len(charges.UnsizedNodes) > 0 && limits.LimitsStorage() {
		fmt.Fprintf(env.Stdout, "storage  node(s) %s run workspaces and said no size they create a checkout at, so "+
			"the storage limit refuses every workspace placed on them; upgrade them\n",
			strings.Join(charges.UnsizedNodes, ", "))
	}

	// A GOLDEN WHOSE DISK NO CAPTURE OR FIND READ: a create from it is refused under a limit.
	if len(charges.UnreadGoldens) > 0 && limits.LimitsStorage() {
		fmt.Fprintf(env.Stdout, "storage  golden(s) %s: no capture or find has read their disk, so the storage "+
			"limit refuses every create from them; start or resume a workspace of each on a node at wire 134 "+
			"or newer, or build each again there\n", strings.Join(charges.UnreadGoldens, ", "))
	}

	// A GOLDEN OF UNKNOWN CHARGE: every create and fork the deployment's limit sums is refused.
	if charges.GoldensUnknown > 0 {
		consequence := "which server.workspaces.max_storage, once set, refuses every create and fork for until " +
			"each is read"
		if limits.MaxStorage > 0 {
			consequence = "so server.workspaces.max_storage refuses every create and fork until each is read"
		}

		fmt.Fprintf(env.Stdout, "storage  %d goldens' disks are a size this ledger cannot tell, %s: %s; a listing "+
			"of each one's store that should have read it could not, so remove it, or have a host of its store at "+
			"wire %d or newer read it on its next pass\n", charges.GoldensUnknown, consequence,
			strings.Join(charges.NamedGoldens, ", "), alloc.GoldenDisksWireVersion)
	}

	// A STORE WHOSE GOLDENS ARE NOT YET HELD TO THE LIMIT, per store, and why (#516 stage 4).
	for _, s := range charges.UnenforcedStores {
		fmt.Fprintf(env.Stdout, "storage  goldens are not yet held to server.workspaces.max_storage in store %s\n", s)
	}

	// A NODE THAT HOLDS NO BUILD'S ROOT, per node (#516 stage 4c): a build placed on it is admitted against
	// nothing and charged only once its disk is read.
	if limits.MaxStorage > 0 {
		for _, n := range charges.UnheldNodes {
			fmt.Fprintf(env.Stdout, "storage  node %s builds goldens below wire %d, so a golden build placed on it "+
				"is not admitted against server.workspaces.max_storage and is charged only once its disk is read; "+
				"upgrade it\n", n, alloc.GoldenRootHoldWireVersion)
		}
	}

	// A GOLDEN ITS NODE REFUSED FOR ITS ROOT, why, and what asks for it again (#516 stage 4c).
	for i := range charges.RefusedGoldens {
		fmt.Fprintln(env.Stdout, refusedGoldenLine(&charges.RefusedGoldens[i]))
	}

	if charges.Unknown == 0 {
		return
	}

	named := make([]string, 0, len(charges.Named))
	for _, u := range charges.Named {
		named = append(named, u.String())
	}

	if more := charges.Unknown - int64(len(charges.Named)); more > 0 {
		named = append(named, fmt.Sprintf("and %d more", more))
	}

	consequence := "which a storage limit, once set, refuses every create and fork for until each is read"
	if limits.LimitsStorage() {
		consequence = "so the storage limit refuses creates and forks it sums them into until each is read"
	}

	fmt.Fprintf(env.Stdout, "storage  %d open workspaces are charged a size this ledger cannot tell, %s: %s; "+
		"resume or start each on a node at wire 134 or newer so its checkout and its golden's disk are read, or remove it\n", charges.Unknown, consequence,
		strings.Join(named, ", "))
}

// refusedGoldenLine is billet check's line for g, a golden its node refused for its root (#516 stage 4c): why,
// in the operator's words, and what asks for it again.
func refusedGoldenLine(g *alloc.RefusedGolden) string {
	var why string

	switch g.Reason {
	case "root_over_reservation":
		why = fmt.Sprintf("its node said its root needs %s, past the %s its build reserved",
			config.ByteSize(g.Needed).Approx(), config.ByteSize(g.Reserved).Approx())
		if g.Learned {
			why += ", which the next build of its image reserves"
		} else {
			why += ", which was not recorded, so the next build of its image may be refused the same"
		}
	case "store_mismatch":
		why = "its node is not on the store it was placed in, " + g.Store
	default:
		why = "its node's provider holds no build's root to what it reserved"
	}

	again := "its tier's controller asks for it again"
	if g.Command != "" {
		again = "ask for it again with " + g.Command
	}

	return fmt.Sprintf("storage  golden %s (%s) failed: %s; %s", g.ID, g.Image, why, again)
}
