package host

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
)

// lostRootsNamed bounds how many lost roots a report names; the rest are counted.
const lostRootsNamed = 10

// lostRootsLedger is what reportLostRoots reads.
type lostRootsLedger interface {
	LostRoots(ctx context.Context) ([]alloc.LostRoot, error)
}

// reportLostRoots says which root disks lost hosts left in their stores and why each is still there (#2336). It
// decides nothing: a read that fails is said, never failed, and none is nothing said.
func reportLostRoots(ctx context.Context, env cli.Env, a lostRootsLedger) {
	roots, err := a.LostRoots(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "roots    the root disks lost hosts left could not be read: %v\n", err)

		return
	}

	if len(roots) == 0 {
		return
	}

	fmt.Fprintf(env.Stdout, "roots    %s\n", LostRootsLine(roots))

	// THOSE SOMETHING STANDS IN THE WAY OF FIRST, so a long list never hides why.
	roots = slices.Clone(roots)
	slices.SortStableFunc(roots, func(x, y alloc.LostRoot) int {
		return cmp.Compare(min(len(y.Detail), 1), min(len(x.Detail), 1))
	})

	for i := range roots {
		if i == lostRootsNamed {
			fmt.Fprintf(env.Stdout, "roots    and %d more\n", len(roots)-lostRootsNamed)

			return
		}

		fmt.Fprintf(env.Stdout, "roots    %s, lost with %s, in %s: %s\n", roots[i].Compute, roots[i].Node,
			roots[i].Store, lostRootWhy(&roots[i]))
	}
}

// LostRootsLine counts roots: those to be discarded, those something stands in the way of, and those held.
func LostRootsLine(roots []alloc.LostRoot) string {
	held, stuck := 0, 0

	for i := range roots {
		switch {
		case roots[i].Held && (!roots[i].Recovering || roots[i].Detail == ""):
			held++
		case roots[i].Detail != "":
			stuck++
		}
	}

	return fmt.Sprintf("%d root disk(s) lost hosts left in their stores: %d waiting their turn, %d not discarded when "+
		"last tried, %d held by a suspension or a golden that may still be wanted", len(roots), len(roots)-held-stuck, stuck,
		held)
}

// lostRootWhy is why one is still there. A held one's reason is what holds it now, whatever an earlier ask said.
func lostRootWhy(r *alloc.LostRoot) string {
	switch {
	case r.Held && r.Recovering && r.Detail != "":
		return r.Detail + " (asked " + r.AskedAt + "); its workspace's recovery waits for it"
	case r.Held && r.Recovering:
		return "it carries a suspension its workspace's recovery gives up, once nothing refuses the recovery"
	case r.Held && r.Workspace != "":
		return "it carries a suspension workspace " + r.Workspace + " may still need; `billet workspaces show " + r.Workspace + "` says where it stands"
	case r.Held:
		return "its golden " + r.Golden + " is not past its build and publication"
	case r.Detail != "":
		return r.Detail + " (asked " + r.AskedAt + ")"
	default:
		return "not asked for yet"
	}
}
