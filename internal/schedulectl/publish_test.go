package schedulectl

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/workspace"
)

// scriptedPulls answers Find in the order its script gives, the last answer repeated, and Open
// with open; it records each open asked.
type scriptedPulls struct {
	mu    sync.Mutex
	finds []PullRequest
	n     int
	open  Opened
	asked []OpenAsk
}

func (p *scriptedPulls) Find(context.Context, string, int64, string) PullRequest {
	p.mu.Lock()
	defer p.mu.Unlock()

	got := p.finds[min(p.n, len(p.finds)-1)]
	p.n++

	return got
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

// scriptedPublishes answers a head read and a push as it is given, counting each.
type scriptedPublishes struct {
	mu             sync.Mutex
	head, push     PublishAnswer
	heads, pushes  int
	headed, pushed []string
}

func (p *scriptedPublishes) Head(_ context.Context, _ workspace.Workspace, branch string) PublishAnswer {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.heads++
	p.headed = append(p.headed, branch)

	return p.head
}

func (p *scriptedPublishes) Push(_ context.Context, _ workspace.Workspace, branch string) PublishAnswer {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.pushes++
	p.pushed = append(p.pushed, branch)

	return p.push
}

func (p *scriptedPublishes) counts() (int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.heads, p.pushes
}

// branchOf answers every read of a checkout's branch with branch.
type branchOf string

func (b branchOf) Branch(context.Context, workspace.Workspace) (string, bool) { return string(b), true }

// unreadBranch answers no read of a checkout's branch.
type unreadBranch struct{}

func (unreadBranch) Branch(context.Context, workspace.Workspace) (string, bool) { return "", false }

// rebuild gives h a controller over the same ledger and requests, reading branches, pulls and
// publishes as given.
func (h *harness) rebuild(t *testing.T, b Branches, prs PullRequests, pubs Publishes) {
	t.Helper()

	c, err := New(Deps{Alloc: h.a, Proofs: h.req, Removals: h.req, Agents: h.agents, Branches: b,
		PullRequests: prs, Publishes: pubs, Homes: true, Settings: h.c.settings}, WithClock(h.clock.now))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	h.c = c
}

// finish carries h's one run from its slot to its agent's finish and the pass that ends it.
func (h *harness) finish(t *testing.T) {
	t.Helper()

	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	h.endRunning(t, slot, Agent{Read: true, State: "finished", Event: "Stop", At: slot.Add(20 * time.Minute)},
		21*time.Minute)
	h.pass(t)
}

const otherHead = "fedcba9876543210fedcba9876543210fedcba98"

// A FINISHED RUN'S BRANCH IS PUBLISHED BY BILLET, ONE CASE OF THE FLOW EACH (#1321): an open pull
// request is found and nothing opened; a branch GitHub holds at the checkout's commit is opened
// from; a stale branch of the same name is refused; a branch GitHub does not hold is pushed and
// opened once GitHub holds the commit; GitHub's 422 for one open already is read again and
// found; GitHub's refusals and the guest's are recorded by their closed reasons; a branch that
// is none, or the default, is refused before the guest is asked anything.
func TestAFinishedRunsBranchIsPublishedByBillet(t *testing.T) {
	t.Parallel()

	pushedAt := func(head string, number int, open bool) PullRequest {
		return PullRequest{Pushed: schedule.Pushed, Head: head, Number: number, Open: open, DefaultBranch: "main",
			URL: "https://github.com/acme/test/pull/" + map[int]string{41: "41", 42: "42", 60: "60"}[number]}
	}
	notPushed := PullRequest{Pushed: schedule.NotPushed, DefaultBranch: "main"}
	opened := Opened{Told: true, Number: 50, URL: "https://github.com/acme/test/pull/50"}

	for name, tc := range map[string]struct {
		branch        string
		finds         []PullRequest
		head, push    PublishAnswer
		open          Opened
		publish       schedule.Publish
		detail        string
		by            schedule.PRBy
		number        int
		heads, pushes int
		opens         int
	}{
		"an open pull request": {finds: []PullRequest{pushedAt(fakeHead, 42, true)},
			publish: schedule.PublishFound, by: schedule.PRByFound, number: 42},
		"pushed with none open, at the checkout's commit": {finds: []PullRequest{pushedAt(fakeHead, 41, false)},
			head: PublishAnswer{Told: true, Head: fakeHead}, open: opened,
			publish: schedule.PublishOpened, by: schedule.PRByBillet, number: 50, heads: 1, opens: 1},
		"pushed at another commit, a stale branch": {finds: []PullRequest{pushedAt(otherHead, 41, false)},
			head:    PublishAnswer{Told: true, Head: fakeHead},
			publish: schedule.PublishRefused, detail: schedule.PublishBranchDiffers, heads: 1},
		"not pushed, then pushed": {finds: []PullRequest{notPushed, pushedAt(fakeHead, 0, false)},
			push: PublishAnswer{Told: true, Head: fakeHead}, open: opened,
			publish: schedule.PublishOpened, by: schedule.PRByBillet, number: 50, pushes: 1, opens: 1},
		"opened already": {finds: []PullRequest{pushedAt(fakeHead, 41, false), pushedAt(fakeHead, 60, true)},
			head: PublishAnswer{Told: true, Head: fakeHead}, open: Opened{Told: true, Exists: true},
			publish: schedule.PublishFound, by: schedule.PRByFound, number: 60, heads: 1, opens: 1},
		"nothing to merge": {finds: []PullRequest{pushedAt(fakeHead, 41, false)},
			head: PublishAnswer{Told: true, Head: fakeHead}, open: Opened{Told: true, Refused: schedule.PublishNoCommits},
			publish: schedule.PublishRefused, detail: schedule.PublishNoCommits, heads: 1, opens: 1},
		"a push the remote rejected": {finds: []PullRequest{notPushed},
			push:    PublishAnswer{Told: true, Refused: schedule.PublishRejected},
			publish: schedule.PublishRefused, detail: schedule.PublishRejected, pushes: 1},
		"a node too old to publish": {finds: []PullRequest{notPushed},
			push:    PublishAnswer{Told: true, Refused: schedule.PublishNodeTooOld},
			publish: schedule.PublishRefused, detail: schedule.PublishNodeTooOld, pushes: 1},
		"the default branch": {branch: "main", finds: []PullRequest{notPushed},
			publish: schedule.PublishRefused, detail: schedule.PublishBaseBranch},
		"no branch": {branch: "-", finds: []PullRequest{notPushed},
			publish: schedule.PublishRefused, detail: schedule.PublishNoBranch},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, schedule.EndDestroy, 0)

			branch := tc.branch
			switch branch {
			case "":
				branch = "billet/fix-flaky"
			case "-":
				branch = ""
			}

			prs := &scriptedPulls{finds: tc.finds, open: tc.open}
			pubs := &scriptedPublishes{head: tc.head, push: tc.push}
			h.rebuild(t, branchOf(branch), prs, pubs)
			h.finish(t)

			run := h.only(t)
			if run.State != schedule.RunEnded || run.Outcome != schedule.OutcomeFinished || run.Publish != tc.publish ||
				run.PublishDetail != tc.detail || run.PRBy != tc.by || run.PRNumber != tc.number {
				t.Errorf("the run is %s/%s, published %q (%q) by %q with PR %d; want ended finished, %q (%q) by %q "+
					"with PR %d", run.State, run.Outcome, run.Publish, run.PublishDetail, run.PRBy, run.PRNumber,
					tc.publish, tc.detail, tc.by, tc.number)
			}

			heads, pushes := pubs.counts()
			if heads != tc.heads || pushes != tc.pushes || len(prs.opens()) != tc.opens {
				t.Errorf("the guest was asked %d heads and %d pushes, and GitHub %d opens; want %d, %d and %d", heads,
					pushes, len(prs.opens()), tc.heads, tc.pushes, tc.opens)
			}

			// THE OPEN NAMES THE RUN'S BRANCH INTO THE SCHEDULE'S REF, ITS OWNER BY THEIR IDS, AND SAYS
			// WHO BILLET OPENED IT FOR.
			for _, ask := range prs.opens() {
				if ask.Head != branch || ask.Base != h.s.Ref || ask.OwnerID != h.s.OwnerID ||
					ask.OrganisationID != h.s.OrganisationID || ask.RepositoryID != h.s.RepositoryID ||
					ask.Title != "nightly: "+branch ||
					!strings.Contains(ask.Body, "billet opened this pull request for octocat's schedule nightly, run "+
						run.ID+".") || strings.Contains(ask.Body, h.s.Prompt) {
					t.Errorf("billet asked GitHub to open %+v", ask)
				}
			}
		})
	}
}

// A PUBLISH GITHUB CANNOT ANSWER HOLDS ITS RUN IN ENDING, ITS WORKSPACE RUNNING FOR IT, UNTIL ITS
// BOUND: asked again each pass, then recorded unread and ended.
func TestAPublishThatCannotBeToldIsHeldThenUnread(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	prs := &scriptedPulls{finds: []PullRequest{{Pushed: schedule.Unknown}}}
	h.rebuild(t, branches{}, prs, &scriptedPublishes{})
	h.finish(t)

	run := h.only(t)
	if run.State != schedule.RunEnding || run.PublishSince.IsZero() || run.Publish != "" || run.Removal != "" {
		t.Fatalf("a run whose publish GitHub cannot answer is %+v, want held in ending with its publish begun", run)
	}

	began := run.PublishSince

	// STILL WITHIN ITS BOUND: asked again, and held.
	h.clock.set(began.Add(publishFor - time.Minute))
	h.pass(t)

	if run = h.only(t); run.State != schedule.RunEnding || !run.PublishSince.Equal(began) {
		t.Fatalf("within its bound the run is %+v, want held, its publish's start kept", run)
	}

	// PAST IT: unread, and ended, its removal asked by its policy.
	h.clock.set(began.Add(publishFor))
	h.pass(t)

	if run = h.only(t); run.State != schedule.RunEnded || run.Publish != schedule.PublishUnread ||
		run.Removal != schedule.RemovalRequested {
		t.Errorf("past its bound the run is %+v, want ended, its publish unread and its removal asked", run)
	}
}

// A BRANCH ITS GUEST COULD NOT NAME HOLDS THE RUN TOO: could-not-tell, never no branch.
func TestABranchThatCannotBeReadHoldsTheRun(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	pubs := &scriptedPublishes{}
	h.rebuild(t, unreadBranch{}, &scriptedPulls{finds: []PullRequest{{Pushed: schedule.NotPushed}}}, pubs)
	h.finish(t)

	if run := h.only(t); run.State != schedule.RunEnding || run.Publish != "" {
		t.Errorf("a run whose branch could not be read is %+v, want held in ending", run)
	}

	if heads, pushes := pubs.counts(); heads != 0 || pushes != 0 {
		t.Errorf("the guest was asked %d heads and %d pushes", heads, pushes)
	}
}

// ONLY A FINISHED RUN IS PUBLISHED: one its time limit ended records its branch as GitHub says,
// and billet pushes and opens nothing.
func TestOnlyAFinishedRunIsPublished(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	prs := &scriptedPulls{finds: []PullRequest{{Pushed: schedule.NotPushed}}, open: Opened{Told: true, Number: 50}}
	pubs := &scriptedPublishes{push: PublishAnswer{Told: true, Head: fakeHead}}
	h.rebuild(t, branches{}, prs, pubs)
	h.timedOut(t, time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))
	h.pass(t)

	run := h.only(t)
	if run.Outcome != schedule.OutcomeTimedOut || run.State != schedule.RunEnded || run.Publish != "" ||
		run.BranchPushed != schedule.NotPushed {
		t.Errorf("a timed-out run is %+v, want ended unpublished, its branch recorded not pushed", run)
	}

	if heads, pushes := pubs.counts(); heads != 0 || pushes != 0 || len(prs.opens()) != 0 {
		t.Errorf("a timed-out run asked %d heads, %d pushes and %d opens", heads, pushes, len(prs.opens()))
	}
}
