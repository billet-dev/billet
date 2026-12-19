package app

import (
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// THE STORAGE LIMITS A CONFIGURATION SETS ARE THE ALLOCATOR'S (#516), through the placement policies
// every allocator built from it holds, the control plane's and an operator command's alike; none set
// is none held.
func TestAConfigurationsStorageLimitsAreTheAllocators(t *testing.T) {
	t.Parallel()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	for _, tc := range []struct {
		name string
		cfg  *config.Config
		want alloc.StorageLimits
	}{
		{"none", &config.Config{Server: &config.ServerConfig{Workspaces: &config.WorkspacesConfig{}}},
			alloc.StorageLimits{}},
		{"no workspaces", &config.Config{Server: &config.ServerConfig{}}, alloc.StorageLimits{}},
		{"both", &config.Config{Server: &config.ServerConfig{Workspaces: &config.WorkspacesConfig{
			MaxStorage: 2 * config.TiB, MaxStoragePerOwner: 256 * config.GiB,
		}}}, alloc.StorageLimits{Deployment: int64(2 * config.TiB), PerOwner: int64(256 * config.GiB)}},
	} {
		a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, nil, placementPolicies(tc.cfg)...)
		if err != nil {
			t.Fatalf("%s: alloc.New: %v", tc.name, err)
		}

		if got := a.StorageLimits(); got != tc.want {
			t.Errorf("%s: the allocator holds %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
