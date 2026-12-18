package nodeplane

import (
	"log/slog"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// A NODE'S CHECKOUT SIZE IS READ ONLY AT THE WIRE THAT SAYS IT, FROM A NODE THAT RUNS WORKSPACES
// (#516): below it, from a node that runs none, or as a size that is no size, it says none, which
// the ledger records as a charge it cannot tell.
func TestANodesCheckoutSizeIsReadOnlyAtTheWireThatSaysIt(t *testing.T) {
	t.Parallel()

	const size = int64(32 * config.GiB)

	for _, tc := range []struct {
		name    string
		version int
		runs    bool
		said    int64
		want    int64
	}{
		{"at the wire", nodeapi.VersionWorkspaceVolumeBytes, true, size, size},
		{"below the wire", nodeapi.VersionWorkspaceVolumeBytes - 1, true, size, 0},
		{"from a node that runs none", nodeapi.VersionWorkspaceVolumeBytes, false, size, 0},
		{"negative", nodeapi.VersionWorkspaceVolumeBytes, true, -1, 0},
		{"not said", nodeapi.VersionWorkspaceVolumeBytes, true, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reg := &recordingRegistrar{}
			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(reg))

			node := releasedNode()
			node.Provider = config.ProviderFirecracker
			node.Version, node.MinVersion = tc.version, nodeapi.MinVersion
			node.Workspaces = &nodeapi.WorkspaceCapability{Runs: tc.runs, Builds: true, Store: "ceph:fsid/pool",
				VolumeBytes: tc.said}

			if _, err := p.Register(t.Context(), node); err != nil {
				t.Fatalf("Register: %v", err)
			}

			reg.mu.Lock()
			got := reg.last
			reg.mu.Unlock()

			if got.WorkspaceVolumeBytes != tc.want {
				t.Errorf("registered a checkout size of %d, want %d", got.WorkspaceVolumeBytes, tc.want)
			}
		})
	}
}
