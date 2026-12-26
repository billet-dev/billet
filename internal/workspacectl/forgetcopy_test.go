package workspacectl

import (
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/workspace"
)

// A GOLDEN'S COPY ON A HOST MOVED TO ANOTHER PROVIDER HOLDS ITS REMOVAL UNTIL AN OPERATOR SAYS IT IS GONE (#2498):
// that host is asked for nothing, what to run is said, every other host's copy goes meanwhile, and the word is taken
// for no host that can remove its own, nor for a golden not being removed.
func TestAGoldensCopyOnAMovedHostGoesOnAnOperatorsWord(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	db, err := state.Open(ctx, ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	const movedHost, other = "fc-moved", "fc-other"

	wire := &listingWire{targets: map[string]nodeplane.WorkspaceTarget{}}

	epoch := registerAt(t, a, netHost, nodeapi.VersionGoldenStorage)
	wire.target(netHost, nodeapi.VersionGoldenStorage, epoch)

	g := unreadGolden(t, a)

	for _, node := range []string{movedHost, other} {
		wire.target(node, nodeapi.VersionGoldenStorage, registerAt(t, a, node, nodeapi.VersionGoldenStorage))

		if err := a.MarkGoldenCopy(ctx, g.ID, node, workspace.CopyPresent); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := a.RegisterNode(ctx, alloc.NodeRegistration{Name: movedHost, Incarnation: "docker-now",
		Provider: config.ProviderDocker, VCPU: 8, Memory: 16 * config.GiB,
		WireMin: 12, WireMax: nodeapi.Version, WireVersion: nodeapi.Version}); err != nil {
		t.Fatalf("register the host on another provider: %v", err)
	}

	refused := func(node, reason, says string) {
		t.Helper()

		if err := a.ForgetGoldenCopy(ctx, g.ID, node, "ops", reason); !errors.Is(err, alloc.ErrWorkspaceRefused) ||
			!strings.Contains(err.Error(), says) {
			t.Fatalf("forgetting the copy on %s: %v, want refused saying %q", node, err, says)
		}
	}

	refused(movedHost, "deleted", "not removing")

	if err := a.RetireGolden(ctx, g.ID); err != nil {
		t.Fatalf("RetireGolden: %v", err)
	}

	refused(movedHost, "deleted", "not removing")

	if err := a.BeginGoldenRemoval(ctx, g.ID); err != nil {
		t.Fatalf("BeginGoldenRemoval: %v", err)
	}

	refused(movedHost, " ", "who and why")
	refused(other, "deleted", "removes the copy itself")
	refused("fc-never", "deleted", "no copy on fc-never")

	if g, err = a.Golden(ctx, g.ID); err != nil {
		t.Fatalf("Golden: %v", err)
	}

	c, err := New(a, wire, &config.WorkspacesConfig{MaxVCPU: 4, MaxMemory: 8 * config.GiB}, netDeployment,
		slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	if err := c.remove(ctx, g); err == nil || !strings.Contains(err.Error(), "goldens forget-copy "+g.ID+" --node "+
		movedHost) || !strings.Contains(err.Error(), "delete the snapshot "+g.Snapshot+" there") {
		t.Fatalf("remove with a copy on a moved host: %v, want what to delete and run", err)
	}

	// THE MOVED HOST IS ASKED FOR NOTHING, and every other only as the process read, on the golden's provider: one
	// that registered on another meanwhile may answer done having removed nothing.
	fence := nodeplane.WorkspaceDispatch{Incarnation: netHolder, Provider: config.ProviderFirecracker}
	if want := map[string]nodeplane.WorkspaceDispatch{netHost: fence, other: fence}; g.Provider != fence.Provider ||
		!maps.Equal(wire.removals, want) {
		t.Fatalf("asked to remove a copy: %v, want %v", wire.removals, want)
	}

	if want := []config.ProviderKind{g.Provider, g.Provider}; !slices.Equal(wire.removalOf, want) {
		t.Fatalf("the removals named %v to their nodes, want %v", wire.removalOf, want)
	}

	copies, err := a.GoldenCopies(ctx, g.ID)
	if err != nil {
		t.Fatal(err)
	}

	if copies[movedHost] == workspace.CopyRemoved || copies[other] != workspace.CopyRemoved ||
		copies[netHost] != workspace.CopyRemoved {
		t.Fatalf("the copies are %v, want every one but %s's removed", copies, movedHost)
	}

	if err := a.ForgetGoldenCopy(ctx, g.ID, movedHost, "ops", "deleted by hand"); err != nil {
		t.Fatalf("ForgetGoldenCopy: %v", err)
	}

	refused(movedHost, "deleted", "left to forget")

	// A REMOVAL PROVED A MOMENT AFTER KEEPS WHO SAID IT WAS GONE.
	if err := a.MarkGoldenCopy(ctx, g.ID, movedHost, workspace.CopyRemoved); err != nil {
		t.Fatal(err)
	}

	if err := db.View(ctx, func(tx state.Querier) error {
		rows, err := state.ReadQueries(tx).ListGoldenCopies(ctx, g.ID)
		if err != nil {
			return err
		}

		kept := false
		for i := range rows {
			r := &rows[i]
			kept = kept || r.Node == movedHost && r.State == string(workspace.CopyRemoved) &&
				r.ForgottenBy == "ops" && r.ForgottenReason == "deleted by hand"
		}

		if !kept {
			t.Errorf("the copies are %+v, want %s's removed, forgotten by ops as deleted by hand", rows, movedHost)
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := c.remove(ctx, g); err != nil {
		t.Fatalf("remove once the copy is forgotten: %v", err)
	}

	if got, err := a.Golden(ctx, g.ID); err != nil || got.State != workspace.GoldenRemoved {
		t.Fatalf("once every copy is gone the golden is %s (%v), want removed", got.State, err)
	}
}
