package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// refusingAccess proves nobody: every proof fails with err.
type refusingAccess struct{ err error }

func (r refusingAccess) ResolveRepository(context.Context, string) (int64, error) { return 0, r.err }

func (r refusingAccess) ReadGoldenFile(context.Context, string, string) (github.GoldenFile, error) {
	return github.GoldenFile{}, r.err
}

func (r refusingAccess) ProveNewOwner(context.Context, string, string, string) (alloc.ProvedOwner, error) {
	return alloc.ProvedOwner{}, r.err
}

func (r refusingAccess) ProveOwner(context.Context, string, alloc.ProvedOwner) error { return r.err }

func (r refusingAccess) Mint(context.Context, workspace.Workspace) (github.RepositoryToken, error) {
	return github.RepositoryToken{}, r.err
}

func (r refusingAccess) Revoke(context.Context, github.RepositoryToken) error { return nil }

func (r refusingAccess) MintBuildToken(context.Context, string) (github.RepositoryToken, error) {
	return github.RepositoryToken{}, r.err
}

// edgeOver is the edge's workspaces over the same ledger a controller runs, proving
// owners with access.
func edgeOver(t *testing.T, a *alloc.Allocator, access workspacectl.WriteAccess) *edgeWorkspaces {
	t.Helper()

	req, err := workspacectl.NewRequests(a, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}},
		workspacectl.WithWriteAccess(access))
	if err != nil {
		t.Fatal(err)
	}

	return &edgeWorkspaces{a: a, req: req, now: time.Now}
}

// readWorkspace reads a workspace, failing the test on a read error.
func readWorkspace(t *testing.T, a *alloc.Allocator, id string) workspace.Workspace {
	t.Helper()

	ws, err := a.Workspace(t.Context(), id)
	if err != nil {
		t.Fatalf("read workspace %s: %v", id, err)
	}

	return ws
}

func refusalOf(t *testing.T, err error) *api.Refusal {
	t.Helper()

	r, ok := errors.AsType[*api.Refusal](err)
	if !ok {
		t.Fatalf("not a refusal: %v", err)
	}

	return r
}

// A CREATE AT THE EDGE IS PROVED FOR THE PERSON WHO ASKED: a login GitHub resolves
// to anybody else is refused before the ledger is touched, and a person proved is
// given the newest golden of the repository when they name none.
func TestTheEdgeCreatesOnlyForThePersonWhoAsked(t *testing.T) {
	t.Parallel()

	ctl, a, _ := controllerOver(t)
	running := runningWorkspace(t, ctl, a)
	e := edgeOver(t, a, grantedAccess{})

	before, err := a.Workspaces(t.Context(), true, 100)
	if err != nil {
		t.Fatal(err)
	}

	_, err = e.Create(t.Context(), api.WorkspaceOwner{Login: "octocat", ID: provedOctocat.User + 1}, "acme/web",
		"someone-else", "", "", "", "", "", false, nil)
	if r := refusalOf(t, err); r.Status != http.StatusForbidden {
		t.Errorf("a login resolved to another user: %+v", r)
	}
	if after, err := a.Workspaces(t.Context(), true, 100); err != nil || len(after) != len(before) {
		t.Errorf("a refused create recorded a workspace, or the ledger could not say: %v", err)
	}

	ws, err := e.Create(t.Context(), api.WorkspaceOwner{Login: "octocat", ID: provedOctocat.User}, "acme/web",
		"second", "", "release/1", "", "", "", false, nil)
	if err != nil {
		t.Fatalf("a proved create: %v", err)
	}
	if ws.Ref != "release/1" || ws.Clone != workspace.ClonePending {
		t.Errorf("the create recorded ref %q and clone %q; want its ref, its clone pending", ws.Ref, ws.Clone)
	}
	if ws.GoldenID != running.GoldenID || ws.OwnerID != provedOctocat.User || ws.CreatedBy != "octocat" {
		t.Errorf("the create recorded %+v; want the newest golden of acme/web, for user %d", ws, provedOctocat.User)
	}

	// NO GOLDEN OF ITS OWN IS SAID SO, never another repository's golden tried.
	if _, err := e.Create(t.Context(), api.WorkspaceOwner{Login: "octocat", ID: provedOctocat.User}, "acme/other",
		"third", "", "", "", "", "", false, nil); refusalOf(t, err).Status != http.StatusConflict ||
		!strings.Contains(refusalOf(t, err).Message, "no published golden of acme/other") {
		t.Errorf("a repository with no golden: %v", err)
	}
}

// publishGolden builds and publishes a golden of scope through the controller,
// recorded with repositoryID, and answers it.
func publishGolden(t *testing.T, ctl *workspacectl.Controller, a *alloc.Allocator, scope string, repositoryID int64,
) workspace.Golden {
	t.Helper()

	ctx := t.Context()

	g, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{Scope: scope, RepositoryID: repositoryID,
		Image: "img@g1", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test"})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, "inc-1")
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}
	if epoch, err = a.MarkComputeRunning(ctx, b.ID, epoch); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}
	if err := a.RecordGoldenEvidence(ctx, b.ID, epoch, "inc-1", ctlDeployment, workspace.GoldenEvidence{
		Deployment: ctlDeployment, Builder: b.ID, Scope: g.Scope, Disk: "golden-" + b.ID + "@g1",
		Fingerprint: "sha256:fp", Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
	}); err != nil {
		t.Fatalf("RecordGoldenEvidence: %v", err)
	}

	for range 3 {
		if err := ctl.Pass(ctx); err != nil {
			t.Logf("a pass reported: %v", err)
		}
	}

	got := readGolden(t, a, g.ID)
	if got.State != workspace.GoldenPublished {
		t.Fatalf("golden %s is %s after three passes, want published", g.ID, got.State)
	}

	return got
}

func readGolden(t *testing.T, a *alloc.Allocator, id string) workspace.Golden {
	t.Helper()

	g, err := a.Golden(t.Context(), id)
	if err != nil {
		t.Fatalf("read golden %s: %v", id, err)
	}

	return g
}

// A CREATE THAT NAMES NO GOLDEN TAKES THE NEWEST OF ITS OWN REPOSITORY: never an
// older one, and never another repository's however new, by name or by id.
func TestACreateTakesItsRepositorysNewestGolden(t *testing.T) {
	t.Parallel()

	ctl, a, _ := controllerOver(t)
	older := publishGolden(t, ctl, a, "acme/web", provedOctocat.Repository)
	newer := publishGolden(t, ctl, a, "acme/web", provedOctocat.Repository)
	publishGolden(t, ctl, a, "acme/other", provedOctocat.Repository+1)
	publishGolden(t, ctl, a, "acme/web", provedOctocat.Repository+2)

	if newer.PublishedAt <= older.PublishedAt {
		t.Fatalf("the goldens were published at %s and %s; this test needs them in order", older.PublishedAt,
			newer.PublishedAt)
	}

	ws, err := edgeOver(t, a, grantedAccess{}).Create(t.Context(),
		api.WorkspaceOwner{Login: "octocat", ID: provedOctocat.User}, "acme/web", "newest", "", "", "", "", "", false, nil)
	if err != nil {
		t.Fatalf("a create naming no golden: %v", err)
	}
	if ws.GoldenID != newer.ID {
		t.Errorf("the create took golden %s; the newest of acme/web, by its id, is %s", ws.GoldenID, newer.ID)
	}
}

// A HOST A CREATE ASKS FOR REACHES THE ALLOCATOR'S PLACEMENT (#519): through the API's edge and the
// workspace controller, placed on it, or refused there with its closed reason, never elsewhere.
func TestAHostACreateAsksForIsWhereItIsPlaced(t *testing.T) {
	t.Parallel()

	ctl, a, _ := controllerOver(t)
	publishGolden(t, ctl, a, "acme/web", provedOctocat.Repository)
	owner := api.WorkspaceOwner{Login: "octocat", ID: provedOctocat.User}
	e := edgeOver(t, a, grantedAccess{})

	ws, err := e.Create(t.Context(), owner, "acme/web", "pinned", "", "", ctlNode, "", "", false, nil)
	if err != nil {
		t.Fatalf("a create asking for %s: %v", ctlNode, err)
	}
	compute, err := a.WorkspaceCompute(t.Context(), ws.CurrentCompute)
	if err != nil || compute.Node != ctlNode {
		t.Errorf("placed on %q (%v); want %s", compute.Node, err, ctlNode)
	}

	_, err = e.Create(t.Context(), owner, "acme/web", "elsewhere", "", "", "nobody", "", "", false, nil)
	if r := refusalOf(t, err); r.Status != http.StatusConflict || r.Code != apiwire.CodeHostUnavailable {
		t.Errorf("a create asking for a host that is none: %+v; want 409 host_unavailable", r)
	}
}

// A SIZE A CREATE ASKS FOR THAT ITS REPOSITORY HAS NO GOLDEN OF IS REFUSED IN THE LEDGER'S WORDS (#519),
// which say why, never another size taken and never the words of a repository with no golden; and
// a golden and a size together are refused before anything is read.
func TestASizeACreateAsksForIsRefusedInItsWords(t *testing.T) {
	t.Parallel()

	ctl, a, _ := controllerOver(t)
	publishGolden(t, ctl, a, "acme/web", provedOctocat.Repository)
	owner := api.WorkspaceOwner{Login: "octocat", ID: provedOctocat.User}
	e := edgeOver(t, a, grantedAccess{})

	_, err := e.Create(t.Context(), owner, "acme/web", "sized", "", "", "", "large", "", false, nil)
	if r := refusalOf(t, err); r.Status != http.StatusConflict || r.Message != `acme/web declares no sizes, so none is named "large"` {
		t.Errorf("a size where none is declared: %+v; want 409 in the ledger's words", r)
	}

	_, err = e.Create(t.Context(), owner, "acme/web", "both", strings.Repeat("ab", 16), "", "", "large", "", false, nil)
	if r := refusalOf(t, err); r.Status != http.StatusConflict || r.Message != "a create names a golden or a size, not both" {
		t.Errorf("a golden and a size: %+v; want 409 saying not both", r)
	}

	_, err = e.Create(t.Context(), owner, "acme/none", "sized", "", "", "", "large", "", false, nil)
	if r := refusalOf(t, err); r.Status != http.StatusConflict || r.Message != `acme/none has no golden of its own, so none of size "large"` {
		t.Errorf("a size of a repository with no golden: %+v; want 409 in the ledger's words", r)
	}
}

// THE HOST CHOICES ARE JUDGED FOR THE GOLDEN A CREATE WOULD START FROM (#519): its repository's newest,
// named back by its id, the controller's host shown with room; a repository with no golden a create
// could start from is api.ErrNoGoldenToChoose, and a golden of another repository named is too.
func TestTheEdgesHostChoicesAreForTheGoldenACreateWouldStartFrom(t *testing.T) {
	t.Parallel()

	ctl, a, _ := controllerOver(t)
	publishGolden(t, ctl, a, "acme/web", provedOctocat.Repository)
	newer := publishGolden(t, ctl, a, "acme/web", provedOctocat.Repository)
	theirs := publishGolden(t, ctl, a, "acme/other", provedOctocat.Repository+1)
	owner := api.WorkspaceOwner{Login: "octocat", ID: provedOctocat.User}
	e := edgeOver(t, a, grantedAccess{})

	set, err := e.HostChoices(t.Context(), owner, "acme/web", "", "", false)
	choices := set.Hosts
	if err != nil || len(choices) != 1 || choices[0].Name != ctlNode || choices[0].Refusal != "" {
		t.Errorf("acme/web's choices: %+v, %v; want %s with room", choices, err, ctlNode)
	}
	// NAMING THE NEWEST GOLDEN is the same question.
	if named, err := e.HostChoices(t.Context(), owner, "acme/web", newer.ID, "", false); err != nil ||
		len(named.Hosts) != 1 {
		t.Errorf("acme/web's choices naming %s: %+v, %v", newer.ID, named, err)
	}
	if !e.HostChoicesOffered() {
		t.Error("a control plane running workspaces does not offer host choices")
	}

	if _, err := e.HostChoices(t.Context(), owner, "acme/none", "", "", false); !errors.Is(err,
		api.ErrNoGoldenToChoose) {
		t.Errorf("a repository with no golden: %v; want api.ErrNoGoldenToChoose", err)
	}
	if _, err := e.HostChoices(t.Context(), owner, "acme/web", theirs.ID, "", false); !errors.Is(err,
		api.ErrNoGoldenToChoose) {
		t.Errorf("another repository's golden named: %v; want api.ErrNoGoldenToChoose", err)
	}
}

// A GOLDEN A CREATE NAMES IS THE PROVED REPOSITORY'S OR NOTHING: another
// repository's is refused exactly as one that does not exist, naming nothing of it.
func TestACreateNamingAnotherRepositorysGoldenLearnsNothing(t *testing.T) {
	t.Parallel()

	ctl, a, _ := controllerOver(t)
	theirs := publishGolden(t, ctl, a, "acme/other", provedOctocat.Repository+1)
	ops := edgeOver(t, a, grantedAccess{})
	owner := api.WorkspaceOwner{Login: "octocat", ID: provedOctocat.User}

	var words []string
	for _, golden := range []string{theirs.ID, strings.Repeat("f", 32)} {
		_, err := ops.Create(t.Context(), owner, "acme/web", "named", golden, "", "", "", "", false, nil)
		r := refusalOf(t, err)
		if r.Status != http.StatusConflict || strings.Contains(r.Message, "acme/other") {
			t.Errorf("a create naming golden %s: %+v", golden, r)
		}
		words = append(words, strings.ReplaceAll(r.Message, golden, "ID"))
	}
	if words[0] != words[1] {
		t.Errorf("another repository's golden reads %q, one that does not exist %q", words[0], words[1])
	}
	if got, err := a.WorkspacesOfOwner(t.Context(), provedOctocat.User, true, 10); err != nil || len(got) != 0 {
		t.Errorf("a refused create wrote %v, %v", got, err)
	}
}

// A RESUME AT THE EDGE IS PROVED, AND A REFUSAL OR A GITHUB THAT DOES NOT ANSWER
// RECORDS NOTHING; a suspend or a destroy needs no proof, so an owner who lost
// access can still stop their own workspace.
func TestTheEdgeProvesAResumeAndNotAStop(t *testing.T) {
	t.Parallel()

	ctl, a, _ := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)

	refused := edgeOver(t, a, refusingAccess{err: fmt.Errorf("wrapped: %w", github.ErrNoWriteAccess)})
	sealable(t, a)

	if err := refused.Suspend(t.Context(), ws.ID, "octocat", false); err != nil {
		t.Fatalf("a suspend by an owner who lost access: %v", err)
	}
	if err := refused.Remove(t.Context(), ws.ID, "octocat", false); err != nil {
		t.Fatalf("a destroy by an owner who lost access: %v", err)
	}

	// A SUSPENDED WORKSPACE IS WHAT A RESUME NAMES: carried there by the
	// controller, which runs the request just recorded.
	ctl2, a2, _ := controllerOver(t)
	ws2 := runningWorkspace(t, ctl2, a2)
	sealable(t, a2)
	if err := ctl2.Request(t.Context(), ws2.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if err := ctl2.Pass(t.Context()); err != nil {
			t.Logf("a pass reported: %v", err)
		}
	}
	if got := readWorkspace(t, a2, ws2.ID); got.State != workspace.StateSuspended {
		t.Fatalf("the workspace is %s after a suspend, want suspended", got.State)
	}

	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"GitHub refusing", fmt.Errorf("x: %w", github.ErrNoWriteAccess), http.StatusForbidden},
		{"GitHub not answering", errors.New("github: 502 from the API"), http.StatusServiceUnavailable},
	} {
		e := edgeOver(t, a2, refusingAccess{err: tc.err})
		if r := refusalOf(t, e.Resume(t.Context(), ws2.ID, "octocat")); r.Status != tc.status ||
			strings.Contains(r.Message, "502") {
			t.Errorf("%s: %+v", tc.name, r)
		}
		if got := readWorkspace(t, a2, ws2.ID); got.Request != workspace.RequestNone {
			t.Errorf("%s recorded a %s request", tc.name, got.Request)
		}
	}

	if err := edgeOver(t, a2, grantedAccess{}).Resume(t.Context(), ws2.ID, "octocat"); err != nil {
		t.Fatalf("a proved resume: %v", err)
	}
	if got := readWorkspace(t, a2, ws2.ID); got.Request != workspace.RequestResume || got.RequestedBy != "octocat" {
		t.Errorf("the proved resume recorded %s by %q", got.Request, got.RequestedBy)
	}
}

// A REFUSAL IS SAID IN BILLET'S WORDS, NEVER GITHUB'S OR THE LEDGER'S DRIVER'S: each
// kind is its status, and an error that is none of them stays an error the API
// answers as could-not-tell.
func TestARefusalIsWordedHere(t *testing.T) {
	t.Parallel()

	quoted := "body: {\"message\":\"Bad credentials\"} token=ghs_sekrit"

	for _, tc := range []struct {
		name   string
		err    error
		status int
		words  string
	}{
		{"not configured", workspacectl.ErrNotConfigured, http.StatusNotImplemented, "runs no workspaces"},
		{"no App", fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, workspacectl.ErrNoWriteProof),
			http.StatusNotImplemented, "no target has a workspaces App"},
		{"another user", fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, workspacectl.ErrNotTheOwner),
			http.StatusForbidden, "another user"},
		{"no write", fmt.Errorf("%w: %w: %w %s", alloc.ErrWorkspaceRefused, workspacectl.ErrNotProved,
			github.ErrNoWriteAccess, quoted), http.StatusForbidden, "does not say you may write to acme/web"},
		{"not reached", fmt.Errorf("%w: %w: %w", alloc.ErrWorkspaceRefused, workspacectl.ErrNotProved,
			ErrNoWorkspacesApp), http.StatusForbidden, "no workspaces App of this deployment reaches acme/web"},
		{"unanswered", fmt.Errorf("%w: %w: %s", alloc.ErrWorkspaceRefused, workspacectl.ErrNotProved, quoted),
			http.StatusServiceUnavailable, "could not be asked"},
		{"no golden", fmt.Errorf("%w: %w", alloc.ErrWorkspaceRefused, workspacectl.ErrNoGolden),
			http.StatusConflict, "billet ws golden request acme/web"},
		{"no room", fmt.Errorf("%w for a workspace", alloc.ErrNoCapacity), http.StatusConflict, "has room"},
		{"room only on old hosts", fmt.Errorf("%w (%w) for a workspace", alloc.ErrNoCapacity, alloc.ErrNodeTooOld),
			http.StatusConflict, "an operator upgrades them"},
		{"a stale golden", fmt.Errorf("%w (%w) for a workspace", alloc.ErrNoCapacity, alloc.ErrGoldenStale),
			http.StatusConflict, "an operator rebuilds it"},
		{"stopped since its read", fmt.Errorf("%w: %w: workspace x is suspending", alloc.ErrWorkspaceRefused,
			alloc.ErrRemovalUnread), http.StatusServiceUnavailable, "not running now"},
		{"the ledger's own", fmt.Errorf("%w: workspace x is suspended, which does not take a suspend request",
			alloc.ErrWorkspaceRefused), http.StatusConflict, "workspace x is suspended"},
	} {
		r := refusalOf(t, workspaceRefusal(tc.err, "acme/web"))
		if r.Status != tc.status || !strings.Contains(r.Message, tc.words) || strings.Contains(r.Message, "sekrit") ||
			strings.Contains(r.Message, "Bad credentials") {
			t.Errorf("%s: %+v", tc.name, r)
		}
	}

	// A CREATE REFUSED ON THE HOST IT ASKED FOR (#519) says its closed reason as its code, in
	// billet's own words, never the host's name; one wrapped as any error says the same.
	for reason, code := range map[alloc.HostRefusal]apiwire.ErrorCode{alloc.HostFull: apiwire.CodeHostFull,
		alloc.HostNoGolden: apiwire.CodeHostNoGolden, alloc.HostUnavailable: apiwire.CodeHostUnavailable} {
		err := fmt.Errorf("record workspace on ubuntu-01: %w", &alloc.HostRefusedError{Reason: reason})
		r := refusalOf(t, workspaceRefusal(err, "acme/web"))
		if r.Status != http.StatusConflict || r.Code != code || strings.Contains(r.Message, "ubuntu-01") {
			t.Errorf("%s: %+v", reason, r)
		}
	}

	if got := refusalOf(t, workspaceRefusal(fmt.Errorf("%w: workspace x is suspended", alloc.ErrWorkspaceRefused),
		"")).Message; got != "workspace x is suspended" {
		t.Errorf("the ledger's words are %q", got)
	}

	// A STORAGE REFUSAL IS NEVER SAID IN THE LEDGER'S WORDS (#516): they name other owners' workspaces,
	// nodes and what the whole deployment is charged.
	storage := fmt.Errorf("%w: %w: 2 of every open workspace's checkout are charged a size this ledger cannot "+
		"tell (w1 (theirs, hubot's, suspended), and 1 more) on node ubuntu-01", alloc.ErrWorkspaceRefused,
		alloc.ErrStorageCap)
	if r := refusalOf(t, workspaceRefusal(storage, "acme/web")); r.Status != http.StatusConflict ||
		!strings.Contains(r.Message, "billet check") || strings.Contains(r.Message, "hubot") ||
		strings.Contains(r.Message, "w1") || strings.Contains(r.Message, "ubuntu-01") {
		t.Errorf("a storage refusal answered %+v", r)
	}

	other := errors.New("database is locked")
	if got := workspaceRefusal(other, ""); !errors.Is(got, other) {
		t.Errorf("an error that is no refusal became %v", got)
	}
	if !errors.Is(workspaceRefusal(fmt.Errorf("%w: x", alloc.ErrWorkspaceNotFound), ""), api.ErrNoWorkspace) {
		t.Error("an unknown workspace is not the API's none")
	}
}
