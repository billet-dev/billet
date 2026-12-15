package fleetops

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/rightsize"
)

// cmdJobsRunWindows is `billet jobs run-windows backfill` (#2104): what each kept series says of its run,
// derived by rightsize's own rule and kept beside the series, so `billet jobs rightsize` reads a small row
// for those runs too. The control plane's sweep does the same a bounded pass every ten minutes; this runs
// the pass to its end.
func cmdJobsRunWindows(ctx context.Context, env cli.Env, args []string) error {
	const usage = "usage: billet jobs run-windows backfill [--config PATH]"
	if len(args) == 0 || args[0] != "backfill" {
		return errors.New(usage)
	}

	fs := cli.NewFlagSet("billet jobs run-windows backfill", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	if err := cli.ParseWithArgs(fs, args[1:], 0); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(usage)
	}

	a, closeDB, err := ControlPlaneAllocator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	return backfillRunWindows(ctx, a, env.Stdout)
}

// backfillRunWindows derives and keeps every run window due, from the first kept series to the last. It
// resumes nothing and needs to resume nothing: a series whose row is kept costs a key's read and none of its
// bytes, and one recorded meanwhile is the sweep's.
func backfillRunWindows(ctx context.Context, store rightsize.RunWindowStore, out io.Writer) error {
	_, tally, err := rightsize.DeriveRunWindows(ctx, store, "", 0)
	if err != nil {
		return fmt.Errorf("billet jobs run-windows backfill: after %d series due, %d kept: %w", tally.Due,
			tally.Kept, err)
	}

	fmt.Fprintf(out, "read %d series whose run window was due; kept %d", tally.Due, tally.Kept)
	if tally.Skipped > 0 {
		fmt.Fprintf(out, "; %d could not be derived (a series the ledger does not hold as base64, a window "+
			"this build cannot read, or a lease or window the ledger's record cannot hold) and keep none", tally.Skipped)
	}
	fmt.Fprintln(out)

	return nil
}
