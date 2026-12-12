package workspacectl

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/workspace"
)

// asked is octocat's request of the harness's repository.
func asked(note string) GoldenAsk {
	return GoldenAsk{Owner: "octocat", Organisation: "acme", Repository: netRepository, Note: note}
}

// requestLoop is the harness's rebuild loop, which settles requests and approves pre-approved
// ones whatever rebuilds are.
func requestLoop(t *testing.T, h *networkHarness) *Rebuilds {
	t.Helper()

	r, err := NewRebuilds(h.a, h.cfg, &changesAccess{countingAccess: h.access}, nil)
	if err != nil {
		t.Fatal(err)
	}

	return r
}

func requestOf(t *testing.T, h *networkHarness, id string) workspace.GoldenRequest {
	t.Helper()

	r, err := h.a.GoldenRequest(t.Context(), id)
	if err != nil {
		t.Fatalf("GoldenRequest: %v", err)
	}

	return r
}

// A WRITER'S REQUEST FOR A FIRST GOLDEN IS RECORDED BY GITHUB'S IDS (#1588); a second answers the
// one pending; a person GitHub does not prove, or another than the sign-in named, records nothing.
func TestAWritersRequestForAFirstGoldenIsRecorded(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)

	r, pending, err := h.req.RequestGolden(t.Context(), asked("our toolchain"))
	if err != nil || pending {
		t.Fatalf("RequestGolden = %+v, %v, %v", r, pending, err)
	}

	if r.RepositoryID != netRepoID || r.RequestedByID != 583231 || r.OrganisationID != 9919 ||
		r.RequestedBy != "octocat" || r.Note != "our toolchain" {
		t.Fatalf("recorded %+v", r)
	}

	h.access.mu.Lock()
	proof := h.access.provedAsked
	h.access.mu.Unlock()

	if proof != [3]string{"octocat", "acme", netRepository} {
		t.Fatalf("GitHub was asked to prove %v", proof)
	}

	again, pending, err := h.req.RequestGolden(t.Context(), asked(""))
	if err != nil || !pending || again.ID != r.ID {
		t.Fatalf("a second request = %+v, %v, %v; want the first, pending", again, pending, err)
	}

	if err := h.req.CancelGoldenRequest(t.Context(), r.ID, 583231); err != nil {
		t.Fatal(err)
	}

	impostor := asked("")
	impostor.OwnerID = 1

	if _, _, err := h.req.RequestGolden(t.Context(), impostor); !errors.Is(err, ErrNotTheOwner) {
		t.Fatalf("a request by another than the sign-in named = %v, want ErrNotTheOwner", err)
	}

	h.access.mu.Lock()
	h.access.proveErr = errors.New("github: octocat may not write acme/test")
	h.access.mu.Unlock()

	if _, _, err := h.req.RequestGolden(t.Context(), asked("")); !errors.Is(err, ErrNotProved) {
		t.Fatalf("a request GitHub does not prove = %v, want ErrNotProved", err)
	}

	if all, err := h.a.GoldenRequests(t.Context(), true, 10); err != nil || len(all) != 1 {
		t.Fatalf("GoldenRequests = %d, %v; want the cancelled one alone", len(all), err)
	}

	// A REPOSITORY OUTSIDE ITS ORGANISATION IS REFUSED BEFORE GITHUB IS ASKED.
	h.access.mu.Lock()
	h.access.proveErr = nil
	h.access.mu.Unlock()

	proofs := h.access.proved.Load()

	if _, _, err := h.req.RequestGolden(t.Context(), GoldenAsk{Owner: "octocat", Organisation: "acme",
		Repository: "other/test"}); !errors.Is(err, alloc.ErrWorkspaceRefused) || errors.Is(err, ErrNotProved) {
		t.Fatalf("a repository outside its organisation = %v, want refused before a proof", err)
	}

	if n := h.access.proved.Load(); n != proofs {
		t.Fatalf("GitHub was asked %d proofs of a repository outside its organisation", n-proofs)
	}

	if _, err := h.req.GoldenRequestOfRequester(t.Context(), r.ID, 583232); !errors.Is(err,
		alloc.ErrGoldenRequestNotFound) {
		t.Fatalf("another person's read = %v, want not found", err)
	}
}

// A PRE-APPROVED REQUEST IS BUILT AS IT IS ASKED, with its entry's image and shape and the
// declaration at its default branch, and settled built once its golden publishes; one not
// pre-approved waits for an operator.
func TestAPreApprovedRequestIsBuiltAsItIsAsked(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.declares(appDeclaration)
	h.cfg.Goldens = &config.WorkspaceGoldensConfig{}

	loop := requestLoop(t, h)

	r, _, err := h.req.RequestGolden(t.Context(), asked(""))
	if err != nil {
		t.Fatal(err)
	}

	if err := loop.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := requestOf(t, h, r.ID); got.State != workspace.GoldenRequestRequested {
		t.Fatalf("a request not pre-approved is %s, want requested", got.State)
	}

	h.cfg.Goldens.PreApproved = []config.GoldenPreApproval{{Repository: "acme/*", Image: netImage, VCPU: 2,
		Memory: 4 * config.GiB}}

	if err := loop.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}

	got := requestOf(t, h, r.ID)
	if got.State != workspace.GoldenRequestBuilding || got.GoldenID == "" || got.DecidedBy != "pre-approved" ||
		got.Image != netImage || got.VCPU != 2 {
		t.Fatalf("the pre-approved request is %+v", got)
	}

	g, err := h.a.Golden(t.Context(), got.GoldenID)
	if err != nil {
		t.Fatal(err)
	}

	if g.ApplicationCommit != appCommit || !strings.Contains(g.RequestedBy, "octocat's request "+r.ID) {
		t.Fatalf("its golden is %+v", g)
	}

	(&rebuildHarness{networkHarness: h}).carried(t, g.ID, true)

	if err := loop.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := requestOf(t, h, r.ID); got.State != workspace.GoldenRequestBuilt {
		t.Fatalf("once its golden published, the request is %s", got.State)
	}
}

// A PRE-APPROVAL ADMISSION REFUSES IS RECORDED AS THE REQUEST'S REFUSAL, never adjusted; one GitHub
// could not admit waits a poll.
func TestAPreApprovalAdmissionRefusesIsRefused(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.declares(appDeclaration)
	h.cfg.Goldens = &config.WorkspaceGoldensConfig{PreApproved: []config.GoldenPreApproval{
		{Repository: netRepository, Image: "another@verified", VCPU: 2, Memory: 4 * config.GiB}}}

	r, _, err := h.req.RequestGolden(t.Context(), asked(""))
	if err != nil {
		t.Fatal(err)
	}

	if err := requestLoop(t, h).Pass(t.Context()); err != nil {
		t.Fatal(err)
	}

	got := requestOf(t, h, r.ID)
	if got.State != workspace.GoldenRequestRefused || !strings.Contains(got.Detail, "golden_images") ||
		got.DecidedBy != "pre-approval" {
		t.Fatalf("the request is %+v, want refused naming golden_images", got)
	}
}

// A PRE-APPROVED REQUEST GITHUB COULD NOT ADMIT STAYS REQUESTED, and is not asked again inside a poll.
func TestAPreApprovedRequestGitHubCouldNotAdmitWaits(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.declares(appDeclaration)
	h.cfg.Goldens = &config.WorkspaceGoldensConfig{Poll: "5m", PreApproved: []config.GoldenPreApproval{
		{Repository: netRepository, Image: netImage, VCPU: 2, Memory: 4 * config.GiB}}}

	r, _, err := h.req.RequestGolden(t.Context(), asked(""))
	if err != nil {
		t.Fatal(err)
	}

	h.access.mu.Lock()
	h.access.goldenErr = fmt.Errorf("%w: the token source did not answer", github.ErrTokenUnavailable)
	h.access.mu.Unlock()

	now := time.Now()
	loop, err := NewRebuilds(h.a, h.cfg, &changesAccess{countingAccess: h.access}, nil,
		WithRebuildClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}

	for range 3 {
		if err := loop.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	if got := requestOf(t, h, r.ID); got.State != workspace.GoldenRequestRequested {
		t.Fatalf("the request is %s, want still requested", got.State)
	}

	if n := h.access.read.Load(); n != 1 {
		t.Fatalf("the declaration was read %d times inside a poll, want once", n)
	}

	// A POLL LATER, GitHub answering, it is approved.
	h.access.mu.Lock()
	h.access.goldenErr = nil
	h.access.mu.Unlock()

	now = now.Add(5*time.Minute + time.Second)

	if err := loop.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := requestOf(t, h, r.ID); got.State != workspace.GoldenRequestBuilding {
		t.Fatalf("a poll later, the request is %s, want building", got.State)
	}

	if n := h.access.read.Load(); n != 2 {
		t.Fatalf("the declaration was read %d times, want twice", n)
	}
}

// AN APPROVAL OF A REPOSITORY THAT DECLARES SIZES BUILDS EVERY ONE (#519), whatever shape it was asked
// with, from one read of the declaration: the request approved with the first, each golden of its own
// shape and recording the sizes.
func TestAnApprovalBuildsEveryDeclaredSize(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.cfg.MaxVCPU, h.cfg.MaxMemory = 8, 16*config.GiB
	h.declares(appDeclaration + "sizes:\n  - {name: small, vcpu: 2, memory: 4GiB}\n  - {name: large, vcpu: 4, memory: 8GiB}\n")

	r, _, err := h.req.RequestGolden(t.Context(), asked(""))
	if err != nil {
		t.Fatal(err)
	}

	before := h.access.read.Load()

	// A SHAPE THE REQUEST NAMES BEYOND THE DEPLOYMENT'S IS NEVER BUILT, every size being the
	// declaration's, so it refuses nothing.
	built, err := ApproveGoldenRequest(t.Context(), h.cfg, h.access, h.a, r.ID, alloc.GoldenBuildRequest{Image: netImage,
		VCPU: 64, Memory: 256 * config.GiB}, "ops")
	if err != nil || len(built) != 2 {
		t.Fatalf("ApproveGoldenRequest: %+v, %v; want two goldens", built, err)
	}
	if built[0].VCPU != 2 || built[0].Memory != 4*config.GiB || built[1].VCPU != 4 || built[1].Memory != 8*config.GiB {
		t.Errorf("the goldens are %d/%s and %d/%s; want small then large", built[0].VCPU, built[0].Memory,
			built[1].VCPU, built[1].Memory)
	}
	for _, g := range built {
		if !strings.Contains(g.Sizes, `"name":"small"`) || !strings.Contains(g.Sizes, `"name":"large"`) {
			t.Errorf("golden %s records sizes %q", g.ID, g.Sizes)
		}
	}
	if n := h.access.read.Load() - before; n != 1 {
		t.Errorf("the declaration was read %d times, want once", n)
	}
	if got := requestOf(t, h, r.ID); got.GoldenID != built[0].ID {
		t.Errorf("the request is answered by %s, want the first size's %s", got.GoldenID, built[0].ID)
	}
}

// AN OPERATOR APPROVES A REQUEST BY ITS BUILD, admitted as their own build is; a request no longer
// requested builds nothing.
func TestAnOperatorApprovesARequestByItsBuild(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.declares(appDeclaration)

	r, _, err := h.req.RequestGolden(t.Context(), asked(""))
	if err != nil {
		t.Fatal(err)
	}

	// AN IMAGE NOT ALLOWED IS REFUSED BY ADMISSION, the request left as it was.
	if _, err := ApproveGoldenRequest(t.Context(), h.cfg, h.access, h.a, r.ID, alloc.GoldenBuildRequest{
		Image: "another@verified", VCPU: 2, Memory: 4 * config.GiB}, "ops"); !errors.Is(err,
		alloc.ErrWorkspaceRefused) || !strings.Contains(err.Error(), "golden_images") {
		t.Fatalf("approving with an image not allowed = %v, want refused naming golden_images", err)
	}

	if got := requestOf(t, h, r.ID); got.State != workspace.GoldenRequestRequested {
		t.Fatalf("a refused approval left the request %s", got.State)
	}

	built, err := ApproveGoldenRequest(t.Context(), h.cfg, h.access, h.a, r.ID, alloc.GoldenBuildRequest{Image: netImage,
		VCPU: 2, Memory: 4 * config.GiB, Network: &workspace.Network{Allow: []string{"api.example.com"}}}, "ops")
	if err != nil || len(built) != 1 {
		t.Fatalf("ApproveGoldenRequest: %+v, %v; want one golden", built, err)
	}
	g := built[0]

	if got := requestOf(t, h, r.ID); got.State != workspace.GoldenRequestBuilding || got.GoldenID != g.ID ||
		got.DecidedBy != "ops" || got.Memory != 4*config.GiB || !strings.Contains(got.Network, "api.example.com") {
		t.Fatalf("the approved request is %+v", got)
	}

	if _, err := ApproveGoldenRequest(t.Context(), h.cfg, h.access, h.a, r.ID, alloc.GoldenBuildRequest{
		Image: netImage, VCPU: 2, Memory: 4 * config.GiB}, "ops"); !errors.Is(err, alloc.ErrWorkspaceRefused) {
		t.Fatalf("approving again = %v, want refused", err)
	}
}

// A REQUEST A GOLDEN ANSWERED SINCE IT WAS ASKED IS SETTLED BUILT, its pre-approval never admitted:
// the golden an operator published is the one it asked for.
func TestARequestAnsweredMeanwhileIsNotBuiltAgain(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.declares(appDeclaration)
	h.cfg.Goldens = &config.WorkspaceGoldensConfig{PreApproved: []config.GoldenPreApproval{
		{Repository: netRepository, Image: netImage, VCPU: 2, Memory: 4 * config.GiB}}}

	r, _, err := h.req.RequestGolden(t.Context(), asked(""))
	if err != nil {
		t.Fatal(err)
	}

	operators := h.publish(t, nil)
	reads := h.access.read.Load()

	if err := requestLoop(t, h).Pass(t.Context()); err != nil {
		t.Fatal(err)
	}

	got := requestOf(t, h, r.ID)
	if got.State != workspace.GoldenRequestBuilt || !strings.Contains(got.Detail, operators.ID) {
		t.Fatalf("the request is %+v, want built, answered by %s", got, operators.ID)
	}

	if n := h.access.read.Load(); n != reads {
		t.Fatalf("an answered request was admitted again: %d declaration reads", n-reads)
	}
}

// A FAILURE TO ASK GITHUB IS NOT ITS NO: an admission that could not read the declaration, for a
// reason GitHub never gave, waits; GitHub's definite answers are refused.
func TestAnAdmissionGitHubWasNotAskedWaits(t *testing.T) {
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
		"none":                   {nil, false},
	} {
		if got := AdmissionWaits(tc.err); got != tc.waits {
			t.Errorf("%s: AdmissionWaits = %v, want %v", name, got, tc.waits)
		}
	}

	// THROUGH THE LOOP: a pre-approved request whose declaration could not be read stays requested.
	h := newNetworkHarness(t, ceiling)
	h.cfg.Goldens = &config.WorkspaceGoldensConfig{PreApproved: []config.GoldenPreApproval{
		{Repository: netRepository, Image: netImage, VCPU: 2, Memory: 4 * config.GiB}}}

	r, _, err := h.req.RequestGolden(t.Context(), asked(""))
	if err != nil {
		t.Fatal(err)
	}

	h.access.mu.Lock()
	h.access.goldenErr = local
	h.access.mu.Unlock()

	if err := requestLoop(t, h).Pass(t.Context()); err != nil {
		t.Fatal(err)
	}

	if got := requestOf(t, h, r.ID); got.State != workspace.GoldenRequestRequested {
		t.Fatalf("a request GitHub was not asked about is %s (%q), want still requested", got.State, got.Detail)
	}
}
