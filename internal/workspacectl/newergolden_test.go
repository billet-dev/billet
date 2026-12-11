package workspacectl

import (
	"testing"

	"github.com/billet-dev/billet/internal/workspace"
)

// A WORKSPACE RESTORED FROM AN OLDER GOLDEN IS TOLD OF ITS REPOSITORY'S NEWEST (#1588), and one
// restored from the newest is told nothing.
func TestAWorkspaceIsToldOfItsRepositorysNewerGolden(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)

	first := h.publish(t, nil)

	ws, err := h.create(t, "first", first.ID, nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if g, _, err := h.req.NewerGolden(t.Context(), ws); err != nil || g != nil {
		t.Fatalf("a workspace of the newest golden was told of %+v, %v", g, err)
	}

	second := h.publish(t, nil)

	g, fromBase, err := h.req.NewerGolden(t.Context(), ws)
	if err != nil || g == nil || g.ID != second.ID || fromBase {
		t.Fatalf("NewerGolden = %+v, %v, %v; want %s, not from the base", g, fromBase, err, second.ID)
	}

	// A WORKSPACE OF THE NEWEST, made after it, is told nothing.
	later, err := h.create(t, "later", second.ID, nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if g, _, err := h.req.NewerGolden(t.Context(), later); err != nil || g != nil {
		t.Fatalf("a workspace of the newest golden was told of %+v, %v", g, err)
	}

	// ANOTHER REPOSITORY'S GOLDEN IS NOT THIS ONE'S, by GitHub's id.
	other := ws
	other.RepositoryID++

	if g, _, err := h.req.NewerGolden(t.Context(), other); err != nil || g != nil {
		t.Fatalf("a workspace of another repository was told of %+v, %v", g, err)
	}
}

// A WORKSPACE FROM THE DEPLOYMENT'S BASE GOLDEN IS TOLD ITS REPOSITORY HAS A GOLDEN OF ITS OWN
// once one is published.
func TestAWorkspaceFromTheBaseIsToldOfItsRepositorysOwnGolden(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.cfg.BaseImage = netImage

	base := h.publishBase(t)

	ws, err := h.create(t, "from-base", "", nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if ws.GoldenID != base.ID {
		t.Fatalf("the workspace started from %s, not the base %s", ws.GoldenID, base.ID)
	}

	if g, _, err := h.req.NewerGolden(t.Context(), ws); err != nil || g != nil {
		t.Fatalf("with no golden of its own, it was told of %+v, %v", g, err)
	}

	own := h.publish(t, nil)

	g, fromBase, err := h.req.NewerGolden(t.Context(), ws)
	if err != nil || g == nil || g.ID != own.ID || !fromBase {
		t.Fatalf("NewerGolden = %+v, %v, %v; want %s, from the base", g, fromBase, err, own.ID)
	}

	if g.Kind != workspace.GoldenRepository {
		t.Fatalf("the newer golden is a %s golden", g.Kind)
	}
}

// A WORKSPACE OF A GOLDEN PUBLISHED AFTER THE NEWEST, retired since, is told nothing: what it was
// restored from is newer; and a repository by another name is not this one, whatever its id.
func TestANewerGoldenIsNeverOlderOrAnothers(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)

	h.publish(t, nil)
	later := h.publish(t, nil)

	ws, err := h.create(t, "later", later.ID, nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if err := h.a.RetireGolden(t.Context(), later.ID); err != nil {
		t.Fatal(err)
	}

	if g, _, err := h.req.NewerGolden(t.Context(), ws); err != nil || g != nil {
		t.Fatalf("a workspace of a golden newer than the newest was told of %+v, %v", g, err)
	}

	renamed := ws
	renamed.Repository = "acme/elsewhere"

	h.publish(t, nil)

	if g, _, err := h.req.NewerGolden(t.Context(), renamed); err != nil || g != nil {
		t.Fatalf("a workspace of another name was told of %+v, %v", g, err)
	}
}
