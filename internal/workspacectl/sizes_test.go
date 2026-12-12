package workspacectl

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/workspace"
)

// sizedGolden is a published golden of acme/web of vcpu and memory, published at at, recording sizes.
func sizedGolden(t *testing.T, id string, vcpu int, memory config.ByteSize, at string, sizes goldenspec.Sizes,
) *workspace.Golden {
	t.Helper()

	g := &workspace.Golden{ID: id, Kind: workspace.GoldenRepository, Scope: "acme/web", RepositoryID: 7777,
		VCPU: vcpu, Memory: memory, State: workspace.GoldenPublished, PublishedAt: at}
	if sizes != nil {
		raw, err := sizes.Encode()
		if err != nil {
			t.Fatal(err)
		}
		g.Sizes, g.Application = string(raw), "{}"
	}

	return g
}

var smallLarge = goldenspec.Sizes{{Name: "small", VCPU: 2, Memory: 4 * config.GiB},
	{Name: "large", VCPU: 8, Memory: 16 * config.GiB}}

// A CREATE TAKES THE SIZE IT NAMES, OR THE FIRST DECLARED SIZE THAT HAS A GOLDEN (#519), each size's
// newest; a size not declared, or declared with no golden, is refused, never another size; a recovery's
// shape is its lineage's newest; a repository that declares none takes its newest, as before sizes.
func TestACreateTakesTheSizeItNames(t *testing.T) {
	t.Parallel()

	var own ownGoldens
	for _, g := range []*workspace.Golden{
		sizedGolden(t, "small-old", 2, 4*config.GiB, "2026-12-01T00:00:00Z", smallLarge),
		sizedGolden(t, "large-new", 8, 16*config.GiB, "2026-12-03T00:00:00Z", smallLarge),
		sizedGolden(t, "small-new", 2, 4*config.GiB, "2026-12-02T00:00:00Z", smallLarge),
	} {
		if err := own.offer(g); err != nil {
			t.Fatal(err)
		}
	}

	for name, tc := range map[string]struct {
		want sizeWant
		id   string
	}{
		"large named":       {sizeWant{Name: "large"}, "large-new"},
		"small named":       {sizeWant{Name: "small"}, "small-new"},
		"none named, first": {sizeWant{}, "small-new"},
		"a shape":           {sizeWant{VCPU: 8, Memory: 16 * config.GiB}, "large-new"},
	} {
		g, err := own.choose("acme/web", tc.want)
		if err != nil || g == nil || g.ID != tc.id {
			t.Errorf("%s: %+v, %v; want %s", name, g, err, tc.id)
		}
	}

	if _, err := own.choose("acme/web", sizeWant{Name: "medium"}); !errors.Is(err, ErrNoGolden) ||
		!strings.Contains(err.Error(), "small, large") {
		t.Errorf("a size not declared: %v; want refused naming the sizes", err)
	}

	// A DECLARED SIZE WITH NO GOLDEN is refused when named, and passed over when none is named.
	var partial ownGoldens
	threeSizes := append(goldenspec.Sizes{{Name: "tiny", VCPU: 1, Memory: 2 * config.GiB}}, smallLarge...)
	if err := partial.offer(sizedGolden(t, "large-only", 8, 16*config.GiB, "2026-12-03T00:00:00Z", threeSizes)); err != nil {
		t.Fatal(err)
	}
	if _, err := partial.choose("acme/web", sizeWant{Name: "tiny"}); !errors.Is(err, ErrNoGolden) ||
		!strings.Contains(err.Error(), "--size tiny") {
		t.Errorf("a declared size with no golden, named: %v; want refused naming how it is built", err)
	}
	if g, err := partial.choose("acme/web", sizeWant{}); err != nil || g == nil || g.ID != "large-only" {
		t.Errorf("none named, the first sizes with no golden: %+v, %v; want large-only", g, err)
	}

	// NONE DECLARED: the newest, whatever its shape, and a size named is refused.
	var plain ownGoldens
	for _, g := range []*workspace.Golden{
		sizedGolden(t, "older", 2, 4*config.GiB, "2026-12-01T00:00:00Z", nil),
		sizedGolden(t, "newer", 4, 8*config.GiB, "2026-12-02T00:00:00Z", nil),
	} {
		if err := plain.offer(g); err != nil {
			t.Fatal(err)
		}
	}
	if g, err := plain.choose("acme/web", sizeWant{}); err != nil || g.ID != "newer" {
		t.Errorf("none declared: %+v, %v; want newer", g, err)
	}
	if _, err := plain.choose("acme/web", sizeWant{Name: "small"}); !errors.Is(err, ErrNoGolden) ||
		!strings.Contains(err.Error(), "declares no sizes") {
		t.Errorf("a size named where none is declared: %v", err)
	}

	// THE GOLDENS A CREATE COULD START FROM, and the one a rebuild works on next: each declared size's
	// newest, and of them the one published longest ago.
	starting, err := own.starting()
	if err != nil || len(starting) != 2 || starting[0].ID != "small-new" || starting[1].ID != "large-new" {
		t.Errorf("starting: %+v, %v; want small-new and large-new", starting, err)
	}
	if byPub, err := byPublication(&own); err != nil || len(byPub) != 2 || byPub[0].ID != "small-new" {
		t.Errorf("by publication: %+v, %v; want small-new first", byPub, err)
	}

	// BY PUBLICATION, NEVER BY THE DECLARATION'S ORDER.
	largeFirst := goldenspec.Sizes{smallLarge[1], smallLarge[0]}
	var reversed ownGoldens
	for _, g := range []*workspace.Golden{
		sizedGolden(t, "small-early", 2, 4*config.GiB, "2026-12-01T00:00:00Z", largeFirst),
		sizedGolden(t, "large-late", 8, 16*config.GiB, "2026-12-02T00:00:00Z", largeFirst),
	} {
		if err := reversed.offer(g); err != nil {
			t.Fatal(err)
		}
	}
	if byPub, err := byPublication(&reversed); err != nil || len(byPub) != 2 || byPub[0].ID != "small-early" {
		t.Errorf("by publication, declared large first: %+v, %v; want small-early first", byPub, err)
	}

	// A GOLDEN OF ITS IMAGE ALONE PUBLISHED SINCE says nothing of the sizes, which stay the declaration's.
	if err := own.offer(sizedGolden(t, "plain-newest", 2, 4*config.GiB, "2026-12-05T00:00:00Z", nil)); err != nil {
		t.Fatal(err)
	}
	if g, err := own.choose("acme/web", sizeWant{Name: "large"}); err != nil || g == nil || g.ID != "large-new" {
		t.Errorf("large named after a plain golden: %+v, %v; want large-new", g, err)
	}
	if name, err := own.NameOf(*sizedGolden(t, "x", 8, 16*config.GiB, "2026-12-01T00:00:00Z", nil)); err != nil ||
		name != "large" {
		t.Errorf("the name of a golden of large's shape: %q, %v; want large", name, err)
	}
}

// A WORKSPACE'S SHAPE IS KEPT WHERE ITS GOLDEN RECORDED SIZES OR ITS REPOSITORY DECLARES THEM NOW (#519),
// a golden built before sizes among them, and is any shape where neither, as before sizes.
func TestAWorkspacesShapeIsKeptWhereSizesAreDeclared(t *testing.T) {
	t.Parallel()

	// OF THE SECOND DECLARED SIZE'S SHAPE, so keeping it is never the first declared size's golden.
	legacy := sizedGolden(t, "legacy", 8, 16*config.GiB, "2026-12-01T00:00:00Z", nil)

	var declared ownGoldens
	for _, g := range []*workspace.Golden{legacy,
		sizedGolden(t, "small", 2, 4*config.GiB, "2026-12-03T00:00:00Z", smallLarge)} {
		if err := declared.offer(g); err != nil {
			t.Fatal(err)
		}
	}
	if g, err := declared.choose("acme/web", lineageOf(*legacy)); err != nil || g == nil || g.ID != "legacy" {
		t.Errorf("a legacy golden's lineage where sizes are declared now: %+v, %v; want legacy kept", g, err)
	}

	// DECIDED ELSEWHERE, NOT KEPT, the goldens offered declaring sizes or not: a recovery's word over
	// every store, never one store's.
	newest := sizedGolden(t, "newest", 8, 16*config.GiB, "2026-12-04T00:00:00Z", smallLarge)
	if err := declared.offer(newest); err != nil {
		t.Fatal(err)
	}
	if g, err := declared.choose("acme/web", sizeWant{VCPU: 4, Memory: 8 * config.GiB, Decided: true}); err != nil ||
		g == nil || g.ID != "newest" {
		t.Errorf("a shape decided not kept: %+v, %v; want the newest, never the first declared size", g, err)
	}
	if g, err := declared.choose("acme/web", sizeWant{Decided: true}); err != nil || g == nil || g.ID != "newest" {
		t.Errorf("no shape known, decided not kept: %+v, %v; want the newest", g, err)
	}

	// A GOLDEN THAT RECORDED SIZES KEEPS ITS SHAPE where its repository declares none now.
	kept := sizedGolden(t, "kept", 2, 4*config.GiB, "2026-12-01T00:00:00Z", smallLarge)
	undeclared := sizedGolden(t, "undeclared", 8, 16*config.GiB, "2026-12-03T00:00:00Z", nil)
	undeclared.Application = "{}"

	var dropped ownGoldens
	for _, g := range []*workspace.Golden{kept, undeclared} {
		if err := dropped.offer(g); err != nil {
			t.Fatal(err)
		}
	}
	if g, err := dropped.choose("acme/web", lineageOf(*kept)); err != nil || g == nil || g.ID != "kept" {
		t.Errorf("a sized golden's lineage where none is declared now: %+v, %v; want kept", g, err)
	}

	var plain ownGoldens
	for _, g := range []*workspace.Golden{legacy,
		sizedGolden(t, "bigger", 4, 8*config.GiB, "2026-12-03T00:00:00Z", nil)} {
		if err := plain.offer(g); err != nil {
			t.Fatal(err)
		}
	}
	if g, err := plain.choose("acme/web", lineageOf(*legacy)); err != nil || g == nil || g.ID != "bigger" {
		t.Errorf("a legacy golden's lineage where none is declared: %+v, %v; want the newest, bigger", g, err)
	}

	if w := lineageOf(workspace.Golden{Kind: workspace.GoldenBase, VCPU: 2, Memory: 4 * config.GiB}); w.VCPU != 2 ||
		w.Kept {
		t.Errorf("a base golden's lineage is %+v; want its shape, kept only where sizes are declared", w)
	}
}

// A PASS WORKS ON THE GOLDEN ITS OWED REBUILD WAS OWED AGAINST, else the stalest not at the head last read,
// else the stalest (#519).
func TestAPassWorksOnTheSizeThatNeedsIt(t *testing.T) {
	t.Parallel()

	// EACH A SIZE OF ITS OWN, by which its turns are kept.
	at := func(id, commit string, vcpu int) watched {
		return watched{newest: workspace.Golden{ID: id, ApplicationCommit: commit, VCPU: vcpu,
			Memory: config.ByteSize(vcpu) * config.GiB}}
	}
	candidates := []watched{at("a", "head", 1), at("b", "old", 2), at("c", "old", 4)}
	a, b, c := shapeKey(candidates[0].newest), shapeKey(candidates[1].newest), shapeKey(candidates[2].newest)

	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	if got := choose(candidates, workspace.GoldenRebuild{Head: "head"}, nil); got.newest.ID != "b" {
		t.Errorf("the stalest at the head is passed over: %s; want b", got.newest.ID)
	}
	if got := choose(candidates, workspace.GoldenRebuild{Head: "head"},
		map[string]time.Time{b: t0}); got.newest.ID != "c" {
		t.Errorf("one compared already: %s; want c, never compared", got.newest.ID)
	}
	if got := choose(candidates, workspace.GoldenRebuild{Head: "head"},
		map[string]time.Time{b: t0.Add(time.Minute), c: t0}); got.newest.ID != "c" {
		t.Errorf("both compared: %s; want c, whose turn was longer ago", got.newest.ID)
	}
	if got := choose(candidates, workspace.GoldenRebuild{Head: "head"},
		map[string]time.Time{a: t0.Add(-time.Hour), b: t0, c: t0.Add(time.Minute)}); got.newest.ID != "b" {
		t.Errorf("the one at the head waited longest: %s; want b, a being at the head", got.newest.ID)
	}
	if got := choose(candidates, workspace.GoldenRebuild{Head: "head", QueuedCommit: "head",
		QueuedAgainst: "c"}, nil); got.newest.ID != "c" {
		t.Errorf("an owed rebuild: %s; want c, the one it was owed against", got.newest.ID)
	}
	if got := choose(candidates[:1], workspace.GoldenRebuild{Head: "head"}, nil); got.newest.ID != "a" {
		t.Errorf("all at the head: %s; want a, the stalest", got.newest.ID)
	}
}

// AN APPROVAL OR A BUILD NAMING NO SHAPE BUILDS EVERY DECLARED SIZE, IN ORDER, each held to the
// deployment's shape; one naming a shape builds it only where it is declared; and a repository
// declaring none builds the shape named, or is refused where none is.
func TestABuildIsOneGoldenEachDeclaredSize(t *testing.T) {
	t.Parallel()

	cfg := &config.WorkspacesConfig{MaxVCPU: 8, MaxMemory: 16 * config.GiB}
	admitted := alloc.GoldenBuildRequest{Scope: "acme/web", VCPU: 2, Memory: 4 * config.GiB}

	every, err := sizedBuilds(cfg, alloc.GoldenBuildRequest{Scope: "acme/web"}, smallLarge, true)
	if err != nil || len(every) != 2 || every[0].VCPU != 2 || every[1].VCPU != 8 {
		t.Errorf("every size: %+v, %v", every, err)
	}

	if one, err := sizedBuilds(cfg, admitted, smallLarge, false); err != nil || len(one) != 1 || one[0].VCPU != 2 {
		t.Errorf("a shape declared: %+v, %v", one, err)
	}
	other := admitted
	other.VCPU = 4
	if _, err := sizedBuilds(cfg, other, smallLarge, false); !errors.Is(err, alloc.ErrWorkspaceRefused) ||
		!strings.Contains(err.Error(), "none of them") {
		t.Errorf("a shape not declared: %v", err)
	}

	if one, err := sizedBuilds(cfg, admitted, nil, true); err != nil || len(one) != 1 {
		t.Errorf("an approval of a repository declaring none: %+v, %v; want its own shape", one, err)
	}
	if _, err := sizedBuilds(cfg, alloc.GoldenBuildRequest{Scope: "acme/web", VCPU: 16, Memory: 4 * config.GiB}, nil,
		true); !errors.Is(err, alloc.ErrWorkspaceRefused) || !strings.Contains(err.Error(), "max_vcpu") {
		t.Errorf("a shape past the deployment's where none is declared: %v; want refused naming max_vcpu", err)
	}
	if _, err := sizedBuilds(cfg, alloc.GoldenBuildRequest{Scope: "acme/web"}, nil, true); !errors.Is(err,
		alloc.ErrWorkspaceRefused) || !strings.Contains(err.Error(), "declares no sizes") {
		t.Errorf("no shape, none declared: %v", err)
	}

	big := append(goldenspec.Sizes{}, smallLarge...)
	big = append(big, goldenspec.Size{Name: "huge", VCPU: 32, Memory: 64 * config.GiB})
	if _, err := sizedBuilds(cfg, admitted, big, false); !errors.Is(err, alloc.ErrWorkspaceRefused) ||
		!strings.Contains(err.Error(), "huge") {
		t.Errorf("a declared size past the deployment's shape: %v; want refused naming it", err)
	}

	// --size picks the size named from every size's build.
	raw, err := smallLarge.Encode()
	if err != nil {
		t.Fatal(err)
	}
	for i := range every {
		every[i].Sizes = string(raw)
	}
	if one, err := BuildOfSize(every, "large"); err != nil || len(one) != 1 || one[0].VCPU != 8 {
		t.Errorf("--size large: %+v, %v", one, err)
	}
	if _, err := BuildOfSize(every, "medium"); !errors.Is(err, alloc.ErrWorkspaceRefused) {
		t.Errorf("--size medium: %v; want refused", err)
	}
}

// A REBUILD IS OF ITS GOLDEN'S OWN SIZE WHILE THE DECLARATION STILL DECLARES IT, else of the first it
// declares, so a size dropped is never asked again.
func TestARebuildIsOfItsOwnSizeWhileDeclared(t *testing.T) {
	t.Parallel()

	builds := []alloc.GoldenBuildRequest{{VCPU: 2, Memory: 4 * config.GiB}, {VCPU: 8, Memory: 16 * config.GiB}}

	if got := rebuildOfShape(builds, 8, 16*config.GiB); got.VCPU != 8 {
		t.Errorf("its own size declared: %d vCPU, want 8", got.VCPU)
	}
	if got := rebuildOfShape(builds, 4, 8*config.GiB); got.VCPU != 2 {
		t.Errorf("its own size dropped: %d vCPU, want the first declared's 2", got.VCPU)
	}
}

// A SHAPE KEPT IS NEVER THE BASE GOLDEN'S OF ANOTHER SHAPE (#519): a recovery of a size its repository
// declared is at that size or refused; the base of its shape, and any base where no shape is kept, as
// before sizes.
func TestAKeptShapeIsNeverTheBaseOfAnother(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.cfg.BaseImage = netImage
	base := h.publishBase(t)
	ctx := t.Context()

	if _, err := h.req.newestGoldenIn(ctx, netRepository, netRepoID, sizeWant{VCPU: 4, Memory: 8 * config.GiB,
		Kept: true}); !errors.Is(err, ErrNoGolden) || !errors.Is(err, errShapeKept) ||
		!strings.Contains(err.Error(), "its workspace's size") {
		t.Errorf("a kept shape the base is not: %v; want refused naming its size", err)
	}

	for name, want := range map[string]sizeWant{
		"the base's own shape kept": {VCPU: base.VCPU, Memory: base.Memory, Kept: true},
		"a shape not kept":          {VCPU: 4, Memory: 8 * config.GiB},
	} {
		if g, err := h.req.newestGoldenIn(ctx, netRepository, netRepoID, want); err != nil || g.ID != base.ID {
			t.Errorf("%s: %s, %v; want the base %s", name, g.ID, err, base.ID)
		}
	}
}

// A REBUILD OF A GOLDEN NO HOST COULD RESTORE IS SUPERSEDED ONLY BY ITS OWN SIZE'S LATER CHOICE (#519): a
// golden of another size asked after it and published before it holds nothing of its size.
func TestAnUnrestorableRebuildIsSupersededOnlyWithinItsSize(t *testing.T) {
	t.Parallel()

	golden := func(id string, vcpu int, created, published string) workspace.Golden {
		return workspace.Golden{ID: id, Kind: workspace.GoldenRepository, RepositoryID: 7, VCPU: vcpu,
			Memory: config.ByteSize(vcpu) * config.GiB, CreatedAt: created, PublishedAt: published}
	}
	rebuild := golden("rebuild", 2, "2026-12-01T00:00:00Z", "2026-12-01T03:00:00Z")

	if supersededBy(&rebuild, []workspace.Golden{rebuild,
		golden("large", 8, "2026-12-01T01:00:00Z", "2026-12-01T02:00:00Z")}) {
		t.Error("another size's later golden superseded the rebuild")
	}
	if !supersededBy(&rebuild, []workspace.Golden{rebuild,
		golden("small", 2, "2026-12-01T01:00:00Z", "2026-12-01T02:00:00Z")}) {
		t.Error("its own size's later golden did not supersede the rebuild")
	}
}

// WHETHER A REPOSITORY DECLARES SIZES IS ITS GOLDENS' WORD IN EVERY STORE (#519), which a recovery keeps a
// golden built before sizes at its shape by.
func TestARepositoryDeclaresSizesByItsGoldens(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.cfg.MaxVCPU, h.cfg.MaxMemory = 8, 16*config.GiB

	if declared, err := h.req.declaresSizes(t.Context(), netRepository, netRepoID); err != nil || declared {
		t.Fatalf("with no golden: %t, %v; want none declared", declared, err)
	}

	h.declares(appDeclaration + "sizes:\n  - {name: small, vcpu: 2, memory: 4GiB}\n")
	h.publish(t, nil)

	if declared, err := h.req.declaresSizes(t.Context(), netRepository, netRepoID); err != nil || !declared {
		t.Errorf("with a golden that declares sizes: %t, %v; want declared", declared, err)
	}
	if declared, err := h.req.declaresSizes(t.Context(), netRepository, netRepoID+1); err != nil || declared {
		t.Errorf("another repository by GitHub's id: %t, %v; want none declared", declared, err)
	}
}

// A GOLDEN NO HOST CAN RESTORE IS REBUILT AT MOST ONCE A WHILE A SIZE (#519): a recent rebuild of another
// size of its repository holds nothing of this one's, and one of its own size holds it.
func TestAnUnrestorableRebuildIsBoundBySize(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	small := workspace.Golden{ID: "small", Kind: workspace.GoldenRepository, RepositoryID: 7, VCPU: 2,
		Memory: 4 * config.GiB}
	rebuild := func(vcpu int) workspace.Golden {
		return workspace.Golden{ID: "r", Kind: workspace.GoldenRepository, RepositoryID: 7, VCPU: vcpu,
			Memory: config.ByteSize(vcpu) * 2 * config.GiB, RequestedBy: workspace.UnrestorableRebuildBy("x"),
			CreatedAt: now.Add(-time.Hour).Format(time.RFC3339Nano)}
	}

	if recentRebuildIn(&small, []workspace.Golden{rebuild(8)}, now) {
		t.Error("another size's recent rebuild held this size's")
	}
	if !recentRebuildIn(&small, []workspace.Golden{rebuild(2)}, now) {
		t.Error("its own size's recent rebuild did not hold it")
	}
}

// A KEPT SHAPE A STORE HAS ONLY ANOTHER SIZE OF IS REFUSED AS THE SHAPE'S (#519), never as no golden at all.
func TestAKeptShapeAStoreHasNoGoldenOfIsSaidAsTheShapes(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.publish(t, nil)

	_, err := h.req.newestGoldenIn(t.Context(), netRepository, netRepoID, sizeWant{VCPU: 4,
		Memory: 8 * config.GiB, Kept: true, Decided: true})
	if !errors.Is(err, ErrNoGolden) || !errors.Is(err, errShapeKept) || !strings.Contains(err.Error(), "4 vCPU") {
		t.Errorf("a kept shape of no golden here: %v; want refused as that shape's", err)
	}
}

// THE TURNS ARE KEPT FOR THE SIZES WATCHED NOW, AND THE TAGS FOR THE GOLDENS, AND NOTHING MORE (#519): a
// size, a golden and a repository no longer watched are forgotten.
func TestTheTurnsAreThoseOfTheSizesWatched(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	kept := workspace.Golden{ID: "kept", VCPU: 2, Memory: 4 * config.GiB}
	r := &Rebuilds{
		turnAt: map[int64]map[string]time.Time{7: {shapeKey(kept): now, "8/1": now}, 8: {"2/4": now}},
		tags: map[int64]map[string]headTag{7: {"kept": {etag: "a"}, "replaced": {etag: "b"}},
			8: {"gone": {etag: "c"}}},
	}

	r.pruneTurns(map[int64][]watched{7: {{newest: kept}}})

	if len(r.turnAt) != 1 || len(r.turnAt[7]) != 1 || r.turnAt[7][shapeKey(kept)] != now {
		t.Errorf("the turns after pruning: %v; want the kept size's alone", r.turnAt)
	}
	if len(r.tags) != 1 || len(r.tags[7]) != 1 || r.tags[7]["kept"].etag != "a" {
		t.Errorf("the tags after pruning: %v; want the kept golden's alone", r.tags)
	}
}

// A KEPT SHAPE THE REPOSITORY HAS NONE OF IN A STORE IS THE BASE GOLDEN'S THERE WHERE THAT IS THE SHAPE (#519),
// never refused while a base golden of it is published.
func TestAKeptShapeIsTheBaseOfItsShape(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{})
	h.cfg.MaxVCPU, h.cfg.MaxMemory = 8, 16*config.GiB
	h.cfg.BaseImage = netImage

	// THE REPOSITORY'S OWN, OF ANOTHER SHAPE ALONE.
	other, err := h.req.BuildGolden(ctx, alloc.GoldenBuildRequest{Scope: netRepository, Image: h.image, VCPU: 4,
		Memory: 8 * config.GiB, RequestedBy: "test"}, DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}
	h.advance(time.Minute)
	h.carried(t, other.ID, true)
	if err := h.a.RetireGolden(ctx, h.golden.ID); err != nil {
		t.Fatalf("RetireGolden: %v", err)
	}
	base := h.publishBase(t)

	g, err := h.req.newestGoldenIn(ctx, netRepository, netRepoID, sizeWant{VCPU: base.VCPU, Memory: base.Memory,
		Kept: true, Decided: true})
	if err != nil || g.ID != base.ID {
		t.Errorf("a kept shape of the base's: %s, %v; want the base %s", g.ID, err, base.ID)
	}
}
