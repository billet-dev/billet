package main

import (
	"context"
	"fmt"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/ops/host"
)

// printLostRoots says how many root disks lost hosts left in their stores, and how many are stuck (#2336); billet
// check says why. None is nothing said.
//
// IT NEVER FAILS THE COMMAND, for the reason printController does not.
func printLostRoots(ctx context.Context, env cli.Env, a *alloc.Allocator) {
	roots, err := a.LostRoots(ctx)

	switch {
	case err != nil:
		fmt.Fprintf(env.Stdout, "roots     unavailable: %v\n", err)
	case len(roots) > 0:
		fmt.Fprintf(env.Stdout, "roots     %s (billet check says why)\n", host.LostRootsLine(roots))
	}
}
