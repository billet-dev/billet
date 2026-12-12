package alloc

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/workspace"
)

// sizedRequest is rebuildRequest of vcpu and memory, recording the sizes small (2, 4GiB) and medium
// (4, 8GiB).
func sizedRequest(t *testing.T, commit string, vcpu int, memory config.ByteSize) GoldenBuildRequest {
	t.Helper()

	raw, err := goldenspec.Sizes{{Name: "small", VCPU: 2, Memory: 4 * config.GiB},
		{Name: "medium", VCPU: 4, Memory: 8 * config.GiB}}.Encode()
	if err != nil {
		t.Fatal(err)
	}

	req := rebuildRequest(t, commit)
	req.VCPU, req.Memory, req.Sizes = vcpu, memory, string(raw)

	return req
}

// A GOLDEN'S SIZES ARE RECORDED WITH ITS DECLARATION, AND ITS SHAPE IS ONE OF THEM (#519); A REBUILD OF
// ONE SIZE retires only the golden of its size it replaced, and is superseded only by a golden of its
// size published since it was asked, never by another size's.
func TestAGoldensSizeIsItsLineage(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	// A SHAPE NO SIZE DECLARES is refused, and a list that does not read back.
	if _, _, err := a.RequestGoldenBuild(ctx, sizedRequest(t, appCommit, 3, 6*config.GiB)); !errors.Is(err,
		ErrWorkspaceRefused) || !strings.Contains(err.Error(), "none of the sizes") {
		t.Fatalf("a shape no size declares: %v", err)
	}
	bad := sizedRequest(t, appCommit, 2, 4*config.GiB)
	bad.Sizes = `[{"name":"Small","vcpu":2,"memory":4294967296}]`
	if _, _, err := a.RequestGoldenBuild(ctx, bad); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("sizes that do not read back: %v", err)
	}
	plain := sizedRequest(t, appCommit, 2, 4*config.GiB)
	plain.Application, plain.ApplicationCommit, plain.ApplicationDigest, plain.Rebuild = "", "", "", ""
	if _, _, err := a.RequestGoldenBuild(ctx, plain); !errors.Is(err, ErrWorkspaceRefused) ||
		!strings.Contains(err.Error(), "sizes are its declaration's") {
		t.Fatalf("sizes without a declaration: %v", err)
	}

	small, _, err := a.RequestGoldenBuild(ctx, sizedRequest(t, appCommit, 2, 4*config.GiB))
	if err != nil {
		t.Fatalf("RequestGoldenBuild small: %v", err)
	}
	small = builtAndPublished(t, a, small)
	if !strings.Contains(small.Sizes, `"name":"medium"`) {
		t.Fatalf("the golden records sizes %q", small.Sizes)
	}

	medium, _, err := a.RequestGoldenBuild(ctx, sizedRequest(t, appCommit, 4, 8*config.GiB))
	if err != nil {
		t.Fatalf("RequestGoldenBuild medium: %v", err)
	}
	medium = builtAndPublished(t, a, medium)

	// THE SMALL SIZE'S REBUILD, a medium golden published while it builds.
	if queued, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, headTwo, workspace.RebuildChanged,
		small.ID); err != nil || !queued {
		t.Fatalf("QueueGoldenRebuild = %v, %v", queued, err)
	}
	g, err := a.RequestGoldenRebuild(ctx, sizedRequest(t, headTwo, 2, 4*config.GiB), headTwo, small.ID, 2)
	if err != nil {
		t.Fatalf("RequestGoldenRebuild: %v", err)
	}
	newer, _, err := a.RequestGoldenBuild(ctx, sizedRequest(t, headTwo, 4, 8*config.GiB))
	if err != nil {
		t.Fatalf("RequestGoldenBuild medium again: %v", err)
	}
	builtAndPublished(t, a, newer)
	builtAndPublished(t, a, g)

	got, err := a.SettleGoldenRebuild(ctx, rebuildRepo)
	if err != nil {
		t.Fatalf("SettleGoldenRebuild: %v", err)
	}
	if got.Outcome != workspace.RebuildPublished || got.Golden != g.ID || got.Retired != small.ID {
		t.Fatalf("settled %+v; want published, retiring the small golden it replaced", got)
	}
	if st := goldenOf(t, a, medium.ID).State; st != workspace.GoldenPublished {
		t.Errorf("the medium golden is %s; another size's rebuild retires none of it", st)
	}
	if st := goldenOf(t, a, g.ID).State; st != workspace.GoldenPublished {
		t.Errorf("the small rebuild is %s; a medium golden published since supersedes none of it", st)
	}

	// A SIZE ITS DECLARATION DROPPED: asked against the medium golden, the rebuild is of the small size,
	// and retires none of the medium's.
	if queued, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, headThree, workspace.RebuildChanged,
		newer.ID); err != nil || !queued {
		t.Fatalf("QueueGoldenRebuild against medium = %v, %v", queued, err)
	}
	other, err := a.RequestGoldenRebuild(ctx, sizedRequest(t, headThree, 2, 4*config.GiB), headThree, newer.ID, 2)
	if err != nil {
		t.Fatalf("RequestGoldenRebuild of another size: %v", err)
	}
	builtAndPublished(t, a, other)

	got, err = a.SettleGoldenRebuild(ctx, rebuildRepo)
	if err != nil || got.Outcome != workspace.RebuildPublished || got.Retired != "" {
		t.Fatalf("settled %+v, %v; want published, retiring nothing", got, err)
	}
	if st := goldenOf(t, a, newer.ID).State; st != workspace.GoldenPublished {
		t.Errorf("the medium golden is %s; a rebuild of another size retires none of it", st)
	}
}

// THE HOST CHOICES ARE JUDGED FOR THE SIZE ASKED FOR, BY THE RULE A CREATE CHOOSES BY (#519): none asked
// is the first declared size that has a golden; the sizes said are those with a golden, in order; a
// size the repository has no golden of, or one beside a golden named, has no choices.
func TestTheHostChoicesAreJudgedForTheSizeAskedFor(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	medium, _, err := a.RequestGoldenBuild(ctx, sizedRequest(t, appCommit, 4, 8*config.GiB))
	if err != nil {
		t.Fatalf("RequestGoldenBuild medium: %v", err)
	}
	medium = builtAndPublished(t, a, medium)

	set, err := a.HostChoices(ctx, ChoiceRequest{Repository: rebuildScope})
	if err != nil || set.Size != "medium" || len(set.Sizes) != 1 || set.Sizes[0].Name != "medium" {
		t.Fatalf("only medium published: %+v, %v; want medium judged and offered alone", set, err)
	}

	small, _, err := a.RequestGoldenBuild(ctx, sizedRequest(t, appCommit, 2, 4*config.GiB))
	if err != nil {
		t.Fatalf("RequestGoldenBuild small: %v", err)
	}
	builtAndPublished(t, a, small)

	if set, err = a.HostChoices(ctx, ChoiceRequest{Repository: rebuildScope}); err != nil || set.Size != "small" ||
		len(set.Sizes) != 2 || set.Sizes[0].Name != "small" || set.Sizes[1].Name != "medium" {
		t.Errorf("both published, none asked: %+v, %v; want small judged, small and medium offered", set, err)
	}
	if set, err = a.HostChoices(ctx, ChoiceRequest{Repository: rebuildScope, Size: "medium"}); err != nil ||
		set.Size != "medium" {
		t.Errorf("medium asked: %+v, %v; want medium judged", set, err)
	}
	if set, err = a.HostChoices(ctx, ChoiceRequest{Repository: rebuildScope, Golden: medium.ID}); err != nil ||
		set.Size != "" || len(set.Sizes) != 0 {
		t.Errorf("medium's golden named: %+v, %v; want no size said, a golden named being its own", set, err)
	}

	// A NAME THAT HAS HELD TWO REPOSITORIES answers one's sizes, never the two mixed: the one whose
	// golden was published last.
	other, _, err := a.RequestGoldenBuild(ctx, func() GoldenBuildRequest {
		raw, err := goldenspec.Sizes{{Name: "solo", VCPU: 2, Memory: 4 * config.GiB},
			{Name: "medium", VCPU: 4, Memory: 8 * config.GiB}}.Encode()
		if err != nil {
			t.Fatal(err)
		}
		req := rebuildRequest(t, appCommit)
		req.RepositoryID, req.Sizes = rebuildRepo+1, string(raw)

		return req
	}())
	if err != nil {
		t.Fatalf("RequestGoldenBuild of another repository of the name: %v", err)
	}
	builtAndPublished(t, a, other)

	if set, err = a.HostChoices(ctx, ChoiceRequest{Repository: rebuildScope}); err != nil || set.Size != "solo" ||
		len(set.Sizes) != 1 || set.Sizes[0].Name != "solo" {
		t.Errorf("a name held by two repositories: %+v, %v; want the later one's sizes alone, never medium, "+
			"which only the other has a golden of", set, err)
	}

	for name, req := range map[string]ChoiceRequest{
		"a size not declared":          {Repository: rebuildScope, Size: "large"},
		"a size of another":            {Repository: "acme/other", Size: "small"},
		"a size beside a golden named": {Repository: rebuildScope, Size: "small", Golden: medium.ID},
	} {
		if _, err := a.HostChoices(ctx, req); !errors.Is(err, ErrNoChoiceGolden) {
			t.Errorf("%s: %v; want ErrNoChoiceGolden", name, err)
		}
	}
}

// A REPOSITORY'S SIZES ARE RECORDED TOGETHER OR NOT AT ALL (#519): an approval, or an operator's build,
// one of whose sizes finds no room records none of them and leaves the request requested, to be
// approved again whole.
func TestARepositorysSizesAreRecordedTogetherOrNotAtAll(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	raw, err := goldenspec.Sizes{{Name: "small", VCPU: 2, Memory: 4 * config.GiB},
		{Name: "huge", VCPU: 8, Memory: 16 * config.GiB}}.Encode()
	if err != nil {
		t.Fatal(err)
	}

	sized := func(vcpu int, memory config.ByteSize) GoldenBuildRequest {
		req := rebuildRequest(t, appCommit)
		req.VCPU, req.Memory, req.Sizes = vcpu, memory, string(raw)

		return req
	}
	both := []GoldenBuildRequest{sized(2, 4*config.GiB), sized(8, 16*config.GiB)}

	r, _, err := a.RecordGoldenRequest(ctx, asking(""))
	if err != nil {
		t.Fatal(err)
	}

	before := goldenCount(t, a)

	mixed := []GoldenBuildRequest{sized(2, 4*config.GiB), sized(8, 16*config.GiB)}
	mixed[1].RepositoryID = rebuildRepo + 1
	if _, err := a.ApproveGoldenRequestSizes(ctx, r.ID, mixed, "ops"); !errors.Is(err, ErrWorkspaceRefused) ||
		!strings.Contains(err.Error(), "one repository's goldens") {
		t.Fatalf("approving two repositories' sizes: %v; want refused", err)
	}

	if _, err := a.ApproveGoldenRequestSizes(ctx, r.ID, both, "ops"); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("approving two sizes that do not fit together: %v; want ErrNoCapacity", err)
	}
	if _, err := a.RequestGoldenBuilds(ctx, both); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("building two sizes that do not fit together: %v; want ErrNoCapacity", err)
	}
	if after := goldenCount(t, a); after != before {
		t.Fatalf("a refused approval or build recorded %d goldens", after-before)
	}
	if got, err := a.GoldenRequest(ctx, r.ID); err != nil || got.State != workspace.GoldenRequestRequested {
		t.Fatalf("the request after a refused approval is %+v, %v; want requested", got, err)
	}

	built, err := a.ApproveGoldenRequestSizes(ctx, r.ID, both[:1], "ops")
	if err != nil || len(built) != 1 {
		t.Fatalf("approving the size that fits: %+v, %v", built, err)
	}
	if got, err := a.GoldenRequest(ctx, r.ID); err != nil || got.GoldenID != built[0].ID {
		t.Errorf("the request is answered by %+v, %v; want %s", got, err, built[0].ID)
	}
}

// A BATCH IS PLACED LARGEST FIRST (#519), the most vCPU, then the most memory, two the same in the order asked.
func TestABatchIsPlacedLargestFirst(t *testing.T) {
	t.Parallel()

	of := func(vcpu int, memory config.ByteSize) preparedBuild {
		return preparedBuild{req: GoldenBuildRequest{VCPU: vcpu, Memory: memory}}
	}

	got := largestFirst([]preparedBuild{of(2, 4*config.GiB), of(8, 16*config.GiB), of(2, 8*config.GiB),
		of(2, 4*config.GiB)})
	if want := []int{1, 2, 0, 3}; !slices.Equal(got, want) {
		t.Errorf("placed in the order %v; want %v", got, want)
	}
}

// A BATCH PLACED LARGEST FIRST FITS WHERE ASKING ORDER WOULD NOT (#519): two builders, one per host, the
// small size asked first, are both placed on an idle fleet of a small host and a large one.
func TestABatchFitsAFleetThatAskingOrderWouldNot(t *testing.T) {
	ctx := t.Context()

	// A CEILING THAT HOLDS BOTH, so only the hosts decide, AND SPREAD, which puts a build on the host
	// with the most room: the small size, asked first and placed first, would take the large host.
	a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB},
		[]config.Tier{tier("small", 2, 4*config.GiB)}, WithPlacement(config.PlacementSpread))

	for _, host := range []struct {
		name   string
		vcpu   int
		memory config.ByteSize
	}{{wsHost, 8, 16 * config.GiB}, {"ws-small", 4, 8 * config.GiB}} {
		reg := testRegistration(host.name, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = host.vcpu, host.memory
		reg.WireMax, reg.WireVersion = RefusedGoldenWireVersion, RefusedGoldenWireVersion
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
		if _, err := a.RegisterNode(ctx, reg); err != nil {
			t.Fatalf("RegisterNode %s: %v", host.name, err)
		}
	}

	raw, err := goldenspec.Sizes{{Name: "small", VCPU: 2, Memory: 4 * config.GiB},
		{Name: "huge", VCPU: 8, Memory: 16 * config.GiB}}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	sized := func(vcpu int, memory config.ByteSize) GoldenBuildRequest {
		req := rebuildRequest(t, appCommit)
		req.VCPU, req.Memory, req.Sizes = vcpu, memory, string(raw)

		return req
	}

	built, err := a.RequestGoldenBuilds(ctx, []GoldenBuildRequest{sized(2, 4*config.GiB), sized(8, 16*config.GiB)})
	if err != nil || len(built) != 2 {
		t.Fatalf("RequestGoldenBuilds: %+v, %v; want both placed", built, err)
	}
	if built[0].VCPU != 2 || built[0].Node != "ws-small" || built[1].VCPU != 8 || built[1].Node != wsHost {
		t.Errorf("placed %d vCPU on %s and %d vCPU on %s; want them in the order asked, the small on ws-small",
			built[0].VCPU, built[0].Node, built[1].VCPU, built[1].Node)
	}
}

// A BATCH LARGEST FIRST CANNOT PLACE IS PLACED IN THE ORDER ASKED (#519): shapes of two dimensions may fit
// only so, and the batch is refused only when neither order fits.
func TestABatchTriesTheOrderAskedToo(t *testing.T) {
	ctx := t.Context()

	a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB},
		[]config.Tier{tier("small", 2, 4*config.GiB)})

	for _, host := range []struct {
		name   string
		vcpu   int
		memory config.ByteSize
	}{{"ws-a", 8, 16 * config.GiB}, {"ws-b", 8, 4 * config.GiB}} {
		reg := testRegistration(host.name, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = host.vcpu, host.memory
		reg.WireMax, reg.WireVersion = RefusedGoldenWireVersion, RefusedGoldenWireVersion
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
		if _, err := a.RegisterNode(ctx, reg); err != nil {
			t.Fatalf("RegisterNode %s: %v", host.name, err)
		}
	}

	raw, err := goldenspec.Sizes{{Name: "deep", VCPU: 4, Memory: 16 * config.GiB},
		{Name: "wide", VCPU: 8, Memory: 4 * config.GiB}}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	sized := func(vcpu int, memory config.ByteSize) GoldenBuildRequest {
		req := rebuildRequest(t, appCommit)
		req.VCPU, req.Memory, req.Sizes = vcpu, memory, string(raw)

		return req
	}

	built, err := a.RequestGoldenBuilds(ctx, []GoldenBuildRequest{sized(4, 16*config.GiB), sized(8, 4*config.GiB)})
	if err != nil || len(built) != 2 {
		t.Fatalf("RequestGoldenBuilds: %+v, %v; want both placed", built, err)
	}
	if built[0].Node != "ws-a" || built[1].Node != "ws-b" {
		t.Errorf("placed deep on %s and wide on %s; want ws-a and ws-b", built[0].Node, built[1].Node)
	}
}

// A BATCH IS TRIED LARGEST FIRST BEFORE THE ORDER ASKED (#519): where both fit, spread places the large
// size on the host with the most room and the small one beside it, which asking order would not.
func TestABatchIsTriedLargestFirstBeforeTheOrderAsked(t *testing.T) {
	ctx := t.Context()

	a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB},
		[]config.Tier{tier("small", 2, 4*config.GiB)}, WithPlacement(config.PlacementSpread))

	for _, host := range []struct {
		name   string
		vcpu   int
		memory config.ByteSize
	}{{"ws-a", 8, 16 * config.GiB}, {"ws-b", 6, 12 * config.GiB}} {
		reg := testRegistration(host.name, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = host.vcpu, host.memory
		reg.WireMax, reg.WireVersion = RefusedGoldenWireVersion, RefusedGoldenWireVersion
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
		if _, err := a.RegisterNode(ctx, reg); err != nil {
			t.Fatalf("RegisterNode %s: %v", host.name, err)
		}
	}

	raw, err := goldenspec.Sizes{{Name: "small", VCPU: 2, Memory: 4 * config.GiB},
		{Name: "large", VCPU: 4, Memory: 8 * config.GiB}}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	sized := func(vcpu int, memory config.ByteSize) GoldenBuildRequest {
		req := rebuildRequest(t, appCommit)
		req.VCPU, req.Memory, req.Sizes = vcpu, memory, string(raw)

		return req
	}

	built, err := a.RequestGoldenBuilds(ctx, []GoldenBuildRequest{sized(2, 4*config.GiB), sized(4, 8*config.GiB)})
	if err != nil || len(built) != 2 {
		t.Fatalf("RequestGoldenBuilds: %+v, %v", built, err)
	}
	if built[0].Node != "ws-b" || built[1].Node != "ws-a" {
		t.Errorf("placed small on %s and large on %s; want ws-b and ws-a, the large placed first", built[0].Node,
			built[1].Node)
	}
}
