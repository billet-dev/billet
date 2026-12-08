package e2e

import (
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider/simulated"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A PRE-APPROVED REQUEST FOR A FIRST GOLDEN IS BUILT THROUGH THE WHOLE WIRE (#1588): a writer asks,
// the goldens' loop approves it with the pre-approval's image and shape, the workspace controller
// builds it over the real plane, node client and node runtime like any golden, and once it is
// published the request is settled built.
func TestAPreApprovedRequestIsBuiltThroughTheWholeWire(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}
	access := &rebuildAccess{}
	access.at(e2eAppCommit)

	s := newStack(t, append(workspaceStackOpts(host, gate), withWriteAccess(access),
		withRebuilds(workspacectl.WithRebuildClock(time.Now)),
		withAlsoConfigure(func(c *config.Config) {
			c.Server.Workspaces.Goldens = &config.WorkspaceGoldensConfig{PreApproved: []config.GoldenPreApproval{
				{Repository: "acme/*", Image: workspaceImage, VCPU: workspaceVCPU, Memory: workspaceMemory}}}
		}))...)
	stop := s.run(t)
	defer stop()

	r, pending, err := s.scheduler.Workspaces().RequestGolden(t.Context(), workspacectl.GoldenAsk{Owner: "octocat",
		Organisation: "acme", Repository: "acme/test", Note: "our stack"})
	if err != nil || pending {
		t.Fatalf("RequestGolden = %+v, %v, %v", r, pending, err)
	}

	var got workspace.GoldenRequest

	waitUntil(t, "the request to be approved", func() bool {
		got, err = s.alloc.GoldenRequest(t.Context(), r.ID)
		if err != nil {
			t.Fatalf("GoldenRequest: %v", err)
		}

		return got.State != workspace.GoldenRequestRequested
	})

	if got.GoldenID == "" || got.DecidedBy != "pre-approved" {
		t.Fatalf("the approved request is %+v", got)
	}

	g := awaitGoldenState(t, s, got.GoldenID, workspace.GoldenPublished, workspace.GoldenFailed)
	if g.State != workspace.GoldenPublished || g.ApplicationCommit != e2eAppCommit ||
		!strings.Contains(g.RequestedBy, "octocat's request "+r.ID) {
		t.Fatalf("the golden is %s at %s, asked by %q (%q)", g.State, g.ApplicationCommit, g.RequestedBy, g.Detail)
	}

	waitUntil(t, "the request to be settled", func() bool {
		got, err = s.alloc.GoldenRequest(t.Context(), r.ID)
		if err != nil {
			t.Fatalf("GoldenRequest: %v", err)
		}

		return got.State == workspace.GoldenRequestBuilt
	})
}
