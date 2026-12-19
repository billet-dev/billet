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
		fmt.Fprintf(env.Stdout, "storage  what workspaces' checkouts are charged could not be read: %v\n", err)

		return
	}

	charged := config.ByteSize(charges.Charged).Approx()
	limits := cfg.Server.Workspaces

	switch {
	case !limits.LimitsStorage():
		fmt.Fprintf(env.Stdout, "storage  workspaces' storage is not limited (server.workspaces.max_storage and "+
			"max_storage_per_owner are unset); open workspaces' disks are charged %s\n", charged)
	default:
		line := "storage  open workspaces' disks are charged " + charged

		if limits.MaxStorage > 0 {
			line += " of server.workspaces.max_storage " + limits.MaxStorage.Approx()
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
			"limit refuses every create from them; start or resume a workspace of each on a node at wire 133 "+
			"or newer, or build each again there\n", strings.Join(charges.UnreadGoldens, ", "))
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
		"resume or start each on a node at wire 133 or newer so its checkout and its golden's disk are read, or remove it\n", charges.Unknown, consequence,
		strings.Join(named, ", "))
}
