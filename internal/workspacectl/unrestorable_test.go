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
// newest first, failed ones among them.
func (h *rebuildHarness) rebuildsOf(t *testing.T, golden string) []workspace.Golden {
	t.Helper()

	all, err := h.a.Goldens(t.Context(), true, alloc.MaxRebuildsRead)
	if err != nil {
		t.Fatalf("Goldens: %v", err)
	}

	var out []workspace.Golden

	for i := range all {
		if of, ok := workspace.UnrestorableRebuildOf(all[i].RequestedBy); ok && of == golden {
			out = append(out, all[i])
		}
	}

	return out
}

// buildingOf is every golden of scope building now, whoever asked for it.
func (h *rebuildHarness) buildingOf(t *testing.T, scope string) []workspace.Golden {
	t.Helper()

	all, err := h.a.Goldens(t.Context(), true, alloc.MaxRebuildsRead)
	if err != nil {
		t.Fatalf("Goldens: %v", err)
	}

	var out []workspace.Golden

	for i := range all {
		if all[i].Scope == scope && all[i].State == workspace.GoldenBuilding {
			out = append(out, all[i])
		}
	}

	return out
}

// lastRef is the ref the repository's declaration was last read at; "" is its default branch.
func (h *rebuildHarness) lastRef(t *testing.T) string {
	t.Helper()

	h.access.mu.Lock()
	defer h.access.mu.Unlock()

	if len(h.access.refs) == 0 {
		t.Fatal("the declaration was never read")
	}

	return h.access.refs[len(h.access.refs)-1]
}

// askedAt is when g was asked, by the ledger's clock.
func askedAt(t *testing.T, g workspace.Golden) time.Time {
	t.Helper()

	at, err := time.Parse(time.RFC3339Nano, g.CreatedAt)
	if err != nil {
		t.Fatalf("golden %s was asked at %q: %v", g.ID, g.CreatedAt, err)
	}

	return at
}

// A REPOSITORY'S GOLDEN NO HOST CAN RESTORE IS REBUILT BY ITSELF (#1928), with rebuilds off: only once
// its host said another fingerprint, at its default branch's head, with its image and shape, once
// while it builds, and the golden it replaced retired only once the rebuild is published. A rebuild its
// host calls another's too is not rebuilt in turn until six hours after its scope's last was asked.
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

	if ref := h.lastRef(t); ref != "" {
		t.Fatalf("the rebuild read its declaration at %q, want its default branch", ref)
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

	// PUBLISHED: the golden it replaced is retired. ITS HOST CALLS IT ANOTHER'S TOO, and its scope's
	// rebuild was asked within six hours, so it is not rebuilt in turn.
	h.carried(t, r.ID, true)
	h.pass(t)

	if st := goldenState(t, h, h.golden.ID); st != workspace.GoldenRetired {
		t.Fatalf("the replaced golden is %s, want retired", st)
	}

	if st := goldenState(t, h, r.ID); st != workspace.GoldenPublished {
		t.Fatalf("the rebuild is %s, want published", st)
	}

	h.advance(askedAt(t, r).Add(6*time.Hour - time.Second).Sub(h.clock()))
	h.pass(t)

	if n := len(h.rebuildsOf(t, r.ID)); n != 0 {
		t.Fatalf("a rebuild its host calls another's was rebuilt %d times within six hours of its scope's last", n)
	}

	h.advance(time.Second)
	h.pass(t)

	if n := len(h.rebuildsOf(t, r.ID)); n != 1 {
		t.Fatalf("six hours on, the rebuild no host restores was asked %d rebuilds, want one", n)
	}
}

// A REBUILD THAT FAILED LEAVES THE GOLDEN PUBLISHED, SAID WITH WHAT IT SAID, and is asked again only
// once its bound has passed since it was asked, counted from the ledger: a loop started again holds it
// too.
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

	// A LOOP STARTED AGAIN, which remembers nothing of its own.
	restarted, err := NewRebuilds(h.a, h.cfg, h.changes, nil, WithRebuildClock(h.clock))
	if err != nil {
		t.Fatalf("NewRebuilds: %v", err)
	}

	if err := restarted.Pass(t.Context()); err != nil {
		t.Fatalf("Pass: %v", err)
	}

	if n := len(h.rebuildsOf(t, h.golden.ID)); n != 1 {
		t.Fatalf("a rebuild that failed an hour ago was asked again: %d rebuilds", n)
	}

	if st := goldenState(t, h, h.golden.ID); st != workspace.GoldenPublished {
		t.Fatalf("a golden whose rebuild failed is %s, want published", st)
	}

	said := func(want string, state workspace.GoldenState, detail string) {
		t.Helper()

		unplaceable, err := h.a.UnplaceableGoldens(t.Context())
		if err != nil {
			t.Fatalf("UnplaceableGoldens: %v", err)
		}

		i := slices.IndexFunc(unplaceable, func(u alloc.GoldenUnplaceable) bool { return u.Golden.ID == h.golden.ID })
		if i < 0 {
			t.Fatalf("status names %+v, not the golden", unplaceable)
		}

		if r := unplaceable[i].Rebuild; r == nil || r.ID != want || r.State != state || r.Detail != detail {
			t.Fatalf("status says its rebuild is %+v, want %s %s saying %q", r, want, state, detail)
		}
	}

	said(first[0].ID, workspace.GoldenFailed, "its guest refused at its hold: build")

	h.advance(askedAt(t, first[0]).Add(6 * time.Hour).Sub(h.clock()))
	h.pass(t)

	again := h.rebuildsOf(t, h.golden.ID)
	if len(again) != 2 {
		t.Fatalf("six hours on, the golden was asked %d rebuilds, want a second", len(again))
	}

	// THE NEWEST IS SAID.
	said(again[0].ID, workspace.GoldenBuilding, "")
}

// THE BASE GOLDEN IS REBUILT THE SAME WAY, at its image, and the deployment's cap holds a second
// rebuild while the first builds, across passes, until it has settled.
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

	// BOTH ON ONE IMAGE, so the host's word loses both; the repository's is judged first.
	h.declaresAt(optedIn, rebuildHead)
	h.hostSays(t, base, "sha256:another")
	h.pass(t)

	repository := h.rebuildsOf(t, h.golden.ID)
	if len(repository) != 1 || len(h.rebuildsOf(t, base.ID)) != 0 {
		t.Fatalf("the first pass asked %d and %d rebuilds, want the repository's alone within the cap",
			len(repository), len(h.rebuildsOf(t, base.ID)))
	}

	// STILL BUILDING A PASS LATER, so the base golden still waits.
	h.advance(config.DefaultGoldenPoll)
	h.pass(t)

	if n := len(h.rebuildsOf(t, base.ID)); n != 0 {
		t.Fatalf("a pass while a rebuild built asked %d of the base golden past the cap", n)
	}

	h.carried(t, repository[0].ID, false)
	h.advance(config.DefaultGoldenPoll)
	h.pass(t)

	ofBase := h.rebuildsOf(t, base.ID)
	if len(ofBase) != 1 || ofBase[0].Kind != workspace.GoldenBase || ofBase[0].Image != netImage ||
		ofBase[0].Scope != workspace.BaseScope(netImage) || ofBase[0].VCPU != base.VCPU ||
		ofBase[0].State != workspace.GoldenBuilding || !askedAt(t, ofBase[0]).Equal(h.clock()) {
		t.Fatalf("once the cap was free, the base golden's rebuild is %+v", ofBase)
	}
}

// A BUILD OF ITS SCOPE THAT BUILDS HOLDS IT: an operator's, which is not counted against the cap, and
// which a create starts from once published. Once it failed, the golden is rebuilt.
func TestAGoldenIsNotRebuiltWhileABuildOfItsScopeBuilds(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{})
	h.declaresAt(optedIn, rebuildHead)

	operators, err := h.req.BuildGolden(t.Context(), alloc.GoldenBuildRequest{Scope: netRepository, Image: netImage,
		VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "operator test"}, DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	h.hostSays(t, h.golden, "sha256:another")
	reads := h.access.read.Load()
	h.pass(t)

	if n := len(h.rebuildsOf(t, h.golden.ID)); n != 0 {
		t.Fatalf("a golden whose scope builds was asked %d rebuilds", n)
	}

	if n := h.access.read.Load(); n != reads {
		t.Fatalf("GitHub was read %d times for a rebuild held by its scope's build", n-reads)
	}

	h.carried(t, operators.ID, false)
	h.pass(t)

	if n := len(h.rebuildsOf(t, h.golden.ID)); n != 1 {
		t.Fatalf("once its scope's build failed, the golden was asked %d rebuilds, want one", n)
	}
}

// A REBUILD A LATER BUILD OF ITS SCOPE WAS PUBLISHED BEFORE IS RETIRED WITH THE GOLDEN IT REPLACED: the
// later choice stays the newest.
func TestARebuildAnOperatorsLaterBuildSupersedesIsRetired(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{})
	h.declaresAt(optedIn, rebuildHead)
	h.hostSays(t, h.golden, "sha256:another")
	h.pass(t)

	rebuild := h.rebuildsOf(t, h.golden.ID)
	if len(rebuild) != 1 {
		t.Fatalf("a golden no host restores was asked %d rebuilds, want one", len(rebuild))
	}

	h.advance(time.Minute)

	operators, err := h.req.BuildGolden(t.Context(), alloc.GoldenBuildRequest{Scope: netRepository, Image: netImage,
		VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "operator test"}, DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	h.carried(t, operators.ID, true)
	h.advance(time.Minute)
	h.carried(t, rebuild[0].ID, true)
	h.hostSays(t, h.golden, netFingerprint)
	h.pass(t)

	for id, want := range map[string]workspace.GoldenState{
		h.golden.ID: workspace.GoldenRetired, rebuild[0].ID: workspace.GoldenRetired, operators.ID: workspace.GoldenPublished,
	} {
		if st := goldenState(t, h, id); st != want {
			t.Errorf("golden %s is %s, want %s", id, st, want)
		}
	}
}

// A REPOSITORY THE REBUILD LOOP OWES A REBUILD IS ONE BUILD OF ITS SCOPE, never two, whatever room
// the cap leaves: the rebuild of its golden no host could restore, asked first, is waited for, and the
// owed one is dropped once that is the newest, owing nothing it already holds.
func TestAnOwedRebuildAndAnUnrestorableGoldenBuildOnce(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true, MaxConcurrentBuilds: 2})
	h.changes.answers(rebuildHead, false, "package-lock.json")
	h.declaresAt(optedIn, rebuildHead)
	h.hostSays(t, h.golden, "sha256:another")
	h.pass(t)

	if n := len(h.buildingOf(t, netRepository)); n != 1 {
		t.Fatalf("a pass asked %d builds of one scope, want one", n)
	}

	rebuild := h.rebuildsOf(t, h.golden.ID)
	if len(rebuild) != 1 {
		t.Fatalf("the golden no host restores was asked %d rebuilds, want the one", len(rebuild))
	}

	if row := h.row(t); row.BuildingGolden != "" || row.QueuedCommit != rebuildHead {
		t.Fatalf("the owed rebuild is %+v, want owed and not building", row)
	}

	h.advance(config.DefaultGoldenPoll)
	h.pass(t)

	if n := len(h.buildingOf(t, netRepository)); n != 1 {
		t.Fatalf("a pass later %d builds of one scope build, want one", n)
	}

	h.carried(t, rebuild[0].ID, true)
	h.hostSays(t, h.golden, netFingerprint)
	h.advance(config.DefaultGoldenPoll)
	h.pass(t)
	h.advance(config.DefaultGoldenPoll)
	h.pass(t)

	if row := h.row(t); row.QueuedCommit != "" || row.BuildingGolden != "" {
		t.Fatalf("once the rebuild is the newest, the owed rebuild is %+v, want dropped", row)
	}

	if n := len(h.buildingOf(t, netRepository)); n != 0 {
		t.Fatalf("once the rebuild is the newest, %d builds of its scope were asked", n)
	}
}

// A REBUILD THE LOOP ONLY OWES DOES NOT HOLD A GOLDEN NO HOST CAN RESTORE: with rebuilds off it would
// never be asked, so the golden is rebuilt.
func TestAnOwedRebuildWithRebuildsOffHoldsNothing(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{})
	h.declaresAt(optedIn, rebuildHead)

	if _, err := h.a.QueueGoldenRebuild(t.Context(), netRepoID, netRepository, rebuildHead,
		workspace.RebuildChanged, h.golden.ID); err != nil {
		t.Fatalf("QueueGoldenRebuild: %v", err)
	}

	if row := h.row(t); row.QueuedCommit != rebuildHead {
		t.Fatalf("the row is %+v, want owed", row)
	}

	h.hostSays(t, h.golden, "sha256:another")
	h.pass(t)

	if n := len(h.rebuildsOf(t, h.golden.ID)); n != 1 {
		t.Fatalf("a golden whose rebuild is only owed was asked %d rebuilds, want one", n)
	}
}

// A REBUILD THE LOOP BUILDS HOLDS IT, as any build of its scope does: that rebuild, at the same default
// branch, answers it.
func TestARebuildTheLoopBuildsHoldsIt(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true, MaxConcurrentBuilds: 2})
	h.changes.answers(rebuildHead, false, "package-lock.json")
	h.declaresAt(optedIn, rebuildHead)
	h.pass(t)

	if row := h.row(t); row.BuildingGolden == "" {
		t.Fatalf("the loop's rebuild is %+v, want building", row)
	}

	h.hostSays(t, h.golden, "sha256:another")
	h.advance(config.DefaultGoldenPoll)
	h.pass(t)

	if n := len(h.rebuildsOf(t, h.golden.ID)); n != 0 {
		t.Fatalf("a golden the loop's rebuild builds for was asked %d rebuilds", n)
	}
}

// A REBUILD ITS ADMISSION REFUSES BUILDS NOTHING, leaves the golden published, and is not asked again
// before its bound, even once it would be admitted.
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

	if until := h.r.unrestorableWaits[h.golden.ID]; !until.Equal(h.clock().Add(6 * time.Hour)) {
		t.Fatalf("a refused rebuild is asked again at %v, want six hours past %v", until, h.clock())
	}

	h.cfg.GoldenImages = []string{netImage, netAlias}
	h.advance(time.Minute)
	h.pass(t)

	if n := len(h.rebuildsOf(t, h.golden.ID)); n != 0 {
		t.Fatalf("a refused rebuild was asked again within its bound: %d", n)
	}

	h.advance(6 * time.Hour)
	h.pass(t)

	if n := len(h.rebuildsOf(t, h.golden.ID)); n != 1 {
		t.Fatalf("past its bound, the golden was asked %d rebuilds, want one", n)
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

// A REBUILD PUBLISHED BEFORE A LATER BUILD OF ITS SCOPE IS KEPT, as any golden is: the later one is its
// scope's newest already, and nothing published since retires a golden.
func TestARebuildPublishedFirstIsKept(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{})
	h.declaresAt(optedIn, rebuildHead)
	h.hostSays(t, h.golden, "sha256:another")
	h.pass(t)

	rebuild := h.rebuildsOf(t, h.golden.ID)
	if len(rebuild) != 1 {
		t.Fatalf("a golden no host restores was asked %d rebuilds, want one", len(rebuild))
	}

	h.advance(time.Minute)

	operators, err := h.req.BuildGolden(t.Context(), alloc.GoldenBuildRequest{Scope: netRepository, Image: netImage,
		VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "operator test"}, DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	h.carried(t, rebuild[0].ID, true)
	h.hostSays(t, h.golden, netFingerprint)
	h.pass(t)

	h.advance(time.Minute)
	h.carried(t, operators.ID, true)
	h.pass(t)

	for id, want := range map[string]workspace.GoldenState{
		h.golden.ID: workspace.GoldenRetired, rebuild[0].ID: workspace.GoldenPublished, operators.ID: workspace.GoldenPublished,
	} {
		if st := goldenState(t, h, id); st != want {
			t.Errorf("golden %s is %s, want %s", id, st, want)
		}
	}
}

// ONE PASS ASKS AS MANY REBUILDS AS THE CAP LEAVES ROOM FOR, each counted once.
func TestOnePassAsksWhatTheCapLeavesRoomFor(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{MaxConcurrentBuilds: 2})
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
	h.declaresAt(optedIn, rebuildHead)
	h.hostSays(t, h.golden, "sha256:another")
	h.pass(t)

	if repository, base := len(h.rebuildsOf(t, h.golden.ID)), len(h.rebuildsOf(t, built.ID)); repository != 1 ||
		base != 1 {
		t.Fatalf("a pass under a cap of two asked %d and %d rebuilds, want one of each", repository, base)
	}
}
