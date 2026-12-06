package alloc

import (
	"errors"
	"fmt"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// ROOM ONLY ON HOSTS BELOW THE WIRE A WORKSPACE NEEDS IS SAID APART (#1321): upgrading them, not
// waiting, is what makes room, so a scheduled run can say so. It is still no capacity to a caller
// that reads only that; a fleet with no room at any wire is no capacity alone; and a host at the
// wire takes the workspace.
func TestRoomOnlyOnOlderHostsIsSaidApart(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	if g.VCPU != 2 || g.Memory != 4*config.GiB {
		t.Fatalf("the golden is %d vCPU and %s, which the fill below counts on", g.VCPU, g.Memory)
	}

	n := 0

	ask := func(minWire int) error {
		n++

		_, _, err := a.CreateWorkspace(t.Context(), CreateRequest{
			Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
			Repository: "acme/test", Name: fmt.Sprintf("nightly-%d", n), GoldenID: g.ID, CreatedBy: "test",
			MinWire: minWire,
		})

		return err
	}

	// THE HOST IS AT WorkspaceWireVersion, below what the workspace asks.
	if err := ask(WorkspaceWireVersion + 1); !errors.Is(err, ErrNodeTooOld) || !errors.Is(err, ErrNoCapacity) {
		t.Errorf("a workspace with room only on an older host was refused %v, want ErrNodeTooOld beside ErrNoCapacity",
			err)
	}

	// AT THE HOST'S OWN WIRE IT IS PLACED.
	if err := ask(WorkspaceWireVersion); err != nil {
		t.Fatalf("a workspace at the host's wire was refused: %v", err)
	}

	// NO ROOM AT ANY WIRE: the golden's 2 vCPU on a host of 8 holding three more workspaces.
	for range 3 {
		if err := ask(0); err != nil {
			t.Fatalf("fill the host: %v", err)
		}
	}

	if err := ask(WorkspaceWireVersion + 1); !errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrNodeTooOld) {
		t.Errorf("a workspace with room on no host was refused %v, want ErrNoCapacity alone", err)
	}
}
