package workspacectl

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/workspace"
)

// fingerprintWire is the node wire as the fingerprint pass reaches it: each host at the wire it
// registered with, answering a share and a fingerprint, and saying what it was asked.
type fingerprintWire struct {
	mu      sync.Mutex
	targets map[string]nodeplane.WorkspaceTarget
	asked   []fingerprintAsk
	// answer, where set, is what a command of kind is answered in place of a share's and a fingerprint's.
	answer func(kind nodeapi.CommandKind) (nodeapi.CommandResult, bool)
	// lost, where set, is what every command fails with in place of an answer.
	lost error
	// after, where set, is that error once answer has run and answered nothing.
	after error
}

type fingerprintAsk struct {
	node  string
	kind  nodeapi.CommandKind
	body  nodeapi.WorkspaceCommand
	fence nodeplane.WorkspaceDispatch
}

func (w *fingerprintWire) WorkspaceTargetOf(name string) (nodeplane.WorkspaceTarget, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	t, ok := w.targets[name]

	return t, ok
}

func (w *fingerprintWire) WorkspaceCommand(_ context.Context, node string, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand, fence nodeplane.WorkspaceDispatch,
) (nodeapi.CommandResult, string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.asked = append(w.asked, fingerprintAsk{node: node, kind: kind, body: body, fence: fence})

	if w.lost != nil {
		return nodeapi.CommandResult{}, "", w.lost
	}

	// AS THE PLANE REFUSES A COMMAND OF ANOTHER STORE (#2397), for a test that says which its host is on.
	if on := w.targets[node].Store; on != "" && body.Store != "" && body.Store != on {
		return nodeapi.CommandResult{Error: "registered on store " + on, Workspace: &nodeapi.WorkspaceResult{
			NotAttempted: true}}, "", nil
	}

	if w.answer != nil {
		if res, ok := w.answer(kind); ok {
			return res, w.targets[node].Incarnation, nil
		}
	}

	if w.after != nil {
		return nodeapi.CommandResult{}, "", w.after
	}

	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Fingerprint: "sha256:of-" + node}},
		w.targets[node].Incarnation, nil
}

// fingerprintsAsked is each host asked its fingerprint, by name.
func (w *fingerprintWire) fingerprintsAsked() []fingerprintAsk {
	w.mu.Lock()
	defer w.mu.Unlock()

	var out []fingerprintAsk

	for i := range w.asked {
		if w.asked[i].kind == nodeapi.CommandNodeFingerprint {
			out = append(out, w.asked[i])
		}
	}

	return out
}

// A GOLDEN OF AN ALIAS IMAGE IS FINGERPRINTED BY ITS OWN GENERATION (#1781): each host is asked
// for the golden its snapshot and evidence name, never for the alias, which names no generation;
// only a host at the wire that reads a golden's record is asked, and, until the golden is shared,
// only the host that holds it; and what it says is recorded under the golden's own key, which
// placement reads.
func TestAnAliasGoldenIsFingerprintedByItsOwnGeneration(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newNetworkHarness(t, workspace.Network{})
	h.image, h.unasked = netAlias, true

	register := func(name string, wire int) int64 {
		t.Helper()

		epoch, err := h.a.RegisterNode(ctx, alloc.NodeRegistration{
			Name: name, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB, WireMin: 12,
			WireMax: wire, WireVersion: wire, RunsWorkspaces: true, GoldenStore: netStore,
		})
		if err != nil {
			t.Fatal(err)
		}

		return epoch
	}

	far, old := "fc-far", "fc-old"
	farEpoch := register(far, nodeapi.Version)
	oldEpoch := register(old, nodeapi.VersionGoldenFingerprint-1)

	g := h.publish(t, nil)
	if g.PinnedImage() || g.FingerprintKey() == g.Image || g.Shared {
		t.Fatalf("the golden is %+v, keyed %q; want an unshared golden of an alias, keyed by its snapshot", g,
			g.FingerprintKey())
	}

	wire := &fingerprintWire{targets: map[string]nodeplane.WorkspaceTarget{
		netHost: {Node: netHost, Incarnation: "one", LedgerEpoch: h.epoch, Wire: nodeapi.Version},
		far:     {Node: far, Incarnation: "far", LedgerEpoch: farEpoch, Wire: nodeapi.Version},
		old:     {Node: old, Incarnation: "old", LedgerEpoch: oldEpoch, Wire: nodeapi.VersionGoldenFingerprint - 1},
	}}

	c, err := New(h.a, wire, h.cfg, netDeployment, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	// UNSHARED, so only the host that holds it.
	if err := c.fingerprints(ctx); err != nil {
		t.Fatalf("the first pass: %v", err)
	}

	asked := wire.fingerprintsAsked()
	if len(asked) != 1 || asked[0].node != netHost {
		t.Fatalf("the first pass asked %+v; want the golden's own host alone", asked)
	}

	if b := asked[0].body; b.Image != netAlias || b.Snapshot != g.Snapshot || b.Golden == nil ||
		*b.Golden != *goldenEvidence(g) {
		t.Errorf("the host was asked %+v; want the golden's snapshot and evidence beside its image", b)
	}

	// SHARED SINCE, so every host at the wire, never the one below it, each by the golden.
	if err := c.fingerprints(ctx); err != nil {
		t.Fatalf("the second pass: %v", err)
	}

	var nodes []string
	asked = wire.fingerprintsAsked()
	for i := range asked {
		a := &asked[i]
		nodes = append(nodes, a.node)

		if a.body.Snapshot != g.Snapshot || a.body.Golden == nil || *a.body.Golden != *goldenEvidence(g) {
			t.Errorf("%s was asked %+v; want the golden's snapshot and evidence", a.node, a.body)
		}

		// HELD TO THE PROCESS THAT TAKES IT, not only the registration read.
		if a.fence.MinWire != nodeapi.VersionGoldenFingerprint || a.fence.Incarnation != wire.targets[a.node].Incarnation {
			t.Errorf("%s's ask was fenced %+v; want wire %d and its incarnation", a.node, a.fence,
				nodeapi.VersionGoldenFingerprint)
		}
	}

	if slices.Contains(nodes, old) || !slices.Contains(nodes, far) {
		t.Errorf("the hosts asked are %v; want %s once shared, and never %s, below the wire", nodes, far, old)
	}

	known, err := h.a.NodeFingerprints(ctx, g.FingerprintKey())
	if err != nil || known[netHost] != "sha256:of-"+netHost || known[far] != "sha256:of-"+far {
		t.Errorf("recorded under the golden's key: %v (%v)", known, err)
	}

	if byImage, err := h.a.NodeFingerprints(ctx, g.Image); err != nil || len(byImage) != 0 {
		t.Errorf("recorded under the alias itself: %v (%v); want nothing, since it names no generation", byImage, err)
	}

	// KNOWN BY ITS KEY, so a host that said one is not asked again.
	before := len(wire.fingerprintsAsked())

	if err := c.fingerprints(ctx); err != nil {
		t.Fatalf("the third pass: %v", err)
	}

	if again := wire.fingerprintsAsked()[before:]; len(again) != 0 {
		t.Errorf("the third pass asked %+v again; want no host whose fingerprint its key holds", again)
	}
}

// A GOLDEN OF A PINNED IMAGE IS FINGERPRINTED AS BEFORE (#1781): by its image, of every host,
// whatever its wire, recorded under its image.
func TestAPinnedGoldenIsFingerprintedByItsImage(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newNetworkHarness(t, workspace.Network{})
	h.unasked = true

	g := h.publish(t, nil)
	if !g.PinnedImage() || g.FingerprintKey() != netImage {
		t.Fatalf("the golden of %s is keyed %q; want its image", g.Image, g.FingerprintKey())
	}

	wire := &fingerprintWire{targets: map[string]nodeplane.WorkspaceTarget{
		netHost: {Node: netHost, Incarnation: "one", LedgerEpoch: h.epoch, Wire: nodeapi.Version},
	}}

	c, err := New(h.a, wire, h.cfg, netDeployment, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	if err := c.fingerprints(ctx); err != nil {
		t.Fatalf("the pass: %v", err)
	}

	asked := wire.fingerprintsAsked()
	if len(asked) != 1 || asked[0].body.Image != netImage || asked[0].body.Snapshot != "" || asked[0].body.Golden != nil ||
		asked[0].fence.MinWire != 0 {
		t.Fatalf("the pass asked %+v; want the image alone, at any wire", asked)
	}

	if known, err := h.a.NodeFingerprints(ctx, netImage); err != nil || known[netHost] != "sha256:of-"+netHost {
		t.Errorf("recorded under the image: %v (%v)", known, err)
	}
}

// A REMOVED GOLDEN IS ASKED NOTHING (#1781), though a workspace still destroying names it: its
// record is gone, and nothing restores from it.
func TestARemovedGoldenIsAskedNoFingerprint(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newNetworkHarness(t, workspace.Network{})
	h.image, h.unasked = netAlias, true
	g := h.publish(t, nil)

	wire := &fingerprintWire{targets: map[string]nodeplane.WorkspaceTarget{
		netHost: {Node: netHost, Incarnation: "one", LedgerEpoch: h.epoch, Wire: nodeapi.Version},
	}}

	c, err := New(h.a, wire, h.cfg, netDeployment, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	for _, step := range []func(context.Context, string) error{h.a.RetireGolden, h.a.BeginGoldenRemoval} {
		if err := step(ctx, g.ID); err != nil {
			t.Fatal(err)
		}
	}

	removing, err := c.neededGoldens(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if slices.ContainsFunc(removing, func(n workspace.Golden) bool { return n.ID == g.ID }) {
		t.Errorf("a golden being removed is still needed: %+v", removing)
	}
}
