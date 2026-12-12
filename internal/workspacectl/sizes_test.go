package workspacectl

import (
	"errors"
	"strings"
	"testing"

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
		g.Sizes = string(raw)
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
	if g, err := stalestStarting(&own); err != nil || g.ID != "small-new" {
		t.Errorf("the stalest: %+v, %v; want small-new", g, err)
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
