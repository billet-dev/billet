package main

import (
	"context"
	"fmt"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// printWorkspaceStorage says what open workspaces' checkouts are charged and against which storage
// limit (#516, ADR-017), and that storage is not limited where server.workspaces sets no limit.
//
// IT NEVER FAILS THE COMMAND, for the reason printController does not.
func printWorkspaceStorage(ctx context.Context, env cli.Env, a *alloc.Allocator, cfg *config.Config) {
	if cfg == nil || cfg.Server == nil || cfg.Server.Workspaces == nil {
		return
	}

	charges, err := a.WorkspaceStorageCharges(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "storage   unavailable: %v\n", err)

		return
	}

	fmt.Fprintln(env.Stdout, storageStatusLine(cfg.Server.Workspaces, charges))
}

// storageStatusLine renders what open workspaces' disks and goldens' are charged against w's storage
// limits; goldens count against max_storage alone (#516 stage 4).
func storageStatusLine(w *config.WorkspacesConfig, charges alloc.StorageCharges) string {
	line := "storage   open workspaces' disks charged " + config.ByteSize(charges.Charged).Approx() +
		", goldens' " + config.ByteSize(charges.GoldensCharged).Approx()

	switch {
	case !w.LimitsStorage():
		line += "; not limited (server.workspaces sets no max_storage or max_storage_per_owner)"
	default:
		if w.MaxStorage > 0 {
			line += ", together " + config.ByteSize(charges.Charged+charges.GoldensCharged).Approx() +
				" of max_storage " + w.MaxStorage.Approx()
		}

		if w.MaxStoragePerOwner > 0 {
			line += ", each owner held to " + w.MaxStoragePerOwner.Approx()
		}
	}

	if unknown := charges.Unknown + charges.GoldensUnknown; unknown > 0 {
		line += fmt.Sprintf("; %d charged a size this ledger cannot tell (billet check names them)", unknown)
	}

	// A STORE NOT YET HELD TO THE LIMIT, per store, and why (#516 stage 4).
	for _, s := range charges.UnenforcedStores {
		line += "; goldens' unread disks not yet held to max_storage in " + s.String()
	}

	return line
}
