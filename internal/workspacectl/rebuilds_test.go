package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/workspace"
)

const (
	rebuildHead      = "2222222222222222222222222222222222222222"
	rebuildLaterHead = "3333333333333333333333333333333333333333"
)

// optedIn is appDeclaration opting in to its golden's rebuild, watching its lockfile.
const optedIn = appDeclaration + "rebuild: {when_changed: [package-lock.json], every: 1d}\n"

// changesAccess is GitHub as a rebuild reads it: the harness's declaration, read at the
// commit a test says the default branch is at, and a scripted answer to what changed.
type changesAccess struct {
	*countingAccess

	mu      sync.Mutex
	changes github.HeadChanges
	// byBase, when it names the commit compared from, is the files changed since that commit in
	// place of changes' own: two sizes built at two commits see two lists.
	byBase map[string][]string
	err    error
	// asked is every read of what changed, as base and tag.
	asked [][2]string
}

func (a *changesAccess) ChangesSince(_ context.Context, repository string, id int64, base, etag string) (
	github.HeadChanges, error,
) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.asked = append(a.asked, [2]string{base, etag})

	// AS GITHUB WOULD: another repository's name or id is not the one its token reads.
	if repository != netRepository || id != netRepoID {
		return github.HeadChanges{}, fmt.Errorf("%w: asked of %s (%d)", github.ErrRepositoryMoved, repository, id)
	}

	if a.err != nil {
		return github.HeadChanges{}, a.err
	}

	out := a.changes
	if etag != "" && etag == `"`+out.Head+`"` {
		return github.HeadChanges{RepositoryID: netRepoID, Repository: netRepository, NotModified: true}, nil
	}

	out.RepositoryID, out.Repository, out.ETag = netRepoID, netRepository, `"`+out.Head+`"`
	out.Compared = base != out.Head

	if files, ok := a.byBase[base]; ok {
		out.Files = files
	}

	return out, nil
}

// answers sets what the default branch says: its head and the files changed to it.
func (a *changesAccess) answers(head string, truncated bool, files ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.changes, a.err = github.HeadChanges{Head: head, Files: files, Truncated: truncated}, nil
}

func (a *changesAccess) fails(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.err = err
}

func (a *changesAccess) reads() [][2]string {
	a.mu.Lock()
	defer a.mu.Unlock()

	return append([][2]string(nil), a.asked...)
}

// rebuildHarness is the network harness with rebuilds on, its repository's golden published
// from optedIn, and a clock a test moves.
type rebuildHarness struct {
	*networkHarness

	changes *changesAccess
	r       *Rebuilds
	golden  workspace.Golden

	mu  sync.Mutex
	now time.Time
}

func newRebuildHarness(t *testing.T, settings config.WorkspaceGoldensConfig) *rebuildHarness {
	t.Helper()

	// ONE CLOCK FOR THE LOOP AND THE LEDGER, as a deployment has: a cadence counts from times
	// the ledger wrote.
	h := &rebuildHarness{now: time.Now()}
	h.networkHarness = newNetworkHarnessWith(t, ceiling, nodeapi.Version, alloc.WithClock(h.clock))
	h.cfg.Goldens = &settings
	h.changes = &changesAccess{countingAccess: h.access}

	h.declaresAt(optedIn, appCommit)
	h.golden = h.publish(t, nil)

	if h.golden.Rebuild == "" {
		t.Fatal("the golden recorded no rebuild")
	}

	r, err := NewRebuilds(h.a, h.cfg, h.changes, nil, WithRebuildClock(h.clock))
	if err != nil {
		t.Fatalf("NewRebuilds: %v", err)
	}

	h.r = r

	return h
}

func (h *rebuildHarness) clock() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.now
}

func (h *rebuildHarness) advance(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.now = h.now.Add(d)
}

// declaresAt makes the default branch hold declaration at commit.
func (h *rebuildHarness) declaresAt(declaration, commit string) {
	h.access.mu.Lock()
	defer h.access.mu.Unlock()

	h.access.golden = github.GoldenFile{RepositoryID: netRepoID, Repository: netRepository, Commit: commit,
		Raw: []byte(declaration), Found: true}
}

func (h *rebuildHarness) pass(t *testing.T) {
	t.Helper()

	if err := h.r.Pass(t.Context()); err != nil {
		t.Fatalf("Pass: %v", err)
	}
}

func (h *rebuildHarness) row(t *testing.T) workspace.GoldenRebuild {
	t.Helper()

	r, _, err := h.a.GoldenRebuildOf(t.Context(), netRepoID)
	if err != nil {
		t.Fatalf("GoldenRebuildOf: %v", err)
	}

	return r
}

// carried takes a golden's build through every step the controller takes, published when
// publish, failed otherwise.
func (h *rebuildHarness) carried(t *testing.T, id string, publish bool) {
	t.Helper()

	ctx := t.Context()

	if !publish {
		if err := h.a.FailGolden(ctx, id, workspace.GoldenBuilding, "its guest refused at its hold: build"); err != nil {
			t.Fatalf("FailGolden: %v", err)
		}

		return
	}

	g, err := h.a.Golden(ctx, id)
	if err != nil {
		t.Fatal(err)
	}

	b, err := h.a.WorkspaceCompute(ctx, g.BuilderCompute)
	if err != nil {
		t.Fatal(err)
	}

	next, err := h.a.MarkComputeLaunching(ctx, b.ID, b.Epoch, netHolder)
	if err == nil {
		next, err = h.a.MarkComputeRunning(ctx, b.ID, next)
	}

	if err == nil {
		err = h.a.RecordGoldenEvidence(ctx, b.ID, next, netHolder, netDeployment, workspace.GoldenEvidence{
			Deployment: netDeployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@g2", Fingerprint: netFingerprint,
			Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		})
	}

	if err == nil {
		err = h.a.MarkComputeGone(ctx, b.ID, next, workspace.ProofTeardownStopped, "")
	}

	if err == nil {
		err = h.a.PublishGolden(ctx, g.ID)
	}

	if err != nil {
		t.Fatalf("publish the rebuild: %v", err)
	}
}

func goldenState(t *testing.T, h *rebuildHarness, id string) workspace.GoldenState {
	t.Helper()

	g, err := h.a.Golden(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}

	return g.State
}

// A CHANGE TO A PATH THE REBUILD WATCHES REBUILDS THE GOLDEN (#1588): owed at the head GitHub
// read, asked with what the newest golden was built with and the declaration at the default
// branch, and, once published, the golden it replaced retired.
func TestAWatchedChangeRebuildsTheGolden(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true})
	h.changes.answers(rebuildHead, false, "src/app.ts", "package-lock.json")
	h.declaresAt(optedIn, rebuildHead)

	h.pass(t)

	row := h.row(t)
	if row.BuildingGolden == "" || row.Replaces != h.golden.ID || row.Head != rebuildHead {
		t.Fatalf("after a watched change, the row is %+v", row)
	}

	rebuilt, err := h.a.Golden(t.Context(), row.BuildingGolden)
	if err != nil {
		t.Fatal(err)
	}

	if rebuilt.ApplicationCommit != rebuildHead || rebuilt.Image != h.golden.Image || rebuilt.VCPU != h.golden.VCPU ||
		rebuilt.Memory != h.golden.Memory || rebuilt.Rebuild == "" ||
		!strings.Contains(rebuilt.RequestedBy, "rebuild of "+h.golden.ID) {
		t.Fatalf("the rebuild was asked as %+v", rebuilt)
	}

	// ONE BUILDS, AND NOTHING IS DECIDED WHILE IT DOES: a later head changing a watched path is
	// neither read nor owed, since the rebuild, once published, is what it is compared with.
	h.changes.answers(rebuildLaterHead, false, "package-lock.json")
	h.declaresAt(optedIn, rebuildLaterHead)
	reads := len(h.changes.reads())
	h.advance(10 * time.Minute)
	h.pass(t)

	if got := h.row(t); got.BuildingGolden != row.BuildingGolden || got.QueuedCommit != "" {
		t.Fatalf("a pass while it builds: %+v", got)
	}

	if n := len(h.changes.reads()); n != reads {
		t.Fatalf("GitHub was asked %d times while a rebuild built", n-reads)
	}

	h.carried(t, rebuilt.ID, true)
	h.pass(t)

	// THE NEXT POLL COMPARES THE REBUILD'S COMMIT, never the golden it replaced, and plainly.
	all := h.changes.reads()
	if last := all[len(all)-1]; last != [2]string{rebuildHead, ""} {
		t.Fatalf("the poll after the publish read %v, want the rebuild's commit asked plainly", last)
	}

	if st := goldenState(t, h, h.golden.ID); st != workspace.GoldenRetired {
		t.Fatalf("the replaced golden is %s, want retired", st)
	}

	if got := h.row(t); got.LastOutcome != workspace.RebuildPublished || got.LastGolden != rebuilt.ID {
		t.Fatalf("after the publish, the row is %+v", got)
	}
}

// A REBUILD IS OF ITS GOLDEN'S OWN SIZE WHILE THE DECLARATION AT THE HEAD DECLARES IT, and of the first it
// declares once it does not (#519): the golden of the dropped size is retired by nothing, and the size
// is never asked again.
func TestARebuildIsOfItsGoldensSize(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true})
	h.cfg.MaxVCPU, h.cfg.MaxMemory = 8, 16*config.GiB

	// THE GOLDEN'S SHAPE (2 vCPU, 4GiB) IS THE SECOND SIZE, and the first has its vCPUs and not its memory.
	both := optedIn + "sizes:\n  - {name: large, vcpu: 2, memory: 8GiB}\n  - {name: small, vcpu: 2, memory: 4GiB}\n"
	h.changes.answers(rebuildHead, false, goldenspec.Path)
	h.declaresAt(both, rebuildHead)
	h.pass(t)

	row := h.row(t)
	small, err := h.a.Golden(t.Context(), row.BuildingGolden)
	if err != nil {
		t.Fatalf("the rebuild: %+v, %v", row, err)
	}
	if small.VCPU != 2 || small.Memory != 4*config.GiB || !strings.Contains(small.Sizes, `"large"`) {
		t.Fatalf("the rebuild is of %d vCPU and %s, recording %q; want its golden's own size", small.VCPU,
			small.Memory, small.Sizes)
	}
	// PUBLISHED AFTER THE HARNESS'S GOLDEN OF ITS SHAPE, never at the same instant, so it is that
	// shape's newest by its time and not by its id.
	h.advance(time.Minute)
	h.carried(t, small.ID, true)
	h.pass(t)

	// THE SIZE IT BECOMES HAS A GOLDEN OF ITS OWN, with an operator's network of its own.
	h.advance(time.Minute)
	narrow := &workspace.Network{Allow: []string{"api.example.com"}, PreviewPorts: []uint16{}}
	ownLarge, err := h.req.BuildGolden(t.Context(), alloc.GoldenBuildRequest{Scope: netRepository, Image: h.image,
		VCPU: 2, Memory: 8 * config.GiB, RequestedBy: "test", Network: narrow}, DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden of large: %v", err)
	}
	h.carried(t, ownLarge.ID, true)

	// THE HEAD DROPS ITS SIZE: the first it declares is built, and the small golden stays published.
	h.advance(2 * time.Hour)
	h.changes.answers(rebuildLaterHead, false, goldenspec.Path)
	h.declaresAt(optedIn+"sizes:\n  - {name: large, vcpu: 2, memory: 8GiB}\n", rebuildLaterHead)
	h.pass(t)

	row = h.row(t)
	large, err := h.a.Golden(t.Context(), row.BuildingGolden)
	if err != nil || row.Replaces != small.ID {
		t.Fatalf("the rebuild after the size was dropped: %+v, %v", row, err)
	}
	if large.VCPU != 2 || large.Memory != 8*config.GiB {
		t.Fatalf("the rebuild is of %d vCPU and %s; want the size still declared", large.VCPU, large.Memory)
	}
	if large.Network != ownLarge.Network || large.Network == small.Network {
		t.Errorf("the rebuild's network is %q; want the large size's own, %q, never the small's, %q", large.Network,
			ownLarge.Network, small.Network)
	}
	h.carried(t, large.ID, true)
	h.pass(t)

	if got := h.row(t); got.LastOutcome != workspace.RebuildPublished || got.LastGolden != large.ID {
		t.Fatalf("after the publish, the row is %+v", got)
	}
	if st := goldenState(t, h, small.ID); st != workspace.GoldenPublished {
		t.Errorf("the dropped size's golden is %s; another size's rebuild retires none of it", st)
	}
}

// EVERY SIZE IS REBUILT AT ONE HEAD (#519): once one size's rebuild publishes at the head, the next
// size, still at the old commit, is compared again, plainly, never answered by the tag the last
// comparison of another golden earned.
func TestEverySizeIsRebuiltAtOneHead(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true})
	h.cfg.MaxVCPU, h.cfg.MaxMemory = 8, 16*config.GiB

	sized := optedIn + "sizes:\n  - {name: small, vcpu: 2, memory: 4GiB}\n  - {name: large, vcpu: 4, memory: 8GiB}\n"
	h.declaresAt(sized, appCommit)

	for _, shape := range []struct {
		vcpu   int
		memory config.ByteSize
	}{{2, 4 * config.GiB}, {4, 8 * config.GiB}} {
		h.advance(time.Minute)

		g, err := h.req.BuildGolden(ctx, alloc.GoldenBuildRequest{Scope: netRepository, Image: h.image,
			VCPU: shape.vcpu, Memory: shape.memory, RequestedBy: "test"}, DeclarationRead{})
		if err != nil {
			t.Fatalf("BuildGolden of %d vCPU: %v", shape.vcpu, err)
		}

		h.carried(t, g.ID, true)
	}

	h.advance(time.Minute)
	h.changes.answers(rebuildHead, false, goldenspec.Path)
	h.declaresAt(sized, rebuildHead)

	rebuilt := map[int]bool{}

	for round := range 2 {
		h.pass(t)

		row := h.row(t)
		if row.BuildingGolden == "" {
			t.Fatalf("round %d: nothing builds; the row is %+v, the reads %v", round, row, h.changes.reads())
		}

		g, err := h.a.Golden(ctx, row.BuildingGolden)
		if err != nil {
			t.Fatal(err)
		}

		rebuilt[g.VCPU] = true

		h.advance(time.Minute)
		h.carried(t, g.ID, true)
		h.advance(2 * time.Hour)
	}

	if !rebuilt[2] || !rebuilt[4] {
		t.Errorf("the sizes rebuilt at the head: %v; want both", rebuilt)
	}
}

// A SIZE WHOSE NEWEST GOLDEN IS OF ITS IMAGE ALONE HOLDS NO OTHER SIZE BACK (#519): it is passed over,
// and the repository's other sizes are compared and rebuilt.
func TestAPlainSizeHoldsNoOtherBack(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true})
	h.cfg.MaxVCPU, h.cfg.MaxMemory = 8, 16*config.GiB

	sized := optedIn + "sizes:\n  - {name: small, vcpu: 2, memory: 4GiB}\n  - {name: large, vcpu: 4, memory: 8GiB}\n"
	h.declaresAt(sized, appCommit)

	// THE SMALL SIZE'S NEWEST, PUBLISHED FIRST, OF ITS IMAGE ALONE.
	h.advance(time.Minute)
	plain, err := h.req.BuildGolden(ctx, alloc.GoldenBuildRequest{Scope: netRepository, Image: h.image, VCPU: 2,
		Memory: 4 * config.GiB, RequestedBy: "test"}, DeclarationRead{Plain: true})
	if err != nil {
		t.Fatalf("BuildGolden plain: %v", err)
	}
	h.carried(t, plain.ID, true)

	h.advance(time.Minute)
	large, err := h.req.BuildGolden(ctx, alloc.GoldenBuildRequest{Scope: netRepository, Image: h.image, VCPU: 4,
		Memory: 8 * config.GiB, RequestedBy: "test"}, DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden large: %v", err)
	}
	h.carried(t, large.ID, true)

	h.advance(time.Minute)
	h.changes.answers(rebuildHead, false, goldenspec.Path)
	h.declaresAt(sized, rebuildHead)
	h.pass(t)

	row := h.row(t)
	if row.BuildingGolden == "" || row.Replaces != large.ID {
		t.Fatalf("after a change, the row is %+v; want the large size rebuilt, replacing %s", row, large.ID)
	}
}

// A SIZE THE HEAD OWES NOTHING HOLDS NO OTHER SIZE BACK (#519): compared clean at a head, it is passed
// over for the next size, whose own comparison owes the rebuild.
func TestASizeComparedCleanIsPassedOver(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true})
	h.cfg.MaxVCPU, h.cfg.MaxMemory = 8, 16*config.GiB

	const newer = "4444444444444444444444444444444444444444"
	sized := optedIn + "sizes:\n  - {name: small, vcpu: 2, memory: 4GiB}\n  - {name: large, vcpu: 4, memory: 8GiB}\n"

	// SMALL, PUBLISHED FIRST, AT A COMMIT THAT HOLDS THE LOCKFILE'S CHANGE; LARGE LATER, AT ONE THAT DOES NOT.
	for _, build := range []struct {
		commit string
		vcpu   int
		memory config.ByteSize
	}{{newer, 2, 4 * config.GiB}, {appCommit, 4, 8 * config.GiB}} {
		h.advance(time.Minute)
		h.declaresAt(sized, build.commit)

		g, err := h.req.BuildGolden(ctx, alloc.GoldenBuildRequest{Scope: netRepository, Image: h.image,
			VCPU: build.vcpu, Memory: build.memory, RequestedBy: "test"}, DeclarationRead{})
		if err != nil {
			t.Fatalf("BuildGolden of %d vCPU: %v", build.vcpu, err)
		}

		h.carried(t, g.ID, true)
	}

	h.advance(time.Minute)
	h.declaresAt(sized, rebuildHead)
	h.changes.answers(rebuildHead, false)
	h.changes.mu.Lock()
	h.changes.byBase = map[string][]string{newer: {"README.md"}, appCommit: {"README.md", "package-lock.json"}}
	h.changes.mu.Unlock()

	h.pass(t)
	if row := h.row(t); row.BuildingGolden != "" || row.QueuedCommit != "" {
		t.Fatalf("after the small size's comparison, the row is %+v; want nothing owed", row)
	}

	h.advance(10 * time.Minute)
	h.pass(t)

	row := h.row(t)
	g, err := h.a.Golden(ctx, row.BuildingGolden)
	if err != nil || g.VCPU != 4 {
		t.Fatalf("after the large size's comparison, the row is %+v (%v); want the large size rebuilt", row, err)
	}
}

// EVERY SIZE'S CADENCE IS EVALUATED, WHATEVER THE TURN COMPARES (#519): a size whose comparison keeps
// failing, with no cadence of its own, never holds back the cadence of a size already at the head.
func TestEverySizesCadenceIsEvaluated(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true})
	h.cfg.MaxVCPU, h.cfg.MaxMemory = 8, 16*config.GiB

	sizes := "sizes:\n  - {name: small, vcpu: 2, memory: 4GiB}\n  - {name: large, vcpu: 4, memory: 8GiB}\n"

	// LARGE, PUBLISHED FIRST, AT AN OLD COMMIT AND WITH NO CADENCE; SMALL LATER, AT THE HEAD, EVERY DAY.
	for _, build := range []struct {
		declaration, commit string
		vcpu                int
		memory              config.ByteSize
	}{
		{appDeclaration + "rebuild: {when_changed: [package-lock.json]}\n" + sizes, appCommit, 4, 8 * config.GiB},
		{optedIn + sizes, rebuildHead, 2, 4 * config.GiB},
	} {
		h.advance(time.Minute)
		h.declaresAt(build.declaration, build.commit)

		g, err := h.req.BuildGolden(ctx, alloc.GoldenBuildRequest{Scope: netRepository, Image: h.image,
			VCPU: build.vcpu, Memory: build.memory, RequestedBy: "test"}, DeclarationRead{})
		if err != nil {
			t.Fatalf("BuildGolden of %d vCPU: %v", build.vcpu, err)
		}

		h.carried(t, g.ID, true)
	}

	// THE HEAD READ ONCE, then every comparison failing.
	h.changes.answers(rebuildHead, false)
	h.pass(t)
	if row := h.row(t); row.Head != rebuildHead || row.QueuedCommit != "" {
		t.Fatalf("after the first poll, the row is %+v; want the head read and nothing owed", row)
	}

	h.changes.fails(errors.New("GitHub could not compare"))
	h.advance(25 * time.Hour)
	h.pass(t)

	row := h.row(t)
	g, err := h.a.Golden(ctx, row.BuildingGolden)
	if err != nil || g.VCPU != 2 {
		t.Fatalf("a day later, the row is %+v (%v); want the small size's cadence rebuilt", row, err)
	}
}

// ONE SIZE'S REBUILD NEVER PUTS ANOTHER SIZE'S CADENCE OFF (#519): both due, the second is owed its own
// once the first's is published, counted from its own golden, never the repository's last rebuild.
func TestOneSizesRebuildPutsNoOthersCadenceOff(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true})
	h.cfg.MaxVCPU, h.cfg.MaxMemory = 8, 16*config.GiB

	sized := optedIn + "sizes:\n  - {name: small, vcpu: 2, memory: 4GiB}\n  - {name: large, vcpu: 4, memory: 8GiB}\n"
	h.declaresAt(sized, rebuildHead)

	for _, shape := range []struct {
		vcpu   int
		memory config.ByteSize
	}{{2, 4 * config.GiB}, {4, 8 * config.GiB}} {
		h.advance(time.Minute)

		g, err := h.req.BuildGolden(ctx, alloc.GoldenBuildRequest{Scope: netRepository, Image: h.image,
			VCPU: shape.vcpu, Memory: shape.memory, RequestedBy: "test"}, DeclarationRead{})
		if err != nil {
			t.Fatalf("BuildGolden of %d vCPU: %v", shape.vcpu, err)
		}

		h.carried(t, g.ID, true)
	}

	h.changes.answers(rebuildHead, false)
	h.pass(t)

	// A DAY ON, THE FIRST SIZE'S CADENCE IS REBUILT AND PUBLISHED.
	h.advance(25 * time.Hour)
	h.pass(t)

	first, err := h.a.Golden(ctx, h.row(t).BuildingGolden)
	if err != nil {
		t.Fatalf("the first cadence's rebuild: %+v, %v", h.row(t), err)
	}
	h.advance(time.Minute)
	h.carried(t, first.ID, true)

	// THE OTHER SIZE, AS DUE AS IT WAS, IS OWED ITS OWN ONCE MIN_INTERVAL HAS PASSED.
	h.advance(2 * time.Hour)
	h.pass(t)
	h.pass(t)

	row := h.row(t)
	second, err := h.a.Golden(ctx, row.BuildingGolden)
	if err != nil || second.VCPU == first.VCPU {
		t.Fatalf("after the first size's cadence, the row is %+v (%v); want the other size's own cadence rebuilt",
			row, err)
	}
}

// SIZES WHOSE CADENCE'S REBUILDS FAIL NEVER TAKE TURNS AHEAD OF ONE THAT HAS HAD NONE (#519): of three
// sizes due, each is owed its cadence once before any is owed it again, whatever became of the others'.
func TestFailingCadencesStarveNoSize(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true})
	h.cfg.MaxVCPU, h.cfg.MaxMemory = 8, 16*config.GiB

	sized := optedIn + "sizes:\n  - {name: small, vcpu: 1, memory: 2GiB}\n  - {name: medium, vcpu: 2, memory: 4GiB}\n" +
		"  - {name: large, vcpu: 4, memory: 8GiB}\n"
	h.declaresAt(sized, rebuildHead)

	for _, shape := range []struct {
		vcpu   int
		memory config.ByteSize
	}{{1, 2 * config.GiB}, {2, 4 * config.GiB}, {4, 8 * config.GiB}} {
		h.advance(time.Minute)

		g, err := h.req.BuildGolden(ctx, alloc.GoldenBuildRequest{Scope: netRepository, Image: h.image,
			VCPU: shape.vcpu, Memory: shape.memory, RequestedBy: "test"}, DeclarationRead{})
		if err != nil {
			t.Fatalf("BuildGolden of %d vCPU: %v", shape.vcpu, err)
		}

		h.carried(t, g.ID, true)
	}

	h.changes.answers(rebuildHead, false)
	h.pass(t)
	h.advance(25 * time.Hour)

	// EVERY CADENCE'S REBUILD FAILS: each size is owed it once in three.
	owed := map[int]bool{}

	for round := range 3 {
		h.pass(t)

		row := h.row(t)
		g, err := h.a.Golden(ctx, row.BuildingGolden)
		if err != nil {
			t.Fatalf("round %d: nothing builds; the row is %+v", round, row)
		}

		if owed[g.VCPU] {
			t.Fatalf("round %d: the %d vCPU size is owed its cadence again before every size has been", round,
				g.VCPU)
		}

		owed[g.VCPU] = true
		h.carried(t, g.ID, false)
		h.advance(2 * time.Hour)
		h.pass(t)
	}
}

// A CHANGE TO NOTHING THE REBUILD WATCHES OWES NOTHING, and the head it read is recorded; the
// next poll asks on GitHub's tag for it and compares nothing.
func TestAnUnwatchedChangeOwesNothing(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true, Poll: "5m"})
	h.changes.answers(rebuildHead, false, "README.md", "src/package-lock.json")

	h.pass(t)

	row := h.row(t)
	if row.QueuedCommit != "" || row.BuildingGolden != "" || row.Head != rebuildHead ||
		row.HeadETag != `"`+rebuildHead+`"` {
		t.Fatalf("after an unwatched change, the row is %+v", row)
	}

	// NOT DUE: the poll interval has not passed.
	h.advance(time.Minute)
	h.pass(t)

	if n := len(h.changes.reads()); n != 1 {
		t.Fatalf("GitHub was asked %d times inside one poll interval", n)
	}

	h.advance(5 * time.Minute)
	h.pass(t)

	reads := h.changes.reads()
	if len(reads) != 2 || reads[1] != [2]string{appCommit, `"` + rebuildHead + `"`} {
		t.Fatalf("reads = %v, want the second on the tag of the head read", reads)
	}
}

// A COMPARISON THAT CANNOT LIST EVERY FILE OWES A REBUILD, as truncated: a rebuild publishes
// only on a build that passed, so asking costs a build and never a golden.
func TestATruncatedComparisonOwesARebuild(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true})
	h.changes.answers(rebuildHead, true)
	h.declaresAt(optedIn, rebuildHead)

	h.pass(t)

	row := h.row(t)
	if row.BuildingGolden == "" || row.LastOutcome != "" {
		t.Fatalf("after a truncated comparison, the row is %+v", row)
	}

	g, err := h.a.Golden(t.Context(), row.BuildingGolden)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(g.RequestedBy, "("+string(workspace.RebuildTruncated)+")") {
		t.Fatalf("the rebuild was asked as %q, want it owed for a truncated comparison", g.RequestedBy)
	}
}

// A POLL THAT COULD NOT TELL OWES NOTHING and says why; the next that can tell clears it.
func TestAPollThatCouldNotTellOwesNothing(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true, Poll: "1m"})
	h.changes.answers(rebuildHead, false, "README.md")
	h.pass(t)

	h.changes.fails(errors.New("github: read the default branch's head: the request failed"))
	h.advance(time.Minute)
	h.pass(t)

	// THE HEAD LAST READ IS KEPT, which a cadence counts from.
	row := h.row(t)
	if row.QueuedCommit != "" || row.BuildingGolden != "" || !strings.Contains(row.PollDetail, "could not tell") ||
		row.Head != rebuildHead || row.HeadETag != `"`+rebuildHead+`"` {
		t.Fatalf("after a poll that could not tell, the row is %+v", row)
	}

	h.changes.answers(rebuildHead, false, "README.md")
	h.advance(time.Minute)
	h.pass(t)

	if got := h.row(t); got.PollDetail != "" || got.Head != rebuildHead {
		t.Fatalf("after a poll that could tell, the row is %+v", got)
	}
}

// WITH REBUILDS OFF, NOTHING IS ASKED OF GITHUB, whatever the declaration says.
func TestRebuildsOffAskNothing(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{})
	h.changes.answers(rebuildHead, false, "package-lock.json")

	h.pass(t)

	if n := len(h.changes.reads()); n != 0 {
		t.Fatalf("GitHub was asked %d times with rebuilds off", n)
	}

	if _, found, err := h.a.GoldenRebuildOf(t.Context(), netRepoID); err != nil || found {
		t.Fatalf("a row was recorded with rebuilds off: %v, %v", found, err)
	}
}

// A DECLARATION THAT NO LONGER OPTS IN IS REFUSED ITS REBUILD, recorded so, its golden kept;
// so is one the configured ceiling no longer admits.
func TestARebuildNoLongerAdmittedIsRefused(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		set  func(h *rebuildHarness)
		says string
	}{
		"a declaration that no longer opts in": {func(h *rebuildHarness) { h.declaresAt(appDeclaration, rebuildHead) },
			"does not say rebuild"},
		"an image no longer allowed": {func(h *rebuildHarness) {
			h.declaresAt(optedIn, rebuildHead)
			h.cfg.GoldenImages = []string{"another-image@verified"}
		}, "golden_images"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true})
			h.changes.answers(rebuildHead, false, ".billet/golden.yaml")
			tc.set(h)

			h.pass(t)

			row := h.row(t)
			if row.BuildingGolden != "" || row.QueuedCommit != "" || row.LastOutcome != workspace.RebuildRefused ||
				row.FailedHead != rebuildHead || !strings.Contains(row.LastDetail, tc.says) {
				t.Fatalf("the row is %+v, want a refusal saying %q", row, tc.says)
			}

			if st := goldenState(t, h, h.golden.ID); st != workspace.GoldenPublished {
				t.Fatalf("a refused rebuild left the golden %s", st)
			}
		})
	}
}

// A FAILED REBUILD KEEPS THE GOLDEN, and its head is not asked again for the same change; a
// later head is, once min_interval has passed since the last was asked.
func TestAFailedRebuildWaitsForANewerHeadAndItsInterval(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true, Poll: "1m", MinInterval: "1h"})
	h.changes.answers(rebuildHead, false, "package-lock.json")
	h.declaresAt(optedIn, rebuildHead)

	h.pass(t)

	first := h.row(t).BuildingGolden
	h.carried(t, first, false)

	h.advance(time.Minute)
	h.pass(t)

	row := h.row(t)
	if row.LastOutcome != workspace.RebuildFailed || row.FailedHead != rebuildHead || row.QueuedCommit != "" ||
		row.BuildingGolden != "" {
		t.Fatalf("after the failure, the row is %+v", row)
	}

	if st := goldenState(t, h, h.golden.ID); st != workspace.GoldenPublished {
		t.Fatalf("a failed rebuild left the golden %s", st)
	}

	h.changes.answers(rebuildLaterHead, false, "package-lock.json")
	h.declaresAt(optedIn, rebuildLaterHead)
	h.advance(time.Minute)
	h.pass(t)

	if row := h.row(t); row.QueuedCommit != rebuildLaterHead || row.BuildingGolden != "" {
		t.Fatalf("inside min_interval, the row is %+v", row)
	}

	h.advance(time.Hour)
	h.pass(t)

	if row := h.row(t); row.BuildingGolden == "" || row.BuildingGolden == first {
		t.Fatalf("past min_interval, the later head was not asked: %+v", row)
	}
}

// A CADENCE OWES A REBUILD AT THE HEAD LAST READ once the newest golden is that old, with
// nothing changed.
func TestACadenceRebuildsWithNothingChanged(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true})
	h.changes.answers(appCommit, false)

	h.pass(t)

	if row := h.row(t); row.QueuedCommit != "" || row.BuildingGolden != "" {
		t.Fatalf("before its cadence, the row is %+v", row)
	}

	// A DAY'S CADENCE IS A DAY: nothing at 23 hours.
	h.advance(23 * time.Hour)
	h.pass(t)

	if row := h.row(t); row.QueuedCommit != "" || row.BuildingGolden != "" {
		t.Fatalf("an hour before its cadence, the row is %+v", row)
	}

	h.advance(2 * time.Hour)
	h.pass(t)

	row := h.row(t)
	if row.BuildingGolden == "" {
		t.Fatalf("past its cadence, nothing was asked: %+v", row)
	}

	g, err := h.a.Golden(t.Context(), row.BuildingGolden)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(g.RequestedBy, string(workspace.RebuildCadence)) {
		t.Fatalf("the cadence's rebuild was asked as %q", g.RequestedBy)
	}
}

// A NETWORK THE OPERATOR NAMED IS KEPT; one the declaration declared is not, so the rebuild
// takes its new declaration's.
func TestARebuildKeepsOnlyTheOperatorsNetwork(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.declares(appDeclaration)

	declared := h.publish(t, nil)

	if got, err := operatorsNetwork(declared); err != nil || got != nil {
		t.Fatalf("a declared network read as the operator's: %+v, %v", got, err)
	}

	named := &workspace.Network{Allow: []string{"api.example.com"}}

	h.declares(appDeclaration)
	own := h.publish(t, named)

	got, err := operatorsNetwork(own)
	if err != nil || got == nil || len(got.Allow) != 1 || got.Allow[0] != "api.example.com" ||
		len(got.PreviewPorts) != 0 {
		t.Fatalf("an operator's network read as %+v, %v", got, err)
	}

	if got, err := operatorsNetwork(workspace.Golden{}); err != nil || got != nil {
		t.Fatalf("no network read as %+v, %v", got, err)
	}
}

// THE REBUILD LOOP IS BUILT OVER THE LEDGER, ITS CONFIGURATION AND GITHUB, or not at all.
func TestRebuildsNeedWhatTheyAsk(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)

	for name, build := range map[string]func() (*Rebuilds, error){
		"no ledger": func() (*Rebuilds, error) {
			return NewRebuilds(nil, h.cfg, &changesAccess{countingAccess: h.access}, nil)
		},
		"no configuration": func() (*Rebuilds, error) {
			return NewRebuilds(h.a, nil, &changesAccess{countingAccess: h.access}, nil)
		},
		"no GitHub": func() (*Rebuilds, error) { return NewRebuilds(h.a, h.cfg, nil, nil) },
	} {
		if _, err := build(); err == nil {
			t.Errorf("%s: NewRebuilds built a loop", name)
		}
	}
}

// A CADENCE REFUSED WAITS A WHOLE CADENCE, never asked again every pass: its declaration no longer
// opts in, so admission refuses it once, and nothing is read of GitHub again until the next.
func TestARefusedCadenceWaitsAWholeCadence(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true, MinInterval: "0s"})
	h.changes.answers(appCommit, false)
	h.pass(t)

	h.declaresAt(appDeclaration, appCommit)
	h.advance(25 * time.Hour)
	h.pass(t)

	refused := h.row(t)
	if refused.LastOutcome != workspace.RebuildRefused || refused.QueuedCommit != "" {
		t.Fatalf("past its cadence, the row is %+v, want refused", refused)
	}

	reads := h.access.read.Load()

	for range 5 {
		h.advance(30 * time.Second)
		h.pass(t)
	}

	if got := h.row(t); got.LastAt != refused.LastAt || got.QueuedCommit != "" {
		t.Fatalf("a refused cadence was asked again: %+v", got)
	}

	if n := h.access.read.Load(); n != reads {
		t.Fatalf("the declaration was read %d times more after its cadence was refused", n-reads)
	}
}

// A REPOSITORY WHOSE NAME NOW NAMES ANOTHER IS SAID SO, AND OWES NOTHING.
func TestAMovedRepositoryOwesNothing(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true})
	h.changes.fails(fmt.Errorf("%w: repository 9 now", github.ErrRepositoryMoved))

	h.pass(t)

	row := h.row(t)
	if !strings.Contains(row.PollDetail, "names another repository") || strings.Contains(row.PollDetail,
		"could not tell") || row.QueuedCommit != "" {
		t.Fatalf("the row is %+v", row)
	}
}

// GITHUB'S TAG IS SENT ONLY FOR THE COMMIT IT WAS COMPARED WITH: in the same process, against the
// same golden; a process that never compared, or a newer golden at another commit, asks plainly.
func TestATagIsSentOnlyForTheCommitItWasComparedWith(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true, Poll: "1m"})
	h.changes.answers(rebuildHead, false, "README.md")
	tag := `"` + rebuildHead + `"`

	h.pass(t)
	h.advance(time.Minute)
	h.pass(t)

	if reads := h.changes.reads(); len(reads) != 2 || reads[1] != [2]string{appCommit, tag} {
		t.Fatalf("reads = %v, want the second on the tag", reads)
	}

	// A RESTART asks plainly.
	again, err := NewRebuilds(h.a, h.cfg, h.changes, nil, WithRebuildClock(h.clock))
	if err != nil {
		t.Fatal(err)
	}

	if err := again.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}

	if reads := h.changes.reads(); reads[len(reads)-1] != [2]string{appCommit, ""} {
		t.Fatalf("after a restart, the read was %v, want plain", reads[len(reads)-1])
	}

	// A NEWER GOLDEN AT ANOTHER COMMIT is compared plainly, by the first loop too.
	h.declaresAt(optedIn, rebuildHead)
	newer := h.publish(t, nil)
	h.advance(time.Minute)
	h.pass(t)

	if reads := h.changes.reads(); reads[len(reads)-1] != [2]string{newer.ApplicationCommit, ""} {
		t.Fatalf("after a newer golden, the read was %v, want its commit asked plainly", reads[len(reads)-1])
	}
}

// AN OWED REBUILD DECIDED AGAINST A GOLDEN NO LONGER THE NEWEST IS DROPPED, never built for what
// the newest may hold, and decided again against the newest.
func TestARebuildOwedAgainstAnOlderGoldenIsDecidedAgain(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true, Poll: "1m", MinInterval: "1h"})

	// OWED, and held by min_interval behind a rebuild that failed at another head.
	h.changes.answers(rebuildHead, false, "package-lock.json")
	h.declaresAt(optedIn, rebuildHead)
	h.pass(t)
	h.carried(t, h.row(t).BuildingGolden, false)

	h.changes.answers(rebuildLaterHead, false, "package-lock.json")
	h.advance(time.Minute)
	h.pass(t)

	if row := h.row(t); row.QueuedCommit != rebuildLaterHead || row.QueuedAgainst != h.golden.ID {
		t.Fatalf("the row is %+v, want owed at the later head against %s", row, h.golden.ID)
	}

	// AN OPERATOR PUBLISHES A NEWER GOLDEN AT THAT HEAD.
	h.declaresAt(optedIn, rebuildLaterHead)
	newer := h.publish(t, nil)

	h.changes.answers(rebuildLaterHead, false)
	h.advance(time.Minute)
	h.pass(t)

	if row := h.row(t); row.QueuedCommit != "" || row.BuildingGolden != "" {
		t.Fatalf("an owed rebuild against an older golden survived a newer one: %+v", row)
	}

	h.advance(2 * time.Hour)
	h.pass(t)

	if row := h.row(t); row.BuildingGolden != "" || row.QueuedCommit != "" {
		t.Fatalf("the newer golden at the head was rebuilt: %+v", row)
	}

	if st := goldenState(t, h, newer.ID); st != workspace.GoldenPublished {
		t.Fatalf("the operator's golden is %s", st)
	}
}

// A REBUILD GITHUB COULD NOT ADMIT WAITS A POLL, never asking again every pass.
func TestARebuildGitHubCouldNotAdmitWaitsAPoll(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true, Poll: "5m"})
	h.changes.answers(rebuildHead, false, "package-lock.json")

	h.access.mu.Lock()
	h.access.goldenErr = fmt.Errorf("%w: the token source did not answer", github.ErrTokenUnavailable)
	h.access.mu.Unlock()

	h.pass(t)

	row := h.row(t)
	if row.QueuedCommit != rebuildHead || row.BuildingGolden != "" || row.LastOutcome != "" {
		t.Fatalf("after GitHub could not tell, the row is %+v, want still owed", row)
	}

	reads := h.access.read.Load()

	for range 5 {
		h.advance(30 * time.Second)
		h.pass(t)
	}

	if n := h.access.read.Load(); n != reads {
		t.Fatalf("an owed rebuild was admitted %d times more inside a poll", n-reads)
	}

	h.access.mu.Lock()
	h.access.goldenErr = nil
	h.access.mu.Unlock()
	h.declaresAt(optedIn, rebuildHead)

	h.advance(5 * time.Minute)
	h.pass(t)

	if row := h.row(t); row.BuildingGolden == "" {
		t.Fatalf("a poll later, the rebuild was not asked: %+v", row)
	}
}

// WHAT ENDED IS SETTLED WHATEVER THE POLICY SAYS NOW: a rebuild asked before rebuilds were turned
// off still publishes, and the golden it replaced is retired.
func TestARebuildIsSettledAfterRebuildsAreTurnedOff(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true})
	h.changes.answers(rebuildHead, false, "package-lock.json")
	h.declaresAt(optedIn, rebuildHead)
	h.pass(t)

	rebuilt := h.row(t).BuildingGolden
	if rebuilt == "" {
		t.Fatal("nothing was asked")
	}

	h.cfg.Goldens.Rebuild = false
	h.advance(time.Minute)
	h.carried(t, rebuilt, true)
	h.pass(t)

	if row := h.row(t); row.LastOutcome != workspace.RebuildPublished || row.BuildingGolden != "" {
		t.Fatalf("with rebuilds off, the row is %+v", row)
	}

	if st := goldenState(t, h, h.golden.ID); st != workspace.GoldenRetired {
		t.Fatalf("the replaced golden is %s, want retired", st)
	}
}

// A SPENT CAP ASKS GITHUB NOTHING: with another repository's rebuild building at a cap of one, an
// owed rebuild is not admitted, its declaration unread, and stays owed.
func TestASpentCapAsksGitHubNothing(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true, MaxConcurrentBuilds: 1})

	other := h.golden
	other.RepositoryID, other.Scope = netRepoID+1, "acme/other"

	if _, err := h.a.QueueGoldenRebuild(t.Context(), other.RepositoryID, other.Scope, rebuildHead,
		workspace.RebuildChanged, "g0"); err != nil {
		t.Fatal(err)
	}

	if _, err := h.a.RequestGoldenRebuild(t.Context(), alloc.GoldenBuildRequest{Scope: other.Scope,
		RepositoryID: other.RepositoryID, Image: netImage, VCPU: 2, Memory: 4 * config.GiB,
		RequestedBy: "test"}, rebuildHead, "g0", 1); err != nil {
		t.Fatalf("the other repository's rebuild: %v", err)
	}

	h.changes.answers(rebuildHead, false, "package-lock.json")
	reads := h.access.read.Load()

	h.pass(t)

	if row := h.row(t); row.QueuedCommit != rebuildHead || row.BuildingGolden != "" {
		t.Fatalf("at a spent cap, the row is %+v, want still owed", row)
	}

	if n := h.access.read.Load(); n != reads {
		t.Fatalf("at a spent cap, the declaration was read %d times", n-reads)
	}
}

// A DECLARATION READ FROM ANOTHER REPOSITORY, a rename between two reads, leaves the rebuild owed
// to be asked again, never refused.
func TestADeclarationReadElsewhereLeavesItOwed(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true})
	h.changes.answers(rebuildHead, false, "package-lock.json")

	h.access.mu.Lock()
	h.access.golden = github.GoldenFile{RepositoryID: netRepoID + 1, Repository: netRepository, Commit: rebuildHead,
		Raw: []byte(optedIn), Found: true}
	h.access.mu.Unlock()

	h.pass(t)

	if row := h.row(t); row.QueuedCommit != rebuildHead || row.LastOutcome != "" || row.FailedHead != "" {
		t.Fatalf("after a declaration read elsewhere, the row is %+v, want still owed", row)
	}
}

// A REBUILD THE LEDGER WILL NOT RECORD, its admissions sealed, waits a poll: the owed rebuild
// stays owed, the pass says why, and GitHub is not asked again every pass for a build the ledger
// still refuses.
func TestARebuildTheLedgerRefusesWaitsAPoll(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true, Poll: "5m"})
	h.changes.answers(rebuildHead, false, "package-lock.json")
	h.declaresAt(optedIn, rebuildHead)

	if _, err := h.db.Seal(t.Context(), state.SealRequest{Provenance: state.ProvenanceOperator,
		Reason: "replacing a disk", Actor: "ops@example.com"}); err != nil {
		t.Fatalf("Seal: %v", err)
	}

	if err := h.r.Pass(t.Context()); !errors.Is(err, alloc.ErrAdmissionSealed) {
		t.Fatalf("Pass = %v, want the ledger's seal", err)
	}

	if row := h.row(t); row.QueuedCommit != rebuildHead || row.LastOutcome != "" || row.BuildingGolden != "" {
		t.Fatalf("the row is %+v, want still owed", row)
	}

	reads := h.access.read.Load()

	for range 5 {
		h.advance(30 * time.Second)

		if err := h.r.Pass(t.Context()); err != nil {
			t.Fatalf("a pass inside the poll: %v", err)
		}
	}

	if n := h.access.read.Load(); n != reads {
		t.Fatalf("the declaration was read %d times more inside a poll", n-reads)
	}
}

// A FAILURE TO ASK GITHUB IS NOT ITS NO: a rebuild whose declaration could not be read, for a
// reason GitHub never gave, stays owed and waits a poll; GitHub's definite answers are refused.
func TestARebuildGitHubWasNotAskedAboutWaits(t *testing.T) {
	t.Parallel()

	local := errors.New("read the workspaces App's key: input/output error")

	for name, tc := range map[string]struct {
		err   error
		waits bool
	}{
		"a local failure":        {fmt.Errorf("%w: %w: x: %w", alloc.ErrWorkspaceRefused, ErrNotAsked, local), true},
		"could-not-tell":         {fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, github.ErrTokenUnavailable), true},
		"a rename between reads": {fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, ErrReadElsewhere), true},
		"a file GitHub refuses": {fmt.Errorf("%w: %w: %w", alloc.ErrWorkspaceRefused, ErrNotAsked,
			github.ErrFileRefused), false},
		"a repository not reached": {fmt.Errorf("%w: %w: %w", alloc.ErrWorkspaceRefused, ErrNotAsked,
			github.ErrNotCovered), false},
		"the configuration's no": {fmt.Errorf("%w: image x is not in golden_images", alloc.ErrWorkspaceRefused), false},
		"GitHub's 451": {fmt.Errorf("%w: %w: %w", alloc.ErrWorkspaceRefused, ErrNotAsked,
			&github.APIError{Status: http.StatusUnavailableForLegalReasons}), false},
		"GitHub's 401": {fmt.Errorf("%w: %w: %w", alloc.ErrWorkspaceRefused, ErrNotAsked,
			&github.APIError{Status: http.StatusUnauthorized}), true},
		"none": {nil, false},
	} {
		if got := AdmissionWaits(tc.err); got != tc.waits {
			t.Errorf("%s: AdmissionWaits = %v, want %v", name, got, tc.waits)
		}
	}

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true})
	h.changes.answers(rebuildHead, false, "package-lock.json")

	h.access.mu.Lock()
	h.access.resolveErr = local
	h.access.mu.Unlock()

	h.pass(t)

	if row := h.row(t); row.QueuedCommit != rebuildHead || row.LastOutcome != "" || row.FailedHead != "" {
		t.Fatalf("a rebuild whose repository could not be resolved is %+v, want still owed", row)
	}
}
