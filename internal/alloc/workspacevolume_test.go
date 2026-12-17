package alloc

import (
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// A REGISTRATION'S CHECKOUT SIZE IS RECORDED ONLY FROM A NODE THAT RUNS WORKSPACES (#516): one
// that runs none creates no checkout, and a size that is no size is none said.
func TestARegistrationsCheckoutSizeIsRecordedOnlyFromANodeThatRunsWorkspaces(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		reg    NodeRegistration
		wanted int64
	}{
		{"said by a node that runs workspaces", NodeRegistration{RunsWorkspaces: true, WorkspaceVolumeBytes: 1 << 35}, 1 << 35},
		{"said by a node that runs none", NodeRegistration{BuildsGoldens: true, RunsBrowsers: true,
			WorkspaceVolumeBytes: 1 << 35}, 0},
		{"negative", NodeRegistration{RunsWorkspaces: true, WorkspaceVolumeBytes: -1}, 0},
		{"not said", NodeRegistration{RunsWorkspaces: true}, 0},
	} {
		if got := recordedVolumeBytes(tc.reg); got != tc.wanted {
			t.Errorf("%s: recorded %d, want %d", tc.name, got, tc.wanted)
		}
	}
}

// A WORKSPACE'S CHECKOUT IS CHARGED THE SIZE ITS CREATING NODE SAID WHEN IT WAS PLACED (#516): a
// create's and a fork's alike, each of which creates a checkout of its own, read back from the
// ledger; a later registration saying another size changes no workspace already charged; and a
// node that says no size charges one the ledger cannot tell, recorded 0, never a size guessed.
func TestAWorkspaceIsChargedTheCheckoutSizeItsNodeSaid(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	saying := func(bytes int64) {
		t.Helper()

		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
		reg.SuspendsWorkspaces, reg.WorkspaceVolumeBytes = true, bytes

		e, err := a.RegisterNode(ctx, reg)
		if err != nil {
			t.Fatalf("RegisterNode saying %d: %v", bytes, err)
		}

		if err := a.RecordNodeFingerprint(ctx, wsHost, e, wsImage, wsFingerprint); err != nil {
			t.Fatalf("RecordNodeFingerprint: %v", err)
		}
	}

	charged := func(id string, want int64) {
		t.Helper()

		if got := wsOf(t, a, id).VolumeBytes; got != want {
			t.Errorf("workspace %s is charged %d for its checkout, want %d", id, got, want)
		}
	}

	saying(int64(40 * config.GiB))

	source, _ := runningWorkspace(t, a, g, "source")
	charged(source.ID, int64(40*config.GiB))

	saying(int64(48 * config.GiB))

	fork, _, _, err := a.ForkWorkspace(ctx, source.ID, "forked", "", "test", 0, octocatOnTest)
	if err != nil {
		t.Fatalf("ForkWorkspace: %v", err)
	}

	if fork.VolumeBytes != int64(48*config.GiB) {
		t.Errorf("ForkWorkspace answered a charge of %d, want the forking node's %d", fork.VolumeBytes, 48*config.GiB)
	}

	charged(fork.ID, int64(48*config.GiB))
	charged(source.ID, int64(40*config.GiB))

	saying(0)

	unsized, _, err := a.CreateWorkspace(ctx, CreateRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
		Repository: "acme/test", Name: "unsized", GoldenID: g.ID, CreatedBy: "test",
	})
	if err != nil {
		t.Fatalf("CreateWorkspace on a node that says no size: %v", err)
	}

	charged(unsized.ID, 0)
	charged(source.ID, int64(40*config.GiB))
}
