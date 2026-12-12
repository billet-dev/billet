package workspacectl

import (
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// hostSays records the harness's host's fingerprint for g as fingerprint, under its current
// registration.
func (h *rebuildHarness) hostSays(t *testing.T, g workspace.Golden, fingerprint string) {
	t.Helper()

	if err := h.a.RecordNodeFingerprint(t.Context(), netHost, h.epoch, g.FingerprintKey(), fingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}
}

// rebuildsOf is every rebuild the control plane asked of golden because no host could restore it,
// newest first.
func (h *rebuildHarness) rebuildsOf(t *testing.T, golden string) []workspace.Golden {
	t.Helper()

	all, err := h.a.Goldens(t.Context(), true, alloc.MaxRebuildsRead)
	if err != nil {
		t.Fatalf("Goldens: %v", err)
	}

	var out []workspace.Golden

	for _, g := range all {
		if of, ok := workspace.UnrestorableRebuildOf(g.RequestedBy); ok && of == golden {
			out = append(out, g)
		}
	}

	return out
}

// A REPOSITORY'S GOLDEN NO HOST CAN RESTORE IS REBUILT BY ITSELF (#1928), with rebuilds off: only once
// its host said another fingerprint, at its default branch's head, with its image and shape, once
// while it builds, and the golden it replaced retired only once the rebuild is published.
func TestAGoldenNoHostRestoresIsRebuiltAndRetiredOnceItsRebuildPublishes(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{})
	h.declaresAt(optedIn, rebuildHead)

	// ITS HOST STILL RESTORES IT: nothing is asked.
	h.pass(t)

	if got := h.rebuildsOf(t, h.golden.ID); len(got) != 0 {
		t.Fatalf("a golden its host restores was rebuilt: %v", got)
	}

	h.hostSays(t, h.golden, "sha256:another")
	h.pass(t)

	got := h.rebuildsOf(t, h.golden.ID)
	if len(got) != 1 {
		t.Fatalf("a golden no host restores was asked %d rebuilds, want one", len(got))
	}

	r := got[0]
	if r.Kind != workspace.GoldenRepository || r.Scope != h.golden.Scope || r.RepositoryID != h.golden.RepositoryID ||
		r.Image != h.golden.Image || r.VCPU != h.golden.VCPU || r.Memory != h.golden.Memory ||
		r.ApplicationCommit != rebuildHead || r.State != workspace.GoldenBuilding {
		t.Fatalf("the rebuild was asked as %+v", r)
	}

	// ONCE WHILE IT BUILDS, and the golden it replaces stays published meanwhile.
	h.advance(time.Minute)
	h.pass(t)

	if n := len(h.rebuildsOf(t, h.golden.ID)); n != 1 {
		t.Fatalf("a pass while the rebuild built asked %d rebuilds, want the one", n)
	}

	if st := goldenState(t, h, h.golden.ID); st != workspace.GoldenPublished {
		t.Fatalf("the golden is %s while its rebuild builds, want published", st)
	}

	// PUBLISHED, ON THE HOST'S BUILD: the golden it replaced is retired, and nothing more is asked.
	h.carried(t, r.ID, true)
	h.hostSays(t, h.golden, netFingerprint)
	h.pass(t)

	if st := goldenState(t, h, h.golden.ID); st != workspace.GoldenRetired {
		t.Fatalf("the replaced golden is %s, want retired", st)
	}

	if st := goldenState(t, h, r.ID); st != workspace.GoldenPublished {
		t.Fatalf("the rebuild is %s, want published", st)
	}

	if n := len(h.rebuildsOf(t, r.ID)); n != 0 {
		t.Fatalf("the published rebuild was itself asked %d rebuilds", n)
	}
}

// A REBUILD THAT FAILED LEAVES THE GOLDEN PUBLISHED, SAID WITH WHAT IT SAID, and is asked again only
// once its bound has passed since it was asked, counted from the ledger.
func TestAFailedRebuildLeavesTheGoldenSaidAndWaitsItsBound(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{})
	h.declaresAt(optedIn, rebuildHead)
	h.hostSays(t, h.golden, "sha256:another")
	h.pass(t)

	first := h.rebuildsOf(t, h.golden.ID)
	if len(first) != 1 {
		t.Fatalf("a golden no host restores was asked %d rebuilds, want one", len(first))
	}

	h.carried(t, first[0].ID, false)
	h.advance(time.Hour)
	h.pass(t)

	if n := len(h.rebuildsOf(t, h.golden.ID)); n != 1 {
		t.Fatalf("a rebuild that failed an hour ago was asked again: %d rebuilds", n)
	}

	if st := goldenState(t, h, h.golden.ID); st != workspace.GoldenPublished {
		t.Fatalf("a golden whose rebuild failed is %s, want published", st)
	}

	unplaceable, err := h.a.UnplaceableGoldens(t.Context())
	if err != nil {
		t.Fatalf("UnplaceableGoldens: %v", err)
	}

	i := slices.IndexFunc(unplaceable, func(u alloc.GoldenUnplaceable) bool { return u.Golden.ID == h.golden.ID })
	if i < 0 || unplaceable[i].Rebuild == nil || unplaceable[i].Rebuild.ID != first[0].ID ||
		unplaceable[i].Rebuild.State != workspace.GoldenFailed || unplaceable[i].Rebuild.Detail == "" {
		t.Fatalf("status reads %+v (its rebuild %+v), want the golden with its failed rebuild and what it said",
			unplaceable, unplaceable[i].Rebuild)
	}

	h.advance(unrestorableEvery)
	h.pass(t)

	if n := len(h.rebuildsOf(t, h.golden.ID)); n != 2 {
		t.Fatalf("past its bound, the golden was asked %d rebuilds, want a second", n)
	}
}

// THE BASE GOLDEN IS REBUILT THE SAME WAY, at its image, and the deployment's cap holds a second
// rebuild until the first has settled.
func TestTheBaseGoldenIsRebuiltWithinTheCap(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{})
	h.cfg.BaseImage = netImage

	admitted, err := AdmitBaseGolden(h.cfg, alloc.GoldenBuildRequest{Image: netImage, VCPU: 2,
		Memory: 4 * config.GiB, RequestedBy: "test"})
	if err != nil {
		t.Fatalf("AdmitBaseGolden: %v", err)
	}

	built, _, err := h.a.RequestGoldenBuild(t.Context(), admitted)
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	h.carried(t, built.ID, true)

	base, err := h.a.Golden(t.Context(), built.ID)
	if err != nil {
		t.Fatal(err)
	}

	// BOTH ON ONE IMAGE, so the host's word loses both; one rebuild at a time.
	h.declaresAt(optedIn, rebuildHead)
	h.hostSays(t, base, "sha256:another")
	h.pass(t)

	repository, ofBase := h.rebuildsOf(t, h.golden.ID), h.rebuildsOf(t, base.ID)
	if len(repository)+len(ofBase) != 1 {
		t.Fatalf("the first pass asked %d and %d rebuilds, want one within the cap", len(repository), len(ofBase))
	}

	if len(repository) == 1 {
		h.carried(t, repository[0].ID, false)
	} else {
		h.carried(t, ofBase[0].ID, false)
	}

	h.advance(config.DefaultGoldenPoll)
	h.pass(t)

	ofBase = h.rebuildsOf(t, base.ID)
	if len(ofBase) != 1 || ofBase[0].Kind != workspace.GoldenBase || ofBase[0].Image != netImage ||
		ofBase[0].Scope != workspace.BaseScope(netImage) || ofBase[0].VCPU != base.VCPU {
		t.Fatalf("once the cap was free, the base golden's rebuild is %+v", ofBase)
	}
}

// A REBUILD ITS ADMISSION REFUSES BUILDS NOTHING, leaves the golden published, and is not asked again
// before its bound.
func TestARefusedRebuildBuildsNothingAndWaitsItsBound(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{})
	h.declaresAt(optedIn, rebuildHead)
	h.cfg.GoldenImages = []string{netAlias}
	h.hostSays(t, h.golden, "sha256:another")
	h.pass(t)

	if n := len(h.rebuildsOf(t, h.golden.ID)); n != 0 {
		t.Fatalf("a refused rebuild built %d goldens", n)
	}

	if st := goldenState(t, h, h.golden.ID); st != workspace.GoldenPublished {
		t.Fatalf("a golden whose rebuild was refused is %s, want published", st)
	}

	if until := h.r.unrestorableWaits[h.golden.ID]; !until.Equal(h.clock().Add(unrestorableEvery)) {
		t.Fatalf("a refused rebuild is asked again at %v, want its bound past %v", until, h.clock())
	}
}

// ONLY WHAT A CREATE WOULD START FROM IS JUDGED: each repository's newest, and the newest base golden
// of the configured image; never an older golden, a retired one, another image's base golden, a
// browser's or a runner's.
func TestOnlyWhatACreateStartsFromIsJudged(t *testing.T) {
	t.Parallel()

	r := &Rebuilds{cfg: &config.WorkspacesConfig{BaseImage: netImage}}

	published := []workspace.Golden{
		{ID: "repo-old", Kind: workspace.GoldenRepository, RepositoryID: 1, PublishedAt: "2026-12-01T00:00:00Z"},
		{ID: "repo-new", Kind: workspace.GoldenRepository, RepositoryID: 1, PublishedAt: "2026-12-02T00:00:00Z"},
		{ID: "other-repo", Kind: workspace.GoldenRepository, RepositoryID: 2, PublishedAt: "2026-12-01T00:00:00Z"},
		{ID: "retired-newest", Kind: workspace.GoldenRepository, RepositoryID: 3, PublishedAt: "2026-12-03T00:00:00Z"},
		{ID: "kept", Kind: workspace.GoldenRepository, RepositoryID: 3, PublishedAt: "2026-12-01T00:00:00Z"},
		{ID: "base", Kind: workspace.GoldenBase, Image: netImage, Scope: workspace.BaseScope(netImage),
			PublishedAt: "2026-12-01T00:00:00Z"},
		{ID: "another-base", Kind: workspace.GoldenBase, Image: netAlias, Scope: workspace.BaseScope(netAlias),
			PublishedAt: "2026-12-04T00:00:00Z"},
		{ID: "browser", Kind: workspace.GoldenBrowser, PublishedAt: "2026-12-01T00:00:00Z"},
		{ID: "runner", Kind: workspace.GoldenRunner, PublishedAt: "2026-12-01T00:00:00Z"},
	}

	got, err := r.createsStartFrom(published, map[string]bool{"retired-newest": true})
	if err != nil {
		t.Fatalf("createsStartFrom: %v", err)
	}

	var ids []string
	for _, g := range got {
		ids = append(ids, g.ID)
	}

	slices.Sort(ids)

	if want := []string{"base", "kept", "other-repo", "repo-new"}; !slices.Equal(ids, want) {
		t.Fatalf("judged %v, want %v", ids, want)
	}
}
