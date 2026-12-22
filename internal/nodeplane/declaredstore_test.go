package nodeplane

import (
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// A REGISTRATION WHOSE STORE IS NOT IN THE CLUSTER ITS NODE DECLARED IS REFUSED FOR GOOD (#2398), before the ledger
// hears of it; one that declares none, or on a wire that cannot say so, registers as before.
func TestARegistrationOfAnotherClusterThanDeclaredIsRefused(t *testing.T) {
	t.Parallel()

	const (
		declared = "3ca15a40-d93c-4e23-8289-ff75d0d39b85"
		other    = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	)

	for _, tc := range []struct {
		name            string
		version         int
		declared, store string
		refused         string
	}{
		{"its own", nodeapi.VersionDeclaredStore, declared, "ceph:" + declared + "/billet-cache", ""},
		{"another", nodeapi.VersionDeclaredStore, declared, "ceph:" + other + "/billet-cache", "not in the cluster"},
		{"no store", nodeapi.VersionDeclaredStore, declared, "", "not in the cluster"},
		{"a prefix of it", nodeapi.VersionDeclaredStore, declared, "ceph:" + declared + "0/billet-cache", "not in the cluster"},
		{"a declaration that is none", nodeapi.VersionDeclaredStore, "ceph", "ceph:ceph/billet-cache", "not a cluster's fsid"},
		{"none declared", nodeapi.VersionDeclaredStore, "", "ceph:" + other + "/billet-cache", ""},
		{"below the wire", nodeapi.VersionDeclaredStore - 1, declared, "ceph:" + other + "/billet-cache", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reg := &recordingRegistrar{}
			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(reg))

			node := releasedNode()
			node.Provider = config.ProviderFirecracker
			node.Version, node.MinVersion = tc.version, nodeapi.MinVersion
			node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, Builds: true, Store: tc.store,
				DeclaredFSID: tc.declared}

			_, err := p.Register(t.Context(), node)

			reg.mu.Lock()
			recorded := reg.last.Name
			reg.mu.Unlock()

			if tc.refused == "" {
				if err != nil || recorded != node.Node {
					t.Fatalf("Register = %v, recorded %q; want it registered", err, recorded)
				}

				return
			}

			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), tc.refused) || recorded != "" {
				t.Errorf("Register = %v, recorded %q; want it refused for good saying %q, and recorded nowhere", err,
					recorded, tc.refused)
			}
		})
	}
}
