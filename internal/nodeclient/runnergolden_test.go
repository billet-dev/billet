package nodeclient

import (
	"context"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/nodeapi"
)

// goldenCompute is a fake that restores a launch's named golden: the golden each launch named, and the
// launches it took without one. Every other method is its nil Compute's, which a launch never asks.
type goldenCompute struct {
	Compute

	named    []*nodeapi.RunnerGolden
	launched int
}

func (g *goldenCompute) Launch(context.Context, *alloc.Lease, *nodeapi.TierSpec, dispatch.Job) error {
	g.launched++

	return nil
}

func (g *goldenCompute) LaunchFrom(_ context.Context, _ *alloc.Lease, _ *nodeapi.TierSpec, _ dispatch.Job,
	golden *nodeapi.RunnerGolden,
) (*nodeapi.StartReport, error) {
	g.named = append(g.named, golden)

	return &nodeapi.StartReport{Restored: true, Golden: golden.ID}, nil
}

func goldenLaunch() nodeapi.Command {
	return nodeapi.Command{
		ID: "c1", Kind: nodeapi.CommandLaunch, Lease: &alloc.Lease{ID: "lease-1"}, Job: &nodeapi.Job{RequestID: 7},
		Golden: &nodeapi.RunnerGolden{ID: "golden-1", Snapshot: "snap"},
	}
}

// A LAUNCH NAMING A RUNNER GOLDEN IS RESTORED FROM IT, and how its runner started is said only on a wire
// that has the field: the plane decodes a result strictly, so an older one would refuse the whole
// report over it.
func TestALaunchsStartIsSaidOnlyWhereTheWireHasTheField(t *testing.T) {
	t.Parallel()

	// LITERAL VERSIONS, so moving the constant cannot move the boundary.
	for _, negotiated := range []int{114, 113} {
		compute := &goldenCompute{}

		res := execute(t.Context(), compute, goldenLaunch(), false, negotiated)
		if !res.OK {
			t.Fatalf("wire %d: launch = %+v, want it started", negotiated, res)
		}

		if len(compute.named) != 1 || compute.named[0].ID != "golden-1" || compute.launched != 0 {
			t.Fatalf("wire %d: the compute was asked to restore %v, want golden-1", negotiated, compute.named)
		}

		said := res.Start != nil
		if want := negotiated >= nodeapi.VersionRunnerGolden; said != want {
			t.Fatalf("wire %d: start said %v (%+v), want %v", negotiated, said, res.Start, want)
		}

		if said && !res.Start.Restored {
			t.Fatalf("wire %d: start %+v, want the compute's report", negotiated, *res.Start)
		}
	}
}

// A LAUNCH NAMING NO GOLDEN IS AN ORDINARY LAUNCH, and says nothing of how it started.
func TestALaunchNamingNoGoldenIsAnOrdinaryLaunch(t *testing.T) {
	t.Parallel()

	compute := &goldenCompute{}
	cmd := goldenLaunch()
	cmd.Golden = nil

	res := execute(t.Context(), compute, cmd, false, nodeapi.VersionRunnerGolden)
	if !res.OK || res.Start != nil {
		t.Fatalf("launch = %+v, want it started with nothing said", res)
	}

	if len(compute.named) != 0 || compute.launched != 1 {
		t.Fatalf("restored %d and launched %d, want one ordinary launch", len(compute.named), compute.launched)
	}
}
