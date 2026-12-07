package workspacectl

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/workspace"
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
	err     error
	// asked is every read of what changed, as base and tag.
	asked [][2]string
}

func (a *changesAccess) ChangesSince(_ context.Context, _ string, _ int64, base, etag string) (
	github.HeadChanges, error,
) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.asked = append(a.asked, [2]string{base, etag})

	if a.err != nil {
		return github.HeadChanges{}, a.err
	}

	out := a.changes
	if etag != "" && etag == `"`+out.Head+`"` {
		return github.HeadChanges{RepositoryID: netRepoID, Repository: netRepository, NotModified: true}, nil
	}

	out.RepositoryID, out.Repository, out.ETag = netRepoID, netRepository, `"`+out.Head+`"`
	out.Compared = base != out.Head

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

	h := &rebuildHarness{networkHarness: newNetworkHarness(t, ceiling), now: time.Now()}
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

	// ONE BUILDS: a pass while it builds asks nothing more.
	h.advance(10 * time.Minute)
	h.pass(t)

	if got := h.row(t); got.BuildingGolden != row.BuildingGolden || got.QueuedCommit != "" {
		t.Fatalf("a pass while it builds: %+v", got)
	}

	h.carried(t, rebuilt.ID, true)
	h.pass(t)

	if st := goldenState(t, h, h.golden.ID); st != workspace.GoldenRetired {
		t.Fatalf("the replaced golden is %s, want retired", st)
	}

	if got := h.row(t); got.LastOutcome != workspace.RebuildPublished || got.LastGolden != rebuilt.ID {
		t.Fatalf("after the publish, the row is %+v", got)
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
}

// A POLL THAT COULD NOT TELL OWES NOTHING and says why; the next that can tell clears it.
func TestAPollThatCouldNotTellOwesNothing(t *testing.T) {
	t.Parallel()

	h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true, Poll: "1m"})
	h.changes.fails(errors.New("github: read the default branch's head: the request failed"))

	h.pass(t)

	row := h.row(t)
	if row.QueuedCommit != "" || row.BuildingGolden != "" || !strings.Contains(row.PollDetail, "could not tell") {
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

	for name, set := range map[string]func(h *rebuildHarness){
		"a declaration that no longer opts in": func(h *rebuildHarness) { h.declaresAt(appDeclaration, rebuildHead) },
		"an image no longer allowed": func(h *rebuildHarness) {
			h.declaresAt(optedIn, rebuildHead)
			h.cfg.GoldenImages = []string{"another-image@verified"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newRebuildHarness(t, config.WorkspaceGoldensConfig{Rebuild: true})
			h.changes.answers(rebuildHead, false, ".billet/golden.yaml")
			set(h)

			h.pass(t)

			row := h.row(t)
			if row.BuildingGolden != "" || row.QueuedCommit != "" || row.LastOutcome != workspace.RebuildRefused ||
				row.FailedHead != rebuildHead {
				t.Fatalf("the row is %+v", row)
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

	h.advance(25 * time.Hour)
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
