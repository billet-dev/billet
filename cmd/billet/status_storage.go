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

// storageStatusLine renders what open workspaces' disks are charged against w's storage limits.
func storageStatusLine(w *config.WorkspacesConfig, charges alloc.StorageCharges) string {
	line := "storage   open workspaces' disks charged " + config.ByteSize(charges.Charged).Approx()

	switch {
	case !w.LimitsStorage():
		line += "; not limited (server.workspaces sets no max_storage or max_storage_per_owner)"
	default:
		if w.MaxStorage > 0 {
			line += " of max_storage " + w.MaxStorage.Approx()
		}

		if w.MaxStoragePerOwner > 0 {
			line += ", each owner held to " + w.MaxStoragePerOwner.Approx()
		}
	}

	if charges.Unknown > 0 {
		line += fmt.Sprintf("; %d charged a size this ledger cannot tell (billet check names them)", charges.Unknown)
	}

	return line
}
