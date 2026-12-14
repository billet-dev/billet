package schedulectl

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/workspace"
)

// scriptedPulls answers Find in the order its script gives, the last answer repeated, and Open
// with open; it records each branch read and each open asked.
type scriptedPulls struct {
	mu     sync.Mutex
	finds  []PullRequest
	n      int
	read   []string
	open   Opened
	asked  []OpenAsk
	repoID []int64
	repos  []string
	// start answers every StartOf, starts each in turn where set (the last repeated), fakeStart
	// where neither is; compare answers every Compare, compareBy each pair by "from...head" where
	// set, the run's own branch where neither is; compared records each pair asked.
	start     *Start
	starts    []Start
	nStart    int
	compare   *Compared
	compareBy map[string]Compared
	compared  []string
	// strict answers a pair compareBy does not name as could-not-tell; refs records each StartOf by
	// "repository id ref".
	strict bool
	refs   []string
}

func (p *scriptedPulls) StartOf(_ context.Context, repository string, repositoryID int64, ref string) Start {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.refs = append(p.refs, fmt.Sprintf("%s %d %s", repository, repositoryID, ref))

	switch {
	case len(p.starts) > 0:
		got := p.starts[min(p.nStart, len(p.starts)-1)]
		p.nStart++

		return got
	case p.start != nil:
		return *p.start
	}

	return Start{Told: true, Commit: fakeStart}
}

func (p *scriptedPulls) Compare(_ context.Context, _ string, _ int64, from, head string) Compared {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.compared = append(p.compared, from+"..."+head)

	if got, ok := p.compareBy[from+"..."+head]; ok {
		return got
	}

	if p.strict {
		return Compared{}
	}

	if p.compare != nil {
		return *p.compare
	}

	return ownCommits
}

func (p *scriptedPulls) startRefs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]string(nil), p.refs...)
}

func (p *scriptedPulls) comparisons() []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]string(nil), p.compared...)
}

func (p *scriptedPulls) Find(_ context.Context, repository string, repositoryID int64, branch string) PullRequest {
	p.mu.Lock()
	defer p.mu.Unlock()

	got := p.finds[min(p.n, len(p.finds)-1)]
	p.n++
	p.read = append(p.read, branch)
	p.repoID = append(p.repoID, repositoryID)
	p.repos = append(p.repos, repository)

	return got
}

func (p *scriptedPulls) repositories() []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]string(nil), p.repos...)
}

func (p *scriptedPulls) Open(_ context.Context, ask OpenAsk) Opened {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.asked = append(p.asked, ask)

	return p.open
}

func (p *scriptedPulls) opens() []OpenAsk {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]OpenAsk(nil), p.asked...)
}

func (p *scriptedPulls) reads() ([]string, []int64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]string(nil), p.read...), append([]int64(nil), p.repoID...)
}

// scriptedPublishes answers a head read and a push as it is given, recording the workspace and
// the branch each was asked of.
type scriptedPublishes struct {
	mu         sync.Mutex
	head, push PublishAnswer
	headed     []string
	pushed     []string
}

func (p *scriptedPublishes) Head(_ context.Context, ws workspace.Workspace, branch string) PublishAnswer {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.headed = append(p.headed, ws.ID+" "+branch)

	return p.head
}

func (p *scriptedPublishes) Push(_ context.Context, ws workspace.Workspace, branch string) PublishAnswer {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.pushed = append(p.pushed, ws.ID+" "+branch)

	return p.push
}

// asked is what the guest was asked: each head read and each push, as "<workspace> <branch>".
func (p *scriptedPublishes) asked() ([]string, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]string(nil), p.headed...), append([]string(nil), p.pushed...)
}

// branchOf answers every read of a checkout's branch with branch.
type branchOf string

func (b branchOf) Branch(context.Context, workspace.Workspace) (string, bool) { return string(b), true }

// unreadBranch answers no read of a checkout's branch.
type unreadBranch struct{}

func (unreadBranch) Branch(context.Context, workspace.Workspace) (string, bool) { return "", false }

// baseRef is the ref the publish tests' schedule is opened from.
const baseRef = "release"

// rebuild gives h a controller over the same ledger and requests, reading branches, pulls and
// publishes as given, and its schedule the ref baseRef.
func (h *harness) rebuild(t *testing.T, b Branches, prs PullRequests, pubs Publishes) {
	t.Helper()
	h.rebuildAt(t, baseRef, b, prs, pubs)
}

// rebuildAt is rebuild, its schedule's ref as given.
func (h *harness) rebuildAt(t *testing.T, ref string, b Branches, prs PullRequests, pubs Publishes) {
	t.Helper()

	s, err := h.a.EditSchedule(t.Context(), h.s.ID, h.s.Epoch, cliHand, func(s *schedule.Schedule) error {
		s.Ref = ref

		return nil
	})
	if err != nil {
		t.Fatalf("EditSchedule: %v", err)
	}

	h.s = s

	c, err := New(Deps{Alloc: h.a, Proofs: h.req, Removals: h.req, Agents: h.agents, Branches: b,
		PullRequests: prs, Publishes: pubs, Homes: true, Settings: h.c.settings}, WithClock(h.clock.now))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	h.c = c
}

// finish carries h's one run from its slot to its agent's finish and the pass that publishes it.
func (h *harness) finish(t *testing.T) {
	t.Helper()

	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	h.endRunning(t, slot, Agent{Read: true, State: "finished", Event: "Stop", At: slot.Add(20 * time.Minute)},
		21*time.Minute)
	h.pass(t)
}

const otherHead = "fedcba9876543210fedcba9876543210fedcba98"

func pushedAt(head string, number int, open bool) PullRequest {
	pr := PullRequest{Pushed: schedule.Pushed, Head: head, Number: number, Open: open, DefaultBranch: "main"}
	if number > 0 {
		pr.URL = "https://github.com/acme/test/pull/" + map[int]string{41: "41", 42: "42", 60: "60"}[number]
	}

	return pr
}

var notPushed = PullRequest{Pushed: schedule.NotPushed, DefaultBranch: "main"}

// A FINISHED RUN'S BRANCH IS PUBLISHED BY BILLET, ONE CASE OF THE FLOW EACH (#1321): a pull request
// open for the branch at the checkout's commit is found and nothing opened; a branch GitHub holds
// at the checkout's commit is opened from; a stale branch of the same name, a pull request open for
// it or not, is refused; a branch GitHub does not hold is pushed and opened once GitHub holds the
// commit; GitHub's 422 for one open already is read again and found; GitHub's refusals and the
// guest's are recorded by their closed reasons, keeping only whether GitHub says the branch is
// pushed; a branch that is none, the schedule's ref or the default is refused before the guest is
// asked anything.
func TestAFinishedRunsBranchIsPublishedByBillet(t *testing.T) {
	t.Parallel()

	opened := Opened{Told: true, Number: 50, URL: "https://github.com/acme/test/pull/50"}
	atHead := PublishAnswer{Told: true, Head: fakeHead}

	for name, tc := range map[string]struct {
		branch        string
		finds         []PullRequest
		head, push    PublishAnswer
		open          Opened
		compare       *Compared
		publish       schedule.Publish
		detail        string
		by            schedule.PRBy
		number        int
		url           string
		branchPushed  string
		heads, pushes int
		opens         int
	}{
		"an open pull request at the checkout's commit": {finds: []PullRequest{pushedAt(fakeHead, 42, true)},
			head: atHead, publish: schedule.PublishFound, by: schedule.PRByFound, number: 42,
			url: "https://github.com/acme/test/pull/42", branchPushed: schedule.Pushed, heads: 1},
		"an open pull request at another commit": {finds: []PullRequest{pushedAt(otherHead, 42, true)}, head: atHead,
			publish: schedule.PublishRefused, detail: schedule.PublishBranchDiffers, branchPushed: schedule.Pushed,
			heads: 1},
		"pushed with none open, at the checkout's commit": {finds: []PullRequest{pushedAt(fakeHead, 41, false)},
			head: atHead, open: opened, publish: schedule.PublishOpened, by: schedule.PRByBillet, number: 50,
			url: "https://github.com/acme/test/pull/50", branchPushed: schedule.Pushed, heads: 1, opens: 1},
		"pushed at another commit, a stale branch": {finds: []PullRequest{pushedAt(otherHead, 41, false)}, head: atHead,
			publish: schedule.PublishRefused, detail: schedule.PublishBranchDiffers, branchPushed: schedule.Pushed,
			heads: 1},
		"a head the guest refused": {finds: []PullRequest{pushedAt(fakeHead, 41, false)},
			head:    PublishAnswer{Told: true, Refused: schedule.PublishGoldenTooOld},
			publish: schedule.PublishRefused, detail: schedule.PublishGoldenTooOld, branchPushed: schedule.Pushed,
			heads: 1},
		"not pushed, then pushed": {finds: []PullRequest{notPushed, pushedAt(fakeHead, 0, false)}, push: atHead,
			open: opened, publish: schedule.PublishOpened, by: schedule.PRByBillet, number: 50,
			url: "https://github.com/acme/test/pull/50", branchPushed: schedule.Pushed, pushes: 1, opens: 1},
		"opened already": {finds: []PullRequest{pushedAt(fakeHead, 41, false), pushedAt(fakeHead, 60, true)},
			head: atHead, open: Opened{Told: true, Exists: true}, publish: schedule.PublishFound, by: schedule.PRByFound,
			number: 60, url: "https://github.com/acme/test/pull/60", branchPushed: schedule.Pushed, heads: 1,
			opens: 1},
		"nothing to merge": {finds: []PullRequest{pushedAt(fakeHead, 41, false)}, head: atHead,
			open:    Opened{Told: true, Refused: schedule.PublishNoCommits},
			publish: schedule.PublishRefused, detail: schedule.PublishNoCommits, branchPushed: schedule.Pushed,
			heads: 1, opens: 1},
		"a push the remote rejected": {finds: []PullRequest{notPushed},
			push:    PublishAnswer{Told: true, Refused: schedule.PublishRejected},
			publish: schedule.PublishRefused, detail: schedule.PublishRejected, branchPushed: schedule.NotPushed,
			pushes: 1},
		"a node too old to publish": {finds: []PullRequest{notPushed},
			push:    PublishAnswer{Told: true, Refused: schedule.PublishNodeTooOld},
			publish: schedule.PublishRefused, detail: schedule.PublishNodeTooOld, branchPushed: schedule.NotPushed,
			pushes: 1},
		"an open pull request of another's commits": {finds: []PullRequest{pushedAt(fakeHead, 42, true)}, head: atHead,
			compare: &Compared{Told: true, Status: "ahead", Listed: true, Commits: []CommitBy{
				{AuthorEmail: "9+mona@users.noreply.github.com", AuthorID: 9}}},
			publish: schedule.PublishRefused, detail: schedule.PublishNotTheRuns, branchPushed: schedule.Pushed,
			heads: 1},
		"one of its commits another's": {finds: []PullRequest{pushedAt(fakeHead, 41, false)}, head: atHead,
			compare: &Compared{Told: true, Status: "ahead", Listed: true, Commits: []CommitBy{
				ownCommits.Commits[0], {AuthorEmail: "mona@example.com", CommitterEmail: "mona@example.com", AuthorID: 9}}},
			publish: schedule.PublishRefused, detail: schedule.PublishNotTheRuns, branchPushed: schedule.Pushed,
			heads: 1},
		"commits its owner's account made": {finds: []PullRequest{pushedAt(fakeHead, 42, true)}, head: atHead,
			compare: &Compared{Told: true, Status: "ahead", Listed: true, Commits: []CommitBy{
				{AuthorEmail: "octocat@example.com", CommitterEmail: "noreply@github.com", AuthorID: ownerID}}},
			publish: schedule.PublishFound, by: schedule.PRByFound, number: 42,
			url: "https://github.com/acme/test/pull/42", branchPushed: schedule.Pushed, heads: 1},
		"commits committed under its guest's identity, opened": {finds: []PullRequest{pushedAt(fakeHead, 41, false)},
			head: atHead, open: opened, compare: &Compared{Told: true, Status: "ahead", Listed: true, Commits: []CommitBy{
				{AuthorEmail: "mona@example.com", CommitterEmail: "583231+OctoCat@users.noreply.github.com",
					AuthorID: 9}}},
			publish: schedule.PublishOpened, by: schedule.PRByBillet, number: 50,
			url: "https://github.com/acme/test/pull/50", branchPushed: schedule.Pushed, heads: 1, opens: 1},
		"a pull request found open of another's commits its owner committed": {
			finds: []PullRequest{pushedAt(fakeHead, 42, true)}, head: atHead,
			compare: &Compared{Told: true, Status: "ahead", Listed: true, Commits: []CommitBy{
				{AuthorEmail: "mona@example.com", CommitterEmail: "octocat@example.com", AuthorID: 9,
					CommitterID: ownerID}}},
			publish: schedule.PublishRefused, detail: schedule.PublishNotTheRuns, branchPushed: schedule.Pushed,
			heads: 1},
		"commits authored under its guest's identity, committed by another": {
			finds: []PullRequest{pushedAt(fakeHead, 42, true)}, head: atHead,
			compare: &Compared{Told: true, Status: "ahead", Listed: true, Commits: []CommitBy{
				{AuthorEmail: "583231+octocat@users.noreply.github.com", CommitterEmail: "noreply@github.com",
					CommitterID: 19864447}}},
			publish: schedule.PublishFound, by: schedule.PRByFound, number: 42,
			url: "https://github.com/acme/test/pull/42", branchPushed: schedule.Pushed, heads: 1},
		"commits its owner's account committed, opened": {finds: []PullRequest{pushedAt(fakeHead, 41, false)},
			head: atHead, open: opened, compare: &Compared{Told: true, Status: "ahead", Listed: true,
				Commits: []CommitBy{{AuthorEmail: "mona@example.com", CommitterEmail: "octocat@example.com", AuthorID: 9,
					CommitterID: ownerID}}},
			publish: schedule.PublishOpened, by: schedule.PRByBillet, number: 50,
			url: "https://github.com/acme/test/pull/50", branchPushed: schedule.Pushed, heads: 1, opens: 1},
		"a branch not built on the run's start": {finds: []PullRequest{pushedAt(fakeHead, 42, true)}, head: atHead,
			compare: &Compared{Told: true, Status: "diverged", Listed: true, Commits: ownCommits.Commits},
			publish: schedule.PublishRefused, detail: schedule.PublishNotTheRuns, branchPushed: schedule.Pushed,
			heads: 1},
		"a branch that adds nothing": {finds: []PullRequest{pushedAt(fakeHead, 42, true)}, head: atHead,
			compare: &Compared{Told: true, Status: "identical", Listed: true}, publish: schedule.PublishRefused,
			detail: schedule.PublishNotTheRuns, branchPushed: schedule.Pushed, heads: 1},
		"a comparison GitHub could not list whole": {finds: []PullRequest{pushedAt(fakeHead, 42, true)}, head: atHead,
			compare: &Compared{Told: true, Status: "ahead", Commits: ownCommits.Commits},
			publish: schedule.PublishRefused, detail: schedule.PublishCommitsUnlisted, branchPushed: schedule.Pushed,
			heads: 1},
		"pushed by its guest, of another's commits its owner committed": {
			finds: []PullRequest{notPushed, pushedAt(fakeHead, 0, false)}, push: atHead, open: opened,
			compare: &Compared{Told: true, Status: "ahead", Listed: true, Commits: []CommitBy{
				{AuthorEmail: "mona@example.com", CommitterEmail: "583231+octocat@users.noreply.github.com",
					AuthorID: 9}}},
			publish: schedule.PublishOpened, by: schedule.PRByBillet, number: 50,
			url: "https://github.com/acme/test/pull/50", branchPushed: schedule.Pushed, pushes: 1, opens: 1},
		"pushed by its guest, of another's commits": {finds: []PullRequest{notPushed, pushedAt(fakeHead, 0, false)},
			push: atHead, compare: &Compared{Told: true, Status: "ahead", Listed: true, Commits: []CommitBy{
				{AuthorEmail: "mona@example.com", CommitterEmail: "mona@example.com", AuthorID: 9}}},
			publish: schedule.PublishRefused, detail: schedule.PublishNotTheRuns, branchPushed: schedule.Pushed,
			pushes: 1},
		"the default branch": {branch: "main", finds: []PullRequest{pushedAt(fakeHead, 0, false)}, head: atHead,
			publish: schedule.PublishRefused, detail: schedule.PublishBaseBranch, branchPushed: schedule.Pushed},
		"the schedule's ref": {branch: baseRef, finds: []PullRequest{pushedAt(fakeHead, 0, false)}, head: atHead,
			publish: schedule.PublishRefused, detail: schedule.PublishBaseBranch, branchPushed: schedule.Pushed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, schedule.EndDestroy, 0)

			branch := tc.branch
			if branch == "" {
				branch = "billet/fix-flaky"
			}

			prs := &scriptedPulls{finds: tc.finds, open: tc.open, compare: tc.compare}
			pubs := &scriptedPublishes{head: tc.head, push: tc.push}
			h.rebuild(t, branchOf(branch), prs, pubs)
			h.finish(t)

			run := h.only(t)
			if run.StartCommit != fakeStart {
				t.Errorf("the run started from %q, want GitHub's %q", run.StartCommit, fakeStart)
			}

			// EVERY START ASKED IS OF THE REF THE RUN'S WORKSPACE WAS MADE AT, IN ITS REPOSITORY.
			for _, ref := range prs.startRefs() {
				if want := fmt.Sprintf("%s %d %s", h.s.Repository, h.s.RepositoryID, baseRef); ref != want {
					t.Errorf("GitHub was asked the start of %q, want %q", ref, want)
				}
			}

			// EVERY COMPARISON IS OF THE VERY COMMIT GITHUB AND THE GUEST AGREED ON WITH THE ONE THE RUN
			// STARTED FROM, never a name GitHub would resolve again; the base has not moved, so one does.
			for _, c := range prs.comparisons() {
				if c != fakeStart+"..."+fakeHead {
					t.Errorf("GitHub was asked to compare %q, want %q", c, fakeStart+"..."+fakeHead)
				}
			}

			if run.State != schedule.RunEnded || run.Outcome != schedule.OutcomeFinished || run.Publish != tc.publish ||
				run.PublishDetail != tc.detail || run.PRBy != tc.by || run.PRNumber != tc.number || run.PRURL != tc.url ||
				run.BranchPushed != tc.branchPushed {
				t.Errorf("the run is %s/%s, published %q (%q) by %q with PR %d %q, branch %q; want ended finished, "+
					"%q (%q) by %q with PR %d %q, branch %q", run.State, run.Outcome, run.Publish, run.PublishDetail,
					run.PRBy, run.PRNumber, run.PRURL, run.BranchPushed, tc.publish, tc.detail, tc.by, tc.number,
					tc.url, tc.branchPushed)
			}

			// THE GUEST IS ASKED OF THE RUN'S OWN WORKSPACE AND BRANCH, AND GITHUB OF THE SCHEDULE'S
			// REPOSITORY AND THE BRANCH.
			heads, pushes := pubs.asked()
			if len(heads) != tc.heads || len(pushes) != tc.pushes || len(prs.opens()) != tc.opens {
				t.Errorf("the guest was asked %q heads and %q pushes, and GitHub %d opens; want %d, %d and %d",
					heads, pushes, len(prs.opens()), tc.heads, tc.pushes, tc.opens)
			}

			for _, asked := range append(heads, pushes...) {
				if asked != run.WorkspaceID+" "+branch {
					t.Errorf("the guest was asked %q, want of %s %s", asked, run.WorkspaceID, branch)
				}
			}

			branches, ids := prs.reads()
			repos := prs.repositories()

			for i := range branches {
				if branches[i] != branch || ids[i] != h.s.RepositoryID || repos[i] != h.s.Repository {
					t.Errorf("GitHub was asked of %q in repository %s (%d), want %q in %s (%d)", branches[i], repos[i],
						ids[i], branch, h.s.Repository, h.s.RepositoryID)
				}
			}

			// THE OPEN NAMES THE RUN'S BRANCH INTO THE SCHEDULE'S REF, ITS OWNER BY THEIR IDS, AND SAYS
			// WHO BILLET OPENED IT FOR AND WHEN THE RUN STARTED, NEVER ITS PROMPT.
			for _, ask := range prs.opens() {
				if ask.Head != branch || ask.Base != baseRef || ask.OwnerID != h.s.OwnerID ||
					ask.OrganisationID != h.s.OrganisationID || ask.RepositoryID != h.s.RepositoryID ||
					ask.Repository != h.s.Repository || ask.Title != "nightly: "+branch ||
					!strings.Contains(ask.Body, "billet opened this pull request for octocat's schedule nightly, run "+
						run.ID+".") || !strings.Contains(ask.Body, run.StartedAt.UTC().Format(time.RFC3339)) ||
					strings.Contains(ask.Body, h.s.Prompt) {
					t.Errorf("billet asked GitHub to open %+v", ask)
				}
			}
		})
	}
}

// A PUBLISH ANYTHING COULD NOT ANSWER HOLDS ITS RUN IN ENDING, ONE ROW EACH: a branch the guest
// names as none, a guest that could not say its head or push, GitHub not yet holding the commit
// pushed or holding another, and an open GitHub says is there that a read again cannot find at
// the checkout's commit. Nothing is recorded refused, and nothing is opened before GitHub says it
// holds the commit.
func TestAPublishThatCannotBeToldHoldsItsRun(t *testing.T) {
	t.Parallel()

	opens := Opened{Told: true, Number: 50, URL: "https://github.com/acme/test/pull/50"}
	atHead := PublishAnswer{Told: true, Head: fakeHead}

	for name, tc := range map[string]struct {
		branch     Branches
		finds      []PullRequest
		head, push PublishAnswer
		open       Opened
		opens      int
	}{
		"a branch the guest names as none": {branch: branchOf(""), finds: []PullRequest{notPushed}, open: opens},
		"a head the guest could not say":   {finds: []PullRequest{pushedAt(fakeHead, 41, false)}, open: opens},
		"a push the guest could not say":   {finds: []PullRequest{notPushed}, open: opens},
		"a push GitHub does not show yet": {finds: []PullRequest{notPushed, notPushed}, push: atHead,
			open: opens},
		"a push GitHub shows at another commit": {finds: []PullRequest{notPushed, pushedAt(otherHead, 0, false)},
			push: atHead, open: opens},
		"an open GitHub says exists and cannot be found": {finds: []PullRequest{pushedAt(fakeHead, 41, false)},
			head: atHead, open: Opened{Told: true, Exists: true}, opens: 1},
		"an open GitHub says exists, found at another commit": {finds: []PullRequest{pushedAt(fakeHead, 41, false),
			pushedAt(otherHead, 60, true)}, head: atHead, open: Opened{Told: true, Exists: true}, opens: 1},
		"an open GitHub could not answer": {finds: []PullRequest{pushedAt(fakeHead, 41, false)}, head: atHead,
			opens: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := tc.branch
			if b == nil {
				b = branches{}
			}

			h := newHarness(t, schedule.EndDestroy, 0)
			prs := &scriptedPulls{finds: tc.finds, open: tc.open}
			pubs := &scriptedPublishes{head: tc.head, push: tc.push}
			h.rebuild(t, b, prs, pubs)
			h.finish(t)

			// A BRANCH NAMED AS NONE ASKS NOTHING OF THE GUEST OR GITHUB.
			if tc.branch != nil {
				heads, pushes := pubs.asked()
				if read, _ := prs.reads(); len(heads) != 0 || len(pushes) != 0 || len(read) != 0 {
					t.Errorf("a branch named as none asked the guest %q and %q, and GitHub of %q", heads, pushes, read)
				}
			}

			if run := h.only(t); run.State != schedule.RunEnding || run.PublishSince.IsZero() || run.Publish != "" ||
				run.Removal != "" {
				t.Errorf("the run is %+v, want held in ending with its publish begun and nothing recorded", run)
			}

			if got := len(prs.opens()); got != tc.opens {
				t.Errorf("billet asked GitHub to open %d pull requests, want %d", got, tc.opens)
			}
		})
	}
}

// A SCHEDULE'S REF IN FULL IS ITS BRANCH BY ITS SHORT NAME: a run on that branch is refused as
// the base, and another's pull request is opened into it by that name.
func TestAScheduleRefInFullIsItsBranch(t *testing.T) {
	t.Parallel()

	for branch, want := range map[string]schedule.Publish{baseRef: schedule.PublishRefused,
		"billet/fix": schedule.PublishOpened} {
		h := newHarness(t, schedule.EndDestroy, 0)
		prs := &scriptedPulls{finds: []PullRequest{pushedAt(fakeHead, 0, false)},
			open: Opened{Told: true, Number: 50, URL: "https://github.com/acme/test/pull/50"}}
		h.rebuildAt(t, "refs/heads/"+baseRef, branchOf(branch), prs,
			&scriptedPublishes{head: PublishAnswer{Told: true, Head: fakeHead}})
		h.finish(t)

		if run := h.only(t); run.Publish != want || want == schedule.PublishRefused &&
			run.PublishDetail != schedule.PublishBaseBranch {
			t.Errorf("a run on %s under refs/heads/%s is %+v, want %s", branch, baseRef, run, want)
		}

		for _, ask := range prs.opens() {
			if ask.Base != baseRef {
				t.Errorf("billet opened into %q, want %q", ask.Base, baseRef)
			}
		}
	}
}

// A PUBLISH BEGUN AND NEVER ANSWERED, ITS WORKSPACE STOPPED MEANWHILE, IS UNREAD: a push may have
// landed, so the run never reads as one billet did not try.
func TestAPublishWhoseWorkspaceStoppedIsUnread(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := newHarness(t, schedule.EndDestroy, 0)
	h.rebuild(t, branches{}, &scriptedPulls{finds: []PullRequest{{Pushed: schedule.Unknown}}}, &scriptedPublishes{})
	h.finish(t)

	run := h.only(t)
	if run.State != schedule.RunEnding || run.PublishSince.IsZero() {
		t.Fatalf("the run is %+v, want held in ending with its publish begun", run)
	}

	if err := h.a.RequestWorkspace(ctx, run.WorkspaceID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace suspend: %v", err)
	}

	ws, err := h.a.Workspace(ctx, run.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := h.a.BeginSuspend(ctx, ws.ID, ws.Epoch); err != nil {
		t.Fatalf("BeginSuspend: %v", err)
	}

	h.pass(t)

	if run = h.only(t); run.State != schedule.RunEnded || run.Publish != schedule.PublishUnread {
		t.Errorf("a run whose workspace stopped mid-publish is %+v, want ended, its publish unread", run)
	}
}

// heldPush is a guest whose push is held until it is released or its context ends, and which
// records whether its context ended.
type heldPush struct {
	scriptedPublishes
	started, release chan struct{}
	ended            atomic.Bool
	// given is how long the push had left of its context when it began.
	given atomic.Int64
}

func newHeldPush() *heldPush {
	return &heldPush{scriptedPublishes: scriptedPublishes{push: PublishAnswer{Told: true, Head: fakeHead}},
		started: make(chan struct{}), release: make(chan struct{})}
}

func (p *heldPush) Push(ctx context.Context, ws workspace.Workspace, branch string) PublishAnswer {
	if deadline, ok := ctx.Deadline(); ok {
		p.given.Store(int64(time.Until(deadline)))
	}

	close(p.started)

	select {
	case <-p.release:
	case <-ctx.Done():
		// A MOMENT BEFORE IT SAYS SO, as a push's git takes to be killed: what a Run that did
		// not join it would return within.
		time.Sleep(200 * time.Millisecond)
		p.ended.Store(true)

		return PublishAnswer{}
	}

	return p.scriptedPublishes.Push(ctx, ws, branch)
}

// begun waits for p's push to begin.
func (p *heldPush) begun(t *testing.T) {
	t.Helper()

	select {
	case <-p.started:
	case <-time.After(30 * time.Second):
		t.Fatal("the publish's push never began")
	}
}

// heldHarness is a harness whose run's agent finished, its publish's push held, and GitHub
// answering a pushed branch's open with pull request 50.
func heldHarness(t *testing.T) (*harness, *heldPush, *scriptedPulls) {
	t.Helper()

	h := newHarness(t, schedule.EndDestroy, 0)
	pubs := newHeldPush()
	prs := &scriptedPulls{finds: []PullRequest{notPushed, pushedAt(fakeHead, 0, false)},
		open: Opened{Told: true, Number: 50, URL: "https://github.com/acme/test/pull/50"}}
	h.rebuild(t, branches{}, prs, pubs)

	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	h.endRunning(t, slot, Agent{Read: true, State: "finished", Event: "Stop", At: slot.Add(20 * time.Minute)},
		21*time.Minute)

	return h, pubs, prs
}

// passReturns runs one pass, failing the test if it waits on anything.
func (h *harness) passReturns(t *testing.T) {
	t.Helper()

	passed := make(chan error, 1)

	go func() { passed <- h.c.Pass(t.Context()) }()

	select {
	case err := <-passed:
		if err != nil {
			t.Fatalf("Pass: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a pass waited on a push")
	}
}

// joined waits for every publish under way, failing the test if one goes on past a bound no
// ended publish would reach.
func (h *harness) joined(t *testing.T) {
	t.Helper()

	done := make(chan struct{})

	go func() {
		h.c.publishers.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("a publish went on after its run no longer waited for it")
	}
}

// suspend stops the run's workspace, as its owner's suspend does.
func (h *harness) suspend(t *testing.T, run schedule.Run) {
	t.Helper()

	ctx := t.Context()

	if err := h.a.RequestWorkspace(ctx, run.WorkspaceID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace suspend: %v", err)
	}

	ws, err := h.a.Workspace(ctx, run.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := h.a.BeginSuspend(ctx, ws.ID, ws.Epoch); err != nil {
		t.Fatalf("BeginSuspend: %v", err)
	}
}

// A PUSH NEVER HOLDS A PASS: neither the pass that begins a publish nor any after it waits while
// its push runs, and a later one records what it came to.
func TestAPushNeverHoldsAPass(t *testing.T) {
	t.Parallel()

	h, pubs, _ := heldHarness(t)
	t.Cleanup(func() { close(pubs.release); h.c.publishers.Wait() })

	h.passReturns(t)
	pubs.begun(t)

	if run := h.only(t); run.State != schedule.RunEnding || run.PublishSince.IsZero() {
		t.Errorf("while its push runs the run is %+v, want held in ending, its publish begun", run)
	}

	// EACH ATTEMPT IS BOUNDED BY ITSELF, whatever its caller's context.
	if given := time.Duration(pubs.given.Load()); publishAttempt != 4*time.Minute || given <= 0 ||
		given > publishAttempt || given < publishAttempt-time.Minute {
		t.Errorf("an attempt of %s was given %s", publishAttempt, given)
	}

	h.clock.set(h.clock.now().Add(publishEvery))
	h.passReturns(t)

	if run := h.only(t); run.State != schedule.RunEnding {
		t.Errorf("a later pass while its push runs leaves the run %+v, want held in ending", run)
	}

	pubs.release <- struct{}{}
	h.c.publishers.Wait()
	h.pass(t)

	if run := h.only(t); run.State != schedule.RunEnded || run.Publish != schedule.PublishOpened || run.PRNumber != 50 {
		t.Errorf("once its push ended the run is %+v, want ended, opened", run)
	}
}

// A PUBLISH UNDER WAY WHEN ITS WORKSPACE STOPS IS ENDED, and the run recorded unread, since its
// push may have landed: nothing is opened for a run already recorded.
func TestAPublishUnderWayWhenItsWorkspaceStopsIsEnded(t *testing.T) {
	t.Parallel()

	h, pubs, prs := heldHarness(t)
	t.Cleanup(func() { close(pubs.release) })

	h.passReturns(t)
	pubs.begun(t)
	h.suspend(t, h.only(t))
	h.passReturns(t)

	if run := h.only(t); run.State != schedule.RunEnded || run.Publish != schedule.PublishUnread || run.PRNumber != 0 {
		t.Errorf("a run whose workspace stopped mid-push is %+v, want ended, its publish unread", run)
	}

	h.joined(t)

	if !pubs.ended.Load() || len(prs.opens()) != 0 {
		t.Errorf("a publish whose run was recorded went on: its push's context ended %t, %d opens",
			pubs.ended.Load(), len(prs.opens()))
	}
}

// AN ANSWER ALREADY IN IS RECORDED, ITS WORKSPACE STOPPED SINCE OR NOT: the pull request GitHub
// opened for billet is billet's.
func TestAPublishAnsweredBeforeItsWorkspaceStoppedIsRecorded(t *testing.T) {
	t.Parallel()

	h, pubs, _ := heldHarness(t)

	h.passReturns(t)
	pubs.begun(t)
	close(pubs.release)
	h.c.publishers.Wait()
	h.suspend(t, h.only(t))
	h.passReturns(t)

	if run := h.only(t); run.State != schedule.RunEnded || run.Publish != schedule.PublishOpened ||
		run.PRBy != schedule.PRByBillet || run.PRNumber != 50 {
		t.Errorf("a publish answered before its workspace stopped is %+v, want opened by billet", run)
	}
}

// RUN ENDS EVERY PUBLISH UNDER WAY WITH ITS CONTEXT, AND RETURNS ONLY ONCE EACH HAS.
func TestRunEndsAndJoinsItsPublishes(t *testing.T) {
	t.Parallel()

	h, pubs, _ := heldHarness(t)

	ctx, cancel := context.WithCancel(t.Context())
	returned := make(chan struct{})

	go func() {
		h.c.Run(ctx)
		close(returned)
	}()

	pubs.begun(t)
	cancel()

	select {
	case <-returned:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return once its context ended")
	}

	if !pubs.ended.Load() {
		t.Error("Run returned before its publish's push saw its context end")
	}
}

// A PUBLISH GITHUB CANNOT ANSWER HOLDS ITS RUN IN ENDING, ITS WORKSPACE RUNNING FOR IT, FOR TEN
// MINUTES: asked again at most every thirty seconds, then recorded unread and ended by its policy.
func TestAPublishThatCannotBeToldIsHeldThenUnread(t *testing.T) {
	t.Parallel()

	if publishFor != 10*time.Minute || publishEvery != 30*time.Second {
		t.Fatalf("a publish is held %s and asked every %s, want ten minutes and thirty seconds", publishFor,
			publishEvery)
	}

	h := newHarness(t, schedule.EndDestroy, 0)
	prs := &scriptedPulls{finds: []PullRequest{{Pushed: schedule.Unknown}}}
	h.rebuild(t, branches{}, prs, &scriptedPublishes{})
	h.finish(t)

	run := h.only(t)
	if run.State != schedule.RunEnding || run.PublishSince.IsZero() || run.Publish != "" || run.Removal != "" {
		t.Fatalf("a run whose publish GitHub cannot answer is %+v, want held in ending with its publish begun", run)
	}

	began := run.PublishSince
	finds := func() int { read, _ := prs.reads(); return len(read) }
	asked := finds()

	// WITHIN THIRTY SECONDS: not asked again.
	h.clock.set(began.Add(publishEvery - time.Second))
	h.pass(t)

	if finds() != asked {
		t.Errorf("a held run's publish was asked again within %s", publishEvery)
	}

	// PAST THEM, STILL WITHIN ITS BOUND: asked again, and held.
	h.clock.set(began.Add(publishEvery))
	h.pass(t)

	if finds() != asked+1 {
		t.Errorf("a held run's publish was asked %d more times past %s, want once", finds()-asked, publishEvery)
	}

	if run = h.only(t); run.State != schedule.RunEnding || !run.PublishSince.Equal(began) {
		t.Fatalf("within its bound the run is %+v, want held, its publish's start kept", run)
	}

	// PAST IT: unread, and ended, its removal asked by its policy, with no attempt begun.
	asked = finds()

	h.clock.set(began.Add(publishFor))
	h.pass(t)

	if finds() != asked {
		t.Errorf("a publish past its bound was asked again %d times", finds()-asked)
	}

	if run = h.only(t); run.State != schedule.RunEnded || run.Publish != schedule.PublishUnread ||
		run.Removal != schedule.RemovalRequested {
		t.Errorf("past its bound the run is %+v, want ended, its publish unread and its removal asked", run)
	}
}

// A PUBLISH HELD AND THEN ANSWERED ENDS ITS RUN ON THAT ANSWER: GitHub coming back within the bound
// opens the pull request, and the run is never recorded unread.
func TestAHeldPublishIsDecidedOnceAnswered(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	prs := &scriptedPulls{finds: []PullRequest{{Pushed: schedule.Unknown}, pushedAt(fakeHead, 41, false)},
		open: Opened{Told: true, Number: 50, URL: "https://github.com/acme/test/pull/50"}}
	h.rebuild(t, branches{}, prs, &scriptedPublishes{head: PublishAnswer{Told: true, Head: fakeHead}})
	h.finish(t)

	began := h.only(t).PublishSince
	h.clock.set(began.Add(publishEvery))
	h.pass(t)

	if run := h.only(t); run.State != schedule.RunEnded || run.Publish != schedule.PublishOpened || run.PRNumber != 50 ||
		!run.PublishSince.Equal(began) {
		t.Errorf("a publish answered once held is %+v, want ended, opened, its start kept", run)
	}
}

// A BRANCH ITS GUEST COULD NOT NAME HOLDS THE RUN TOO: could-not-tell, never no branch.
func TestABranchThatCannotBeReadHoldsTheRun(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	pubs := &scriptedPublishes{}
	h.rebuild(t, unreadBranch{}, &scriptedPulls{finds: []PullRequest{notPushed}}, pubs)
	h.finish(t)

	if run := h.only(t); run.State != schedule.RunEnding || run.Publish != "" {
		t.Errorf("a run whose branch could not be read is %+v, want held in ending", run)
	}

	if heads, pushes := pubs.asked(); len(heads) != 0 || len(pushes) != 0 {
		t.Errorf("the guest was asked %q and %q", heads, pushes)
	}
}

// ONLY A FINISHED RUN IS PUBLISHED: one its time limit ended records its branch as GitHub says,
// and billet pushes and opens nothing.
func TestOnlyAFinishedRunIsPublished(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	prs := &scriptedPulls{finds: []PullRequest{notPushed}, open: Opened{Told: true, Number: 50}}
	pubs := &scriptedPublishes{push: PublishAnswer{Told: true, Head: fakeHead}}
	h.rebuild(t, branches{}, prs, pubs)
	h.timedOut(t, time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))
	h.pass(t)

	run := h.only(t)
	if run.Outcome != schedule.OutcomeTimedOut || run.State != schedule.RunEnded || run.Publish != "" ||
		run.BranchPushed != schedule.NotPushed {
		t.Errorf("a timed-out run is %+v, want ended unpublished, its branch recorded not pushed", run)
	}

	if heads, pushes := pubs.asked(); len(heads) != 0 || len(pushes) != 0 || len(prs.opens()) != 0 {
		t.Errorf("a timed-out run asked %q, %q and %d opens", heads, pushes, len(prs.opens()))
	}
}

// A RUN WHOSE START WAS NEVER RECORDED PUBLISHES NOTHING (#1425): nothing proves its branch its own, so
// it is refused before anything is pushed, read of its guest or compared.
func TestARunWithNoStartRecordedIsNeverPublished(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	prs := &scriptedPulls{finds: []PullRequest{notPushed}, start: &Start{Told: true}}
	pubs := &scriptedPublishes{push: PublishAnswer{Told: true, Head: fakeHead}}
	h.rebuild(t, branchOf("billet/fix-flaky"), prs, pubs)
	h.finish(t)

	run := h.only(t)
	if run.State != schedule.RunEnded || run.Publish != schedule.PublishRefused ||
		run.PublishDetail != schedule.PublishNotTheRuns || run.StartCommit != "" {
		t.Errorf("a run with no start is %s, published %q (%q), started from %q; want ended, refused %q", run.State,
			run.Publish, run.PublishDetail, run.StartCommit, schedule.PublishNotTheRuns)
	}

	if heads, pushes := pubs.asked(); len(heads)+len(pushes)+len(prs.comparisons())+len(prs.opens()) != 0 {
		t.Errorf("a run with no start asked heads %q, pushes %q, comparisons %q and %d opens; want none", heads,
			pushes, prs.comparisons(), len(prs.opens()))
	}
}

// A COMPARISON GITHUB COULD NOT ANSWER HOLDS THE RUN IN ENDING (#1425): could-not-tell, never a refusal,
// and nothing is opened.
func TestAComparisonThatCannotBeToldHoldsItsRun(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	prs := &scriptedPulls{finds: []PullRequest{pushedAt(fakeHead, 41, false)}, compare: &Compared{},
		open: Opened{Told: true, Number: 50, URL: "https://github.com/acme/test/pull/50"}}
	pubs := &scriptedPublishes{head: PublishAnswer{Told: true, Head: fakeHead}}
	h.rebuild(t, branchOf("billet/fix-flaky"), prs, pubs)
	h.finish(t)

	if run := h.only(t); run.State != schedule.RunEnding || run.Publish != "" || len(prs.opens()) != 0 {
		t.Errorf("a comparison GitHub could not answer left the run %s, published %q, %d opens; want ending, nothing "+
			"recorded or opened", run.State, run.Publish, len(prs.opens()))
	}
}

// A RUN'S START GITHUB COULD NOT READ HOLDS IT FIRING (#1425): no workspace is made for a run whose start
// is unknown, and the next pass that reads it starts it from that commit.
func TestARunWhoseStartCannotBeReadIsHeld(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	prs := &scriptedPulls{finds: []PullRequest{notPushed}, start: &Start{}}
	h.rebuild(t, branchOf("billet/fix-flaky"), prs, &scriptedPublishes{})

	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	h.clock.set(slot)
	h.pass(t)

	if run := h.only(t); run.State != schedule.RunFiring || run.WorkspaceID != "" {
		t.Fatalf("a run whose start GitHub could not read is %s on %q, want firing with no workspace", run.State,
			run.WorkspaceID)
	}

	prs.mu.Lock()
	prs.start = &Start{Told: true, Commit: fakeHead}
	prs.mu.Unlock()

	h.clock.set(slot.Add(time.Minute))
	h.pass(t)

	if run := h.only(t); run.State != schedule.RunStarting || run.StartCommit != fakeHead {
		t.Errorf("once GitHub answered the run is %s from %q, want starting from %s", run.State, run.StartCommit,
			fakeHead)
	}
}

// A RUN'S BRANCH IS JUDGED ONLY BY WHAT ITS BASE DOES NOT HOLD NOW (#1425): the base's own commits since
// the run started, cloned in or merged in, are never the run's to prove, so a base that moved publishes
// the run's own work; a branch not built on the run's start, or one adding another's commits the base
// does not hold, is refused.
func TestARunsBranchIsJudgedOnlyByWhatItsBaseDoesNotHold(t *testing.T) {
	t.Parallel()

	const baseNow = "2222222222222222222222222222222222222222"

	teammates := Compared{Told: true, Status: "ahead", Listed: true, Commits: []CommitBy{
		{AuthorEmail: "mona@example.com", CommitterEmail: "mona@example.com", AuthorID: 9}, ownCommits.Commits[0]}}

	for name, tc := range map[string]struct {
		fromStart, fromBase Compared
		baseUnread          bool
		// startOnly is refused on the start's comparison, before the base is read.
		startOnly bool
		publish   schedule.Publish
		detail    string
	}{
		"the base's head now GitHub could not read":     {fromStart: teammates, fromBase: ownCommits, baseUnread: true},
		"the base's comparison GitHub could not answer": {fromStart: teammates, fromBase: Compared{}},
		"more than GitHub lists added to the base": {fromStart: teammates,
			fromBase: Compared{Told: true, Status: "ahead", Commits: ownCommits.Commits},
			publish:  schedule.PublishRefused, detail: schedule.PublishCommitsUnlisted},
		"the base moved, the run's own work on it": {fromStart: teammates, fromBase: ownCommits,
			publish: schedule.PublishFound},
		"the base moved and diverged, the run's own work on it": {fromStart: teammates,
			fromBase: Compared{Told: true, Status: "diverged", Listed: true, Commits: ownCommits.Commits},
			publish:  schedule.PublishFound},
		"another's work the base does not hold": {fromStart: teammates, fromBase: teammates,
			publish: schedule.PublishRefused, detail: schedule.PublishNotTheRuns},
		"not built on the run's start": {fromStart: Compared{Told: true, Status: "diverged", Listed: true,
			Commits: ownCommits.Commits}, fromBase: ownCommits, startOnly: true,
			publish: schedule.PublishRefused, detail: schedule.PublishNotTheRuns},
		"nothing the base does not hold": {fromStart: teammates, fromBase: Compared{Told: true, Status: "behind",
			Listed: true}, publish: schedule.PublishRefused, detail: schedule.PublishNotTheRuns},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, schedule.EndDestroy, 0)

			now := Start{Told: true, Commit: baseNow}
			if tc.baseUnread {
				now = Start{}
			}

			prs := &scriptedPulls{finds: []PullRequest{pushedAt(fakeHead, 42, true)},
				starts: []Start{{Told: true, Commit: fakeStart}, now}, strict: true,
				compareBy: map[string]Compared{fakeStart + "..." + fakeHead: tc.fromStart,
					baseNow + "..." + fakeHead: tc.fromBase}}
			h.rebuild(t, branchOf("billet/fix-flaky"), prs,
				&scriptedPublishes{head: PublishAnswer{Told: true, Head: fakeHead}})
			h.finish(t)

			run := h.only(t)
			if run.Publish != tc.publish || run.PublishDetail != tc.detail || run.StartCommit != fakeStart {
				t.Errorf("the run from %q published %q (%q), want %q (%q); GitHub was asked %q", run.StartCommit,
					run.Publish, run.PublishDetail, tc.publish, tc.detail, prs.comparisons())
			}

			// COULD-NOT-TELL HOLDS THE RUN IN ENDING, never a refusal.
			if tc.publish == "" && run.State != schedule.RunEnding {
				t.Errorf("a publish GitHub could not answer left the run %s, want ending", run.State)
			}

			// THE START FIRST, THEN THE BASE'S HEAD NOW, BOTH OF THE REF THE RUN'S WORKSPACE WAS MADE AT.
			want := fmt.Sprintf("%s %d %s", h.s.Repository, h.s.RepositoryID, baseRef)
			reads := 2
			if tc.startOnly {
				reads = 1
			}

			if refs := prs.startRefs(); len(refs) != reads || refs[0] != want || refs[reads-1] != want {
				t.Errorf("GitHub was asked the starts of %q, want %q %d times", refs, want, reads)
			}

			asked := prs.comparisons()

			switch {
			case len(asked) == 0 || asked[0] != fakeStart+"..."+fakeHead:
				t.Errorf("GitHub was asked to compare %q, want the start's first", asked)
			case tc.startOnly || tc.baseUnread:
				if len(asked) != 1 {
					t.Errorf("GitHub was asked to compare %q, want the start's alone", asked)
				}
			case len(asked) != 2 || asked[1] != baseNow+"..."+fakeHead:
				t.Errorf("GitHub was asked to compare %q, want the start's, then the base's now", asked)
			}
		})
	}
}

// A COMPARISON GITHUB COULD NOT ANSWER AFTER THE GUEST'S PUSH HOLDS THE RUN (#1425): the branch is
// pushed, and nothing is opened or refused until GitHub answers.
func TestAComparisonAfterAPushThatCannotBeToldHoldsItsRun(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	prs := &scriptedPulls{finds: []PullRequest{notPushed, pushedAt(fakeHead, 0, false)}, compare: &Compared{},
		open: Opened{Told: true, Number: 50, URL: "https://github.com/acme/test/pull/50"}}
	pubs := &scriptedPublishes{push: PublishAnswer{Told: true, Head: fakeHead}}
	h.rebuild(t, branchOf("billet/fix-flaky"), prs, pubs)
	h.finish(t)

	if _, pushes := pubs.asked(); len(pushes) == 0 {
		t.Fatal("the guest was asked no push")
	}

	if run := h.only(t); run.State != schedule.RunEnding || run.Publish != "" || len(prs.opens()) != 0 {
		t.Errorf("a comparison GitHub could not answer after a push left the run %s, published %q, %d opens; want "+
			"ending, nothing recorded or opened", run.State, run.Publish, len(prs.opens()))
	}
}
