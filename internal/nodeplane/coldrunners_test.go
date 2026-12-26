package nodeplane

import (
	"log/slog"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// A HOST THAT STARTS EVERY RUNNER COLD IS RECORDED SO ONLY AT THE WIRE THAT SAYS IT (#2498); a node below it, or one
// that says nothing, is taken to restore them.
func TestAHostThatStartsRunnersColdIsRecordedAtItsWire(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		version int
		said    bool
		want    bool
	}{
		"said at the wire":     {nodeapi.VersionColdRunners, true, true},
		"not said at the wire": {nodeapi.VersionColdRunners, false, false},
		"said below the wire":  {nodeapi.VersionColdRunners - 1, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			reg := &recordingRegistrar{}
			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(reg))

			node := releasedNode()
			node.Provider = config.ProviderFirecracker
			node.Version, node.MinVersion, node.Incarnation = tc.version, nodeapi.MinVersion, "n1-1"
			node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, ColdRunners: tc.said}

			if _, err := p.Register(t.Context(), node); err != nil {
				t.Fatalf("register: %v", err)
			}

			reg.mu.Lock()
			defer reg.mu.Unlock()

			if !reg.last.RunsWorkspaces || reg.last.ColdRunners != tc.want {
				t.Fatalf("recorded running workspaces %t, starting runners cold %t; want true, %t",
					reg.last.RunsWorkspaces, reg.last.ColdRunners, tc.want)
			}
		})
	}
}
