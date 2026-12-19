package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeending"
)

// AN OPEN NODE KEEPS A CUSTODY SECRET AND KNOWS ITS HOST'S EARLIER ONES (#2332): the first process
// on a host keeps one and knows none earlier; the next, on the same state directory, is handed the
// first's, which its custody claims present; a probe keeps none and is handed none.
func TestAnOpenNodeKeepsItsCustodySecretAndKnowsItsPredecessors(t *testing.T) {
	t.Parallel()

	stateDir, lockDir := t.TempDir(), t.TempDir()

	cfg := openNodeConfig(t, stateDir, lockDir)
	cfg.Node.Provider = config.ProviderDocker

	first, err := OpenNode(t.Context(), cfg, NodeOptions{InvocationID: "inv-1"})
	if err != nil {
		t.Fatalf("OpenNode: %v", err)
	}

	if first.custody.Secret.IsZero() || len(first.custody.Predecessors) != 0 {
		t.Fatalf("the first process kept a secret %v and knew %d earlier ones, want a secret and none",
			!first.custody.Secret.IsZero(), len(first.custody.Predecessors))
	}

	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if _, err := os.Stat(filepath.Join(stateDir, nodeending.CustodyFileName)); err != nil {
		t.Fatalf("no custody file after a node process: %v", err)
	}

	second, err := OpenNode(t.Context(), cfg, NodeOptions{InvocationID: "inv-2"})
	if err != nil {
		t.Fatalf("OpenNode: %v", err)
	}

	defer func() { _ = second.Close() }()

	if got := second.custody.Predecessors; len(got) != 1 || got[0].Reveal() != first.custody.Secret.Reveal() {
		t.Fatalf("the second process knew %d earlier secrets, want the first's alone", len(got))
	}

	if second.custody.Secret.IsZero() || second.custody.Secret.Reveal() == first.custody.Secret.Reveal() {
		t.Fatal("the second process kept no secret of its own")
	}

	probeState := t.TempDir()
	probeCfg := openNodeConfig(t, probeState, t.TempDir())
	probeCfg.Node.Provider = config.ProviderDocker

	probe, err := OpenNode(t.Context(), probeCfg, NodeOptions{Probe: true, InvocationID: "inv-p"})
	if err != nil {
		t.Fatalf("OpenNode as a probe: %v", err)
	}

	defer func() { _ = probe.Close() }()

	if !probe.custody.Secret.IsZero() {
		t.Error("a probe kept a custody secret")
	}

	if _, err := os.Stat(filepath.Join(probeState, nodeending.CustodyFileName)); !os.IsNotExist(err) {
		t.Errorf("a probe wrote a custody file (%v)", err)
	}
}
