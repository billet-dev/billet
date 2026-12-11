package alloc

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/workspace"
)

const (
	requesterID  = int64(583231)
	requesterLog = "ada"
)

// asking is a request of acme/test by ada.
func asking(note string) workspace.GoldenRequest {
	return workspace.GoldenRequest{RepositoryID: rebuildRepo, Scope: rebuildScope, OrganisationID: 9919,
		RequestedByID: requesterID, RequestedBy: requesterLog, Note: note}
}

// A REQUEST FOR A FIRST GOLDEN IS RECORDED ONCE A REPOSITORY (#1588): a second while one is open
// answers that one; a repository with a golden of its own is refused, nothing written.
func TestARequestForAFirstGoldenIsRecordedOnce(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	first, pending, err := a.RecordGoldenRequest(ctx, asking("our CI image, please"))
	if err != nil || pending {
		t.Fatalf("RecordGoldenRequest = %+v, %v, %v", first, pending, err)
	}

	if first.State != workspace.GoldenRequestRequested || first.Note != "our CI image, please" || first.ID == "" {
		t.Fatalf("recorded %+v", first)
	}

	other := asking("")
	other.RequestedByID, other.RequestedBy = requesterID+1, "grace"

	again, pending, err := a.RecordGoldenRequest(ctx, other)
	if err != nil || !pending || again.ID != first.ID {
		t.Fatalf("a second request = %+v, pending %v, %v; want the first, pending", again, pending, err)
	}

	if all, err := a.GoldenRequests(ctx, true, 100); err != nil || len(all) != 1 {
		t.Fatalf("GoldenRequests = %d, %v; want one", len(all), err)
	}

	// A REPOSITORY WITH A GOLDEN OF ITS OWN is asked for none.
	g := operatorsGolden(t, a)

	if err := a.CancelGoldenRequest(ctx, first.ID, requesterID); err != nil {
		t.Fatal(err)
	}

	if _, _, err := a.RecordGoldenRequest(ctx, asking("")); !errors.Is(err, ErrHasGolden) ||
		!strings.Contains(err.Error(), g.ID) {
		t.Fatalf("a request of a repository with a golden = %v, want ErrHasGolden naming %s", err, g.ID)
	}

	for name, req := range map[string]workspace.GoldenRequest{
		"no repository id": func() workspace.GoldenRequest { r := asking(""); r.RepositoryID = 0; return r }(),
		"no requester":     func() workspace.GoldenRequest { r := asking(""); r.RequestedByID = 0; return r }(),
		"a bad name":       func() workspace.GoldenRequest { r := asking(""); r.Scope = "acme"; return r }(),
		"a note too long":  asking(strings.Repeat("x", workspace.MaxGoldenRequestNote+1)),
		"no login":         func() workspace.GoldenRequest { r := asking(""); r.RequestedBy = ""; return r }(),
		"a note not UTF-8": asking("\xff"),
	} {
		if _, _, err := a.RecordGoldenRequest(ctx, req); !errors.Is(err, ErrWorkspaceRefused) {
			t.Errorf("%s: RecordGoldenRequest = %v, want ErrWorkspaceRefused", name, err)
		}
	}
}

// A PERSON AND A REPOSITORY ARE EACH BOUNDED IN A DAY, so a client that loops asks nothing more;
// a day later they may ask again.
func TestGoldenRequestsAreBoundedADay(t *testing.T) {
	ctx := t.Context()

	var mu sync.Mutex

	at := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	tick := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()

		at = at.Add(d)
	}

	a, _ := newWorkspaceAllocator(t, WithClock(func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		return at
	}))

	// ask records a request and ends it, refused by an operator or withdrawn by its requester.
	ask := func(repo int64, who int64, withdraw bool) error {
		r := asking("")
		r.RepositoryID, r.Scope, r.RequestedByID = repo, fmt.Sprintf("acme/r%d", repo), who

		got, _, err := a.RecordGoldenRequest(ctx, r)
		if err != nil {
			return err
		}

		tick(time.Second)

		if withdraw {
			return a.CancelGoldenRequest(ctx, got.ID, who)
		}

		_, err = a.RefuseGoldenRequest(ctx, got.ID, "ops", "no")

		return err
	}

	// A REPOSITORY'S WITHDRAWALS ARE NOT ITS COUNT: one writer's asks and cancels shut nobody else out.
	for i := range GoldenRequestsPerRepository + 2 {
		if err := ask(100, requesterID+200+int64(i), true); err != nil {
			t.Fatalf("withdrawn request %d of one repository: %v", i+1, err)
		}
	}

	// ONE REPOSITORY, many people: five, then refused.
	for i := range GoldenRequestsPerRepository {
		if err := ask(100, requesterID+int64(i), false); err != nil {
			t.Fatalf("request %d of one repository: %v", i+1, err)
		}
	}

	if err := ask(100, requesterID+50, false); !errors.Is(err, ErrGoldenRequestsBounded) {
		t.Fatalf("one repository's sixth request = %v, want ErrGoldenRequestsBounded", err)
	}

	// ONE PERSON, many repositories, their withdrawals counted: ten, then refused.
	for i := range GoldenRequestsPerPerson {
		if err := ask(200+int64(i), requesterID+100, true); err != nil {
			t.Fatalf("request %d of one person: %v", i+1, err)
		}
	}

	if err := ask(300, requesterID+100, true); !errors.Is(err, ErrGoldenRequestsBounded) {
		t.Fatalf("one person's eleventh request = %v, want ErrGoldenRequestsBounded", err)
	}

	// THE WINDOW IS A DAY: 23 hours later, both are still bounded.
	tick(23 * time.Hour)

	if err := ask(100, requesterID+60, false); !errors.Is(err, ErrGoldenRequestsBounded) {
		t.Fatalf("a repository 23 hours later = %v, want still bounded", err)
	}

	if err := ask(301, requesterID+100, true); !errors.Is(err, ErrGoldenRequestsBounded) {
		t.Fatalf("a person 23 hours later = %v, want still bounded", err)
	}

	// A DAY LATER, both may ask again.
	tick(2 * time.Hour)

	if err := ask(100, requesterID+100, false); err != nil {
		t.Fatalf("a day later: %v", err)
	}
}

// AN APPROVAL IS ITS BUILD, decided once: the golden recorded with the request's move to
// building; again, of another repository, or of a repository with a golden since, nothing written.
func TestAnApprovalIsItsBuildDecidedOnce(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	r, _, err := a.RecordGoldenRequest(ctx, asking(""))
	if err != nil {
		t.Fatal(err)
	}

	elsewhere := rebuildRequest(t, appCommit)
	elsewhere.RepositoryID = rebuildRepo + 1

	before := goldenCount(t, a)

	if _, err := a.ApproveGoldenRequest(ctx, r.ID, elsewhere, "ops"); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("approving with another repository's build = %v, want ErrWorkspaceRefused", err)
	}

	if after := goldenCount(t, a); after != before {
		t.Fatalf("a refused approval recorded %d goldens", after-before)
	}

	g, err := a.ApproveGoldenRequest(ctx, r.ID, rebuildRequest(t, appCommit), "ops")
	if err != nil {
		t.Fatalf("ApproveGoldenRequest: %v", err)
	}

	got, err := a.GoldenRequest(ctx, r.ID)
	if err != nil || got.State != workspace.GoldenRequestBuilding || got.GoldenID != g.ID || got.DecidedBy != "ops" ||
		got.Image != wsImage || got.VCPU != 2 {
		t.Fatalf("the approved request is %+v, %v", got, err)
	}

	before = goldenCount(t, a)

	if _, err := a.ApproveGoldenRequest(ctx, r.ID, rebuildRequest(t, appCommit), "ops"); !errors.Is(err,
		ErrWorkspaceRefused) {
		t.Fatalf("approving again = %v, want ErrWorkspaceRefused", err)
	}

	if after := goldenCount(t, a); after != before {
		t.Fatalf("approving again recorded %d goldens", after-before)
	}

	// SETTLED BY ITS GOLDEN: nothing while it builds or publishes, built once it is published,
	// keeping who approved it and when.
	if st, err := a.SettleGoldenRequest(ctx, r.ID); err != nil || st != "" {
		t.Fatalf("settling while it builds = %q, %v", st, err)
	}

	b, err := a.WorkspaceCompute(ctx, g.BuilderCompute)
	if err != nil {
		t.Fatal(err)
	}

	epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, wsHolder)
	if err == nil {
		epoch, err = a.MarkComputeRunning(ctx, b.ID, epoch)
	}

	if err == nil {
		err = a.RecordGoldenEvidence(ctx, b.ID, epoch, wsHolder, wsDeployment, evidenceFor(g, b.ID))
	}

	if err != nil {
		t.Fatal(err)
	}

	if st, err := a.SettleGoldenRequest(ctx, r.ID); err != nil || st != "" {
		t.Fatalf("settling while it publishes = %q, %v", st, err)
	}

	if err := a.MarkComputeGone(ctx, b.ID, epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatal(err)
	}

	if err := a.PublishGolden(ctx, g.ID); err != nil {
		t.Fatal(err)
	}

	if st, err := a.SettleGoldenRequest(ctx, r.ID); err != nil || st != workspace.GoldenRequestBuilt {
		t.Fatalf("settling once published = %q, %v", st, err)
	}

	if settled, err := a.GoldenRequest(ctx, r.ID); err != nil || settled.DecidedBy != "ops" ||
		settled.DecidedAt != got.DecidedAt {
		t.Fatalf("the settled request is %+v, %v; want it decided by ops at %s", settled, err, got.DecidedAt)
	}

	// A REPOSITORY WITH A GOLDEN NOW: a new request of it is refused, and an approval of an
	// older one too.
	if _, _, err := a.RecordGoldenRequest(ctx, asking("")); !errors.Is(err, ErrHasGolden) {
		t.Fatalf("a request once built = %v, want ErrHasGolden", err)
	}
}

// AN APPROVAL OF A REPOSITORY WITH A GOLDEN PUBLISHED SINCE builds nothing, and the request is
// settled as answered by it.
func TestARequestAnsweredByAnotherGoldenIsSettledBuilt(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	r, _, err := a.RecordGoldenRequest(ctx, asking(""))
	if err != nil {
		t.Fatal(err)
	}

	g := operatorsGolden(t, a)
	before := goldenCount(t, a)

	if _, err := a.ApproveGoldenRequest(ctx, r.ID, rebuildRequest(t, appCommit), "ops"); !errors.Is(err,
		ErrHasGolden) {
		t.Fatalf("approving once a golden is published = %v, want ErrHasGolden", err)
	}

	if after := goldenCount(t, a); after != before {
		t.Fatalf("a refused approval recorded %d goldens", after-before)
	}

	st, err := a.SettleGoldenRequest(ctx, r.ID)
	if err != nil || st != workspace.GoldenRequestBuilt {
		t.Fatalf("settling = %q, %v; want built", st, err)
	}

	if got, err := a.GoldenRequest(ctx, r.ID); err != nil || !strings.Contains(got.Detail, g.ID) {
		t.Fatalf("the settled request says %q, want it naming %s", got.Detail, g.ID)
	}
}

// A FAILED BUILD FAILS ITS REQUEST; a refusal and a cancel end one not yet decided, and only its
// requester cancels it, another's answered as not found.
func TestARequestEndsAsItsBuildOrItsDeciderSays(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	// ANOTHER PERSON'S REQUEST, of another repository, which no list of the requester's holds.
	elsewhere := asking("")
	elsewhere.RepositoryID, elsewhere.Scope, elsewhere.RequestedByID = rebuildRepo+1, "acme/other", requesterID+1

	if _, _, err := a.RecordGoldenRequest(ctx, elsewhere); err != nil {
		t.Fatal(err)
	}

	r, _, err := a.RecordGoldenRequest(ctx, asking(""))
	if err != nil {
		t.Fatal(err)
	}

	if err := a.CancelGoldenRequest(ctx, r.ID, requesterID+1); !errors.Is(err, ErrGoldenRequestNotFound) {
		t.Fatalf("another person's cancel = %v, want ErrGoldenRequestNotFound", err)
	}

	g, err := a.ApproveGoldenRequest(ctx, r.ID, rebuildRequest(t, appCommit), "pre-approved")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.CancelGoldenRequest(ctx, r.ID, requesterID); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("cancelling a request being built = %v, want ErrWorkspaceRefused", err)
	}

	if err := a.FailGolden(ctx, g.ID, workspace.GoldenBuilding, "its guest refused at its hold: build"); err != nil {
		t.Fatal(err)
	}

	if st, err := a.SettleGoldenRequest(ctx, r.ID); err != nil || st != workspace.GoldenRequestFailed {
		t.Fatalf("settling a failed build = %q, %v", st, err)
	}

	second, _, err := a.RecordGoldenRequest(ctx, asking(""))
	if err != nil {
		t.Fatal(err)
	}

	if refused, err := a.RefuseGoldenRequest(ctx, second.ID, "ops", "build it from the monorepo's golden"); err != nil ||
		!refused {
		t.Fatalf("RefuseGoldenRequest = %v, %v", refused, err)
	}

	got, err := a.GoldenRequest(ctx, second.ID)
	if err != nil || got.State != workspace.GoldenRequestRefused || got.DecidedBy != "ops" ||
		got.Detail != "build it from the monorepo's golden" {
		t.Fatalf("the refused request is %+v, %v", got, err)
	}

	if refused, err := a.RefuseGoldenRequest(ctx, second.ID, "ops", "again"); err != nil || refused {
		t.Fatalf("refusing again = %v, %v; want nothing", refused, err)
	}

	mine, err := a.GoldenRequestsOf(ctx, requesterID, 10)
	if err != nil || len(mine) != 2 {
		t.Fatalf("GoldenRequestsOf = %d, %v; want two", len(mine), err)
	}

	for _, m := range mine {
		if m.RequestedByID != requesterID {
			t.Fatalf("the requester's list holds another's request: %+v", m)
		}
	}

	latest, found, err := a.LatestGoldenRequest(ctx, rebuildRepo)
	if err != nil || !found || latest.ID != second.ID {
		t.Fatalf("LatestGoldenRequest = %+v, %v, %v; want %s", latest, found, err, second.ID)
	}
}

// A GOLDEN OF A REPOSITORY RENAMED SINCE IS NOT ITS OWN, as a create reads it: the repository by
// its new name may ask, and the golden answers no request of it.
func TestARenamedRepositoryMayAskForAGolden(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	operatorsGolden(t, a)

	renamed := asking("")
	renamed.Scope = "acme/renamed"

	r, _, err := a.RecordGoldenRequest(ctx, renamed)
	if err != nil {
		t.Fatalf("a request of the renamed repository = %v, want it recorded", err)
	}

	if st, err := a.SettleGoldenRequest(ctx, r.ID); err != nil || st != "" {
		t.Fatalf("settling it against the old name's golden = %q, %v; want nothing", st, err)
	}
}

// A NOTE AT ITS BOUND IS TAKEN; AND A REPOSITORY'S OPEN REQUEST IS ANSWERED TO A PERSON PAST THEIR
// BOUND, since it records nothing.
func TestARequestAtItsBoundsIsTaken(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)

	if _, _, err := a.RecordGoldenRequest(ctx, asking(strings.Repeat("x", workspace.MaxGoldenRequestNote))); err != nil {
		t.Fatalf("a note at its bound = %v", err)
	}

	busy := asking("")
	busy.RequestedByID = requesterID + 7

	for i := range GoldenRequestsPerPerson {
		r := busy
		r.RepositoryID, r.Scope = 500+int64(i), fmt.Sprintf("acme/b%d", i)

		if _, _, err := a.RecordGoldenRequest(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	if _, pending, err := a.RecordGoldenRequest(ctx, busy); err != nil || !pending {
		t.Fatalf("a person past their bound asking of a repository with one open = %v, %v; want it pending",
			pending, err)
	}
}

// AN OPEN REQUEST ASKED UNDER A REPOSITORY'S OLD NAME IS WITHDRAWN BY AN ASK UNDER ITS NEW ONE, never
// left to answer it; one building is the one pending whatever its name.
func TestARequestUnderAnOldNameGivesWayToTheNewName(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	old, _, err := a.RecordGoldenRequest(ctx, asking(""))
	if err != nil {
		t.Fatal(err)
	}

	renamed := asking("")
	renamed.Scope = "acme/renamed"

	fresh, pending, err := a.RecordGoldenRequest(ctx, renamed)
	if err != nil || pending || fresh.ID == old.ID || fresh.Scope != "acme/renamed" {
		t.Fatalf("an ask under the new name = %+v, %v, %v; want recorded afresh", fresh, pending, err)
	}

	got, err := a.GoldenRequest(ctx, old.ID)
	if err != nil || got.State != workspace.GoldenRequestCancelled || !strings.Contains(got.Detail, "acme/renamed") {
		t.Fatalf("the old name's request is %+v, %v; want withdrawn naming the new name", got, err)
	}

	// ONE BUILDING IS THE ONE PENDING, whatever name it was asked under.
	building := rebuildRequest(t, appCommit)
	building.Scope = "acme/renamed"

	if _, err := a.ApproveGoldenRequest(ctx, fresh.ID, building, "ops"); err != nil {
		t.Fatal(err)
	}

	if again, pending, err := a.RecordGoldenRequest(ctx, asking("")); err != nil || !pending || again.ID != fresh.ID {
		t.Fatalf("an ask under another name while one builds = %+v, %v, %v; want it pending", again, pending, err)
	}
}

// A REPOSITORY'S OWN GOLDEN IS MATCHED BY ITS NAME WITHOUT CASE, as GitHub names it; and an approval
// of a renamed repository's request is not answered by the old name's golden.
func TestAnOwnGoldenIsMatchedWithoutCase(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	registerApplicationBuilder(t, a)

	operatorsGolden(t, a)

	upper := asking("")
	upper.Scope = "ACME/Test"

	if _, _, err := a.RecordGoldenRequest(ctx, upper); !errors.Is(err, ErrHasGolden) {
		t.Fatalf("a request of the same repository in another case = %v, want ErrHasGolden", err)
	}

	if has, err := a.HasOwnGolden(ctx, rebuildRepo, "ACME/TEST"); err != nil || !has {
		t.Fatalf("HasOwnGolden in another case = %v, %v", has, err)
	}

	renamed := asking("")
	renamed.Scope = "acme/renamed"

	r, _, err := a.RecordGoldenRequest(ctx, renamed)
	if err != nil {
		t.Fatal(err)
	}

	build := rebuildRequest(t, appCommit)
	build.Scope = "acme/renamed"

	if _, err := a.ApproveGoldenRequest(ctx, r.ID, build, "ops"); err != nil {
		t.Fatalf("approving the renamed repository's request beside the old name's golden = %v", err)
	}
}
