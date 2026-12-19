package alloc

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

const (
	rebuildRepo  = int64(7777)
	rebuildScope = "acme/test"
	headTwo      = "2222222222222222222222222222222222222222"
	headThree    = "3333333333333333333333333333333333333333"
	aRebuild     = `{"when_changed":["go.sum"]}`
)

// rebuildRequest is the request a rebuild of acme/test asks: its application read at commit,
// with its rebuild.
func rebuildRequest(t *testing.T, commit string) GoldenBuildRequest {
	t.Helper()

	return GoldenBuildRequest{Scope: rebuildScope, RepositoryID: rebuildRepo, Image: wsImage, VCPU: 2,
		Memory: 4 * config.GiB, RequestedBy: "rebuild", Application: anApplication(t), ApplicationCommit: commit,
		ApplicationDigest: appDigest, Rebuild: aRebuild}
}

// builtAndPublished carries a golden's build through every step the controller takes to its
// publish.
func builtAndPublished(t *testing.T, a *Allocator, g workspace.Golden) workspace.Golden {
	t.Helper()

	return builtReadAndPublished(t, a, g, 0)
}

// builtReadAndPublished is builtAndPublished with its disk read at disk before it is published, as its
// capture reads it (#516); 0 reads none.
func builtReadAndPublished(t *testing.T, a *Allocator, g workspace.Golden, disk int64) workspace.Golden {
	t.Helper()

	ctx := t.Context()

	b, err := a.WorkspaceCompute(ctx, g.BuilderCompute)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, wsHolder)
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if epoch, err = a.MarkComputeRunning(ctx, b.ID, epoch); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}

	if err := a.RecordGoldenEvidence(ctx, b.ID, epoch, wsHolder, wsDeployment, evidenceFor(g, b.ID)); err != nil {
		t.Fatalf("RecordGoldenEvidence: %v", err)
	}

	if err := a.MarkComputeGone(ctx, b.ID, epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if disk > 0 {
		if err := a.RecordGoldenDiskBytes(ctx, g.ID, disk); err != nil {
			t.Fatalf("RecordGoldenDiskBytes: %v", err)
		}
	}

	if err := a.PublishGolden(ctx, g.ID); err != nil {
		t.Fatalf("PublishGolden: %v", err)
	}

	return goldenOf(t, a, g.ID)
}

// operatorsGolden is acme/test's golden as an operator built it, published.
func operatorsGolden(t *testing.T, a *Allocator) workspace.Golden {
	t.Helper()

	g, _, err := a.RequestGoldenBuild(t.Context(), rebuildRequest(t, appCommit))
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	return builtAndPublished(t, a, g)
}

func rebuildOf(t *testing.T, a *Allocator) workspace.GoldenRebuild {
	t.Helper()

	r, found, err := a.GoldenRebuildOf(t.Context(), rebuildRepo)
	if err != nil || !found {
		t.Fatalf("GoldenRebuildOf = %v, %v", found, err)
	}

	return r
}

func goldenCount(t *testing.T, a *Allocator) int {
	t.Helper()

	all, err := a.Goldens(t.Context(), true, 1000)
	if err != nil {
		t.Fatalf("Goldens: %v", err)
	}

	return len(all)
}

// A REBUILD OWED IS ASKED ONCE, its golden recorded with the row's move to building; once
// published, the golden it replaced is retired in the same transaction, and the row says so
// (#1588).
func TestARebuildIsAskedOnceAndRetiresWhatItReplaced(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	old := operatorsGolden(t, a)

	if old.Rebuild != aRebuild {
		t.Fatalf("the golden recorded rebuild %q, want %q", old.Rebuild, aRebuild)
	}

	queued, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, headTwo, workspace.RebuildChanged, old.ID)
	if err != nil || !queued {
		t.Fatalf("QueueGoldenRebuild = %v, %v", queued, err)
	}

	if r := rebuildOf(t, a); r.QueuedCommit != headTwo || r.QueuedReason != workspace.RebuildChanged ||
		r.QueuedAgainst != old.ID {
		t.Fatalf("the row owes %+v", r)
	}

	g, err := a.RequestGoldenRebuild(ctx, rebuildRequest(t, headTwo), headTwo, old.ID, 1)
	if err != nil {
		t.Fatalf("RequestGoldenRebuild: %v", err)
	}

	r := rebuildOf(t, a)
	if r.BuildingGolden != g.ID || r.Replaces != old.ID || r.QueuedCommit != "" || r.StartedAt == "" {
		t.Fatalf("the row after the ask: %+v", r)
	}

	// ASKED ONCE: the same owed head again writes nothing, its golden among it.
	before := goldenCount(t, a)
	if _, err := a.RequestGoldenRebuild(ctx, rebuildRequest(t, headTwo), headTwo, old.ID, 1); !errors.Is(err,
		ErrWorkspaceRefused) {
		t.Fatalf("a second ask = %v, want ErrWorkspaceRefused", err)
	}

	if after := goldenCount(t, a); after != before {
		t.Fatalf("a refused ask recorded %d goldens more", after-before)
	}

	// STILL BUILDING, nothing is settled.
	if got, err := a.SettleGoldenRebuild(ctx, rebuildRepo); err != nil || got.Outcome != "" {
		t.Fatalf("SettleGoldenRebuild while building = %+v, %v", got, err)
	}

	builtAndPublished(t, a, g)

	got, err := a.SettleGoldenRebuild(ctx, rebuildRepo)
	if err != nil {
		t.Fatalf("SettleGoldenRebuild: %v", err)
	}

	if got.Outcome != workspace.RebuildPublished || got.Golden != g.ID || got.Retired != old.ID {
		t.Fatalf("settled %+v", got)
	}

	if st := goldenOf(t, a, old.ID).State; st != workspace.GoldenRetired {
		t.Fatalf("the replaced golden is %s, want retired", st)
	}

	if st := goldenOf(t, a, g.ID).State; st != workspace.GoldenPublished {
		t.Fatalf("the rebuild's golden is %s, want published", st)
	}

	r = rebuildOf(t, a)
	if r.BuildingGolden != "" || r.LastGolden != g.ID || r.LastOutcome != workspace.RebuildPublished ||
		!strings.Contains(r.LastDetail, old.ID) || r.FailedHead != "" {
		t.Fatalf("the row after the publish: %+v", r)
	}

	// SETTLED ONCE.
	if again, err := a.SettleGoldenRebuild(ctx, rebuildRepo); err != nil || again.Outcome != "" {
		t.Fatalf("settling again = %+v, %v", again, err)
	}
}

// A FAILED REBUILD LEAVES THE NEWEST AS IT IS, and its head is owed no rebuild for a change
// again; a newer head is, and so is a cadence at the same head.
func TestAFailedRebuildKeepsTheNewestAndIsNotAskedAgainAtItsHead(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	old := operatorsGolden(t, a)

	if _, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, headTwo, workspace.RebuildTruncated,
		old.ID); err != nil {
		t.Fatal(err)
	}

	g, err := a.RequestGoldenRebuild(ctx, rebuildRequest(t, headTwo), headTwo, old.ID, 1)
	if err != nil {
		t.Fatalf("RequestGoldenRebuild: %v", err)
	}

	if err := a.FailGolden(ctx, g.ID, workspace.GoldenBuilding, "its guest refused at its hold: build"); err != nil {
		t.Fatal(err)
	}

	got, err := a.SettleGoldenRebuild(ctx, rebuildRepo)
	if err != nil || got.Outcome != workspace.RebuildFailed {
		t.Fatalf("SettleGoldenRebuild = %+v, %v", got, err)
	}

	if st := goldenOf(t, a, old.ID).State; st != workspace.GoldenPublished {
		t.Fatalf("a failed rebuild left the newest %s", st)
	}

	r := rebuildOf(t, a)
	if r.FailedHead != headTwo || r.LastOutcome != workspace.RebuildFailed ||
		!strings.Contains(r.LastDetail, "refused at its hold") {
		t.Fatalf("the row after the failure: %+v", r)
	}

	for _, c := range []struct {
		head   string
		reason workspace.RebuildReason
		want   bool
	}{
		{headTwo, workspace.RebuildChanged, false},
		{headTwo, workspace.RebuildTruncated, false},
		{headTwo, workspace.RebuildCadence, true},
		{headThree, workspace.RebuildChanged, true},
	} {
		queued, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, c.head, c.reason, old.ID)
		if err != nil || queued != c.want {
			t.Errorf("owed at %s for %s = %v, %v; want %v", c.head[:4], c.reason, queued, err, c.want)
		}
	}
}

// ONE BUILDS A REPOSITORY, AND NOTHING IS OWED WHILE IT DOES: its golden, once published, is the
// newest a later change is decided against, so a change it already holds is never built twice.
func TestNothingIsOwedWhileARebuildBuilds(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	old := operatorsGolden(t, a)

	if _, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, headTwo, workspace.RebuildChanged,
		old.ID); err != nil {
		t.Fatal(err)
	}

	g, err := a.RequestGoldenRebuild(ctx, rebuildRequest(t, headTwo), headTwo, old.ID, 4)
	if err != nil {
		t.Fatal(err)
	}

	for _, reason := range []workspace.RebuildReason{workspace.RebuildChanged, workspace.RebuildTruncated,
		workspace.RebuildCadence} {
		if queued, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, headThree, reason,
			old.ID); err != nil || queued {
			t.Fatalf("owing %s while one builds = %v, %v; want nothing owed", reason, queued, err)
		}
	}

	if _, err := a.RequestGoldenRebuild(ctx, rebuildRequest(t, headThree), headThree, old.ID, 4); !errors.Is(err,
		ErrWorkspaceRefused) {
		t.Fatalf("a second rebuild while one builds = %v, want ErrWorkspaceRefused", err)
	}

	builtAndPublished(t, a, g)

	if _, err := a.SettleGoldenRebuild(ctx, rebuildRepo); err != nil {
		t.Fatal(err)
	}

	if queued, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, headThree, workspace.RebuildChanged,
		g.ID); err != nil || !queued {
		t.Fatalf("owing a newer head once settled = %v, %v", queued, err)
	}

	if _, err := a.RequestGoldenRebuild(ctx, rebuildRequest(t, headThree), headThree, g.ID, 4); err != nil {
		t.Fatalf("the newer head's rebuild: %v", err)
	}
}

// AN OWED REBUILD IS DROPPED WITHOUT AN OUTCOME, its head owed again later: only the one owed.
func TestAnOwedRebuildIsDroppedWithoutAnOutcome(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)

	if _, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, headTwo, workspace.RebuildChanged,
		"g0"); err != nil {
		t.Fatal(err)
	}

	if dropped, err := a.DropGoldenRebuild(ctx, rebuildRepo, headThree); err != nil || dropped {
		t.Fatalf("dropping a head not owed = %v, %v", dropped, err)
	}

	if dropped, err := a.DropGoldenRebuild(ctx, rebuildRepo, headTwo); err != nil || !dropped {
		t.Fatalf("DropGoldenRebuild = %v, %v", dropped, err)
	}

	r := rebuildOf(t, a)
	if r.QueuedCommit != "" || r.QueuedAgainst != "" || r.LastOutcome != "" || r.FailedHead != "" {
		t.Fatalf("the row after the drop: %+v", r)
	}

	if queued, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, headTwo, workspace.RebuildChanged,
		"g1"); err != nil || !queued {
		t.Fatalf("owing the dropped head again = %v, %v", queued, err)
	}
}

// A REBUILD PUBLISHED AFTER ANOTHER GOLDEN OF ITS REPOSITORY, published since it was asked, is
// retired itself, and the newer golden stays the newest; one published and retired before its
// settle is published, retiring nothing.
func TestARebuildSupersededWhileItBuiltIsRetiredItself(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	old := operatorsGolden(t, a)

	if _, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, headTwo, workspace.RebuildChanged,
		old.ID); err != nil {
		t.Fatal(err)
	}

	g, err := a.RequestGoldenRebuild(ctx, rebuildRequest(t, headTwo), headTwo, old.ID, 4)
	if err != nil {
		t.Fatal(err)
	}

	operators := operatorsGolden(t, a)
	builtAndPublished(t, a, g)

	got, err := a.SettleGoldenRebuild(ctx, rebuildRepo)
	if err != nil {
		t.Fatal(err)
	}

	if got.Outcome != workspace.RebuildSuperseded || got.Retired != g.ID {
		t.Fatalf("settled %+v, want the rebuild superseded and retired", got)
	}

	for id, want := range map[string]workspace.GoldenState{g.ID: workspace.GoldenRetired,
		operators.ID: workspace.GoldenPublished, old.ID: workspace.GoldenRetired} {
		if st := goldenOf(t, a, id).State; st != want {
			t.Errorf("golden %s is %s, want %s", id, st, want)
		}
	}

	if r := rebuildOf(t, a); r.LastOutcome != workspace.RebuildSuperseded || !strings.Contains(r.LastDetail,
		operators.ID) {
		t.Fatalf("the row: %+v", r)
	}

	// PUBLISHED, THEN RETIRED BY AN OPERATOR BEFORE ITS SETTLE: published, nothing retired for it.
	if _, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, headThree, workspace.RebuildChanged,
		operators.ID); err != nil {
		t.Fatal(err)
	}

	second, err := a.RequestGoldenRebuild(ctx, rebuildRequest(t, headThree), headThree, operators.ID, 4)
	if err != nil {
		t.Fatal(err)
	}

	builtAndPublished(t, a, second)

	if err := a.RetireGolden(ctx, second.ID); err != nil {
		t.Fatal(err)
	}

	got, err = a.SettleGoldenRebuild(ctx, rebuildRepo)
	if err != nil || got.Outcome != workspace.RebuildPublished || got.Retired != "" {
		t.Fatalf("settling a rebuild retired before its settle = %+v, %v", got, err)
	}

	if st := goldenOf(t, a, operators.ID).State; st != workspace.GoldenPublished {
		t.Fatalf("the golden it replaced is %s, want published still", st)
	}

	if r := rebuildOf(t, a); r.FailedHead != "" {
		t.Fatalf("a rebuild that published recorded a failed head: %+v", r)
	}
}

// THE DEPLOYMENT'S CAP IS COUNTED IN THE TRANSACTION THAT SPENDS IT: a rebuild past it writes
// nothing, its row still owing it.
func TestARebuildPastTheCapWritesNothing(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	old := operatorsGolden(t, a)

	const otherRepo = int64(8888)

	other := rebuildRequest(t, headTwo)
	other.Scope, other.RepositoryID = "acme/other", otherRepo

	for _, r := range []struct {
		id    int64
		scope string
	}{{rebuildRepo, rebuildScope}, {otherRepo, "acme/other"}} {
		if _, err := a.QueueGoldenRebuild(ctx, r.id, r.scope, headTwo, workspace.RebuildChanged, old.ID); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := a.RequestGoldenRebuild(ctx, rebuildRequest(t, headTwo), headTwo, old.ID, 1); err != nil {
		t.Fatal(err)
	}

	before := goldenCount(t, a)

	if _, err := a.RequestGoldenRebuild(ctx, other, headTwo, "", 1); !errors.Is(err, ErrRebuildsAtCap) {
		t.Fatalf("a rebuild past the cap = %v, want ErrRebuildsAtCap", err)
	}

	if after := goldenCount(t, a); after != before {
		t.Fatalf("a rebuild past the cap recorded %d goldens", after-before)
	}

	r, _, err := a.GoldenRebuildOf(ctx, otherRepo)
	if err != nil || r.QueuedCommit != headTwo || r.BuildingGolden != "" {
		t.Fatalf("the refused repository's row: %+v, %v", r, err)
	}

	if _, err := a.RequestGoldenRebuild(ctx, other, headTwo, "", 2); err != nil {
		t.Fatalf("under a cap of two: %v", err)
	}
}

// A REFUSED REBUILD IS RECORDED AND OWED NO MORE AT ITS HEAD; only the one owed is refused.
func TestARefusedRebuildIsRecorded(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)

	if _, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, headTwo, workspace.RebuildCadence,
		"g0"); err != nil {
		t.Fatal(err)
	}

	if refused, err := a.RefuseGoldenRebuild(ctx, rebuildRepo, headThree, "not owed"); err != nil || refused {
		t.Fatalf("refusing a head not owed = %v, %v", refused, err)
	}

	if refused, err := a.RefuseGoldenRebuild(ctx, rebuildRepo, headTwo,
		"its declaration no longer says rebuild"); err != nil || !refused {
		t.Fatalf("RefuseGoldenRebuild = %v, %v", refused, err)
	}

	r := rebuildOf(t, a)
	if r.QueuedCommit != "" || r.LastOutcome != workspace.RebuildRefused || r.FailedHead != headTwo ||
		r.LastDetail != "its declaration no longer says rebuild" {
		t.Fatalf("the row after the refusal: %+v", r)
	}
}

// WHAT A ROW IS OWED IS HELD TO ITS WORDS, and a golden's rebuild to its declaration's.
func TestARebuildIsHeldToItsWords(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	for name, c := range map[string]struct {
		id      int64
		commit  string
		reason  workspace.RebuildReason
		against string
	}{
		"no repository id":  {0, headTwo, workspace.RebuildChanged, "g0"},
		"a short commit":    {rebuildRepo, "2222", workspace.RebuildChanged, "g0"},
		"a reason unknown":  {rebuildRepo, headTwo, "whim", "g0"},
		"against no golden": {rebuildRepo, headTwo, workspace.RebuildChanged, ""},
	} {
		if _, err := a.QueueGoldenRebuild(ctx, c.id, rebuildScope, c.commit, c.reason, c.against); !errors.Is(err,
			ErrWorkspaceRefused) {
			t.Errorf("%s: QueueGoldenRebuild = %v, want ErrWorkspaceRefused", name, err)
		}
	}

	plain := rebuildRequest(t, appCommit)
	plain.Application, plain.ApplicationCommit, plain.ApplicationDigest = "", "", ""

	bad := rebuildRequest(t, appCommit)
	bad.Rebuild = `{"when_changed":["/etc/passwd"]}`

	for name, req := range map[string]GoldenBuildRequest{"a rebuild with no declaration": plain,
		"a rebuild the rules refuse": bad} {
		if _, _, err := a.RequestGoldenBuild(ctx, req); !errors.Is(err, ErrWorkspaceRefused) {
			t.Errorf("%s: RequestGoldenBuild = %v, want ErrWorkspaceRefused", name, err)
		}
	}

	if goldenCount(t, a) != 0 {
		t.Fatal("a refused golden was recorded")
	}
}

// THE CAP COUNTS REBUILDS ALONE: an operator's build still building takes none of it.
func TestAnOperatorsBuildTakesNoneOfTheCap(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	old := operatorsGolden(t, a)

	if _, _, err := a.RequestGoldenBuild(ctx, rebuildRequest(t, appCommit)); err != nil {
		t.Fatalf("an operator's build: %v", err)
	}

	if _, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, headTwo, workspace.RebuildChanged,
		old.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := a.RequestGoldenRebuild(ctx, rebuildRequest(t, headTwo), headTwo, old.ID, 1); err != nil {
		t.Fatalf("a rebuild beside an operator's build at a cap of one: %v", err)
	}

	if n, err := a.GoldenRebuildsBuilding(ctx); err != nil || n != 1 {
		t.Fatalf("GoldenRebuildsBuilding = %d, %v; want 1", n, err)
	}

	if _, err := a.RequestGoldenRebuild(ctx, rebuildRequest(t, headTwo), headTwo, old.ID, 0); !errors.Is(err,
		ErrWorkspaceRefused) {
		t.Fatalf("a cap of none = %v, want ErrWorkspaceRefused", err)
	}
}

// TWO GOLDENS PUBLISHED AT ONE INSTANT: the earlier-made is the newest, as a create reads it, and a
// rebuild that published with the golden it replaced retires nothing.
func TestARebuildPublishedWithWhatItReplacedRetiresNothing(t *testing.T) {
	ctx := t.Context()

	var mu sync.Mutex

	at := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		return at
	}

	a, _ := newWorkspaceAllocator(t, WithClock(clock))
	registerApplicationBuilder(t, a)

	// THE GOLDEN IT REPLACES IS MADE FIRST, and both are published at one later instant.
	oldBuild, _, err := a.RequestGoldenBuild(ctx, rebuildRequest(t, appCommit))
	if err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	at = at.Add(time.Minute)
	mu.Unlock()

	old := builtAndPublished(t, a, oldBuild)

	if _, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, headTwo, workspace.RebuildChanged,
		old.ID); err != nil {
		t.Fatal(err)
	}

	g, err := a.RequestGoldenRebuild(ctx, rebuildRequest(t, headTwo), headTwo, old.ID, 1)
	if err != nil {
		t.Fatal(err)
	}

	if g.CreatedAt == old.CreatedAt {
		t.Fatalf("the two were made at one instant (%s), so their order is their ids'", g.CreatedAt)
	}

	builtAndPublished(t, a, g)

	if p := goldenOf(t, a, g.ID).PublishedAt; p != old.PublishedAt {
		t.Fatalf("the rebuild published at %s, the golden it replaced at %s; want one instant", p, old.PublishedAt)
	}

	got, err := a.SettleGoldenRebuild(ctx, rebuildRepo)
	if err != nil || got.Outcome != workspace.RebuildPublished || got.Retired != "" {
		t.Fatalf("settled %+v, %v; want published, nothing retired", got, err)
	}

	if st := goldenOf(t, a, old.ID).State; st != workspace.GoldenPublished {
		t.Fatalf("the newest golden was retired: %s", st)
	}
}

// ONLY A GOLDEN ASKED AND PUBLISHED SINCE THE REBUILD WAS ASKED SUPERSEDES IT: an older one still
// published, and one asked before it though published after, hold older content, and the
// rebuild settles published, retiring what it replaced.
func TestOnlyAGoldenAskedSinceSupersedesARebuild(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	older := operatorsGolden(t, a)
	replaced := operatorsGolden(t, a)

	// ASKED BEFORE THE REBUILD, published after it was asked.
	early, _, err := a.RequestGoldenBuild(ctx, rebuildRequest(t, appCommit))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, headTwo, workspace.RebuildChanged,
		replaced.ID); err != nil {
		t.Fatal(err)
	}

	g, err := a.RequestGoldenRebuild(ctx, rebuildRequest(t, headTwo), headTwo, replaced.ID, 4)
	if err != nil {
		t.Fatal(err)
	}

	builtAndPublished(t, a, early)
	builtAndPublished(t, a, g)

	got, err := a.SettleGoldenRebuild(ctx, rebuildRepo)
	if err != nil || got.Outcome != workspace.RebuildPublished || got.Retired != replaced.ID {
		t.Fatalf("settled %+v, %v; want published, retiring %s", got, err, replaced.ID)
	}

	for id, want := range map[string]workspace.GoldenState{g.ID: workspace.GoldenPublished,
		older.ID: workspace.GoldenPublished, early.ID: workspace.GoldenPublished} {
		if st := goldenOf(t, a, id).State; st != want {
			t.Errorf("golden %s is %s, want %s", id, st, want)
		}
	}
}

// UNDER A STORAGE LIMIT A GOLDEN WHOSE DISK IS UNREAD IS NEVER PUBLISHED (#516): every create from it
// would be refused, and published it would be its repository's newest, displacing the read golden it
// replaces. A rebuild so is retired instead, its copy recorded for its removal, and settled failed at
// its head; the read golden it would have replaced stays published. One whose disk was read replaces it
// as any rebuild does, and with no limit an unread one is published as before.
func TestUnderAStorageLimitAnUnreadGoldenIsNeverPublished(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t, WithStorageLimits(StorageLimits{Deployment: int64(config.TiB)}))
	registerApplicationBuilder(t, a)
	registerRootReader(t, a)

	first, _, err := a.RequestGoldenBuild(ctx, rebuildRequest(t, appCommit))
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	old := builtReadAndPublished(t, a, first, int64(8*config.GiB))
	if old.State != workspace.GoldenPublished {
		t.Fatalf("a read golden under a limit is %s, want published", old.State)
	}

	if queued, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, headTwo, workspace.RebuildChanged,
		old.ID); err != nil || !queued {
		t.Fatalf("QueueGoldenRebuild = %v, %v", queued, err)
	}

	g, err := a.RequestGoldenRebuild(ctx, rebuildRequest(t, headTwo), headTwo, old.ID, 1)
	if err != nil {
		t.Fatalf("RequestGoldenRebuild: %v", err)
	}

	if got := builtAndPublished(t, a, g); got.State != workspace.GoldenRetired || got.PublishedAt != "" ||
		!strings.Contains(got.Detail, "its disk was not read") {
		t.Fatalf("an unread rebuild under a limit is %s (published %q, %q), want retired unpublished, saying why",
			got.State, got.PublishedAt, got.Detail)
	}

	if copies, err := a.GoldenCopies(ctx, g.ID); err != nil || len(copies) != 1 ||
		copies[g.Node] != workspace.CopyPresent {
		t.Errorf("the unread golden's copies are %v (%v), want its node's, for its removal", copies, err)
	}

	got, err := a.SettleGoldenRebuild(ctx, rebuildRepo)
	if err != nil || got.Outcome != workspace.RebuildFailed || got.Golden != g.ID || got.Retired != "" {
		t.Fatalf("settled %+v (%v), want the unread rebuild failed, retiring nothing", got, err)
	}

	if st := goldenOf(t, a, old.ID).State; st != workspace.GoldenPublished {
		t.Errorf("the read golden it would have replaced is %s, want it still published", st)
	}

	if r := rebuildOf(t, a); r.FailedHead != headTwo || !strings.Contains(r.LastDetail, "its disk was not read") {
		t.Errorf("the row after the unread rebuild: %+v", r)
	}

	// ONE WHOSE DISK WAS READ REPLACES IT AS ANY REBUILD DOES.
	if queued, err := a.QueueGoldenRebuild(ctx, rebuildRepo, rebuildScope, headThree, workspace.RebuildChanged,
		old.ID); err != nil || !queued {
		t.Fatalf("QueueGoldenRebuild = %v, %v", queued, err)
	}

	read, err := a.RequestGoldenRebuild(ctx, rebuildRequest(t, headThree), headThree, old.ID, 1)
	if err != nil {
		t.Fatalf("RequestGoldenRebuild: %v", err)
	}

	builtReadAndPublished(t, a, read, int64(8*config.GiB))

	if got, err := a.SettleGoldenRebuild(ctx, rebuildRepo); err != nil || got.Outcome != workspace.RebuildPublished ||
		got.Retired != old.ID {
		t.Errorf("a read rebuild settled %+v (%v), want published retiring %s", got, err, old.ID)
	}

	// WITH NO LIMIT AN UNREAD GOLDEN IS PUBLISHED AS BEFORE.
	unlimited, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, unlimited)

	free, _, err := unlimited.RequestGoldenBuild(ctx, rebuildRequest(t, appCommit))
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	if got := builtAndPublished(t, unlimited, free); got.State != workspace.GoldenPublished {
		t.Errorf("an unread golden with no limit is %s, want published", got.State)
	}
}
