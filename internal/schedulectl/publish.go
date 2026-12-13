package schedulectl

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/workspace"
)

// Publishes read and push a running workspace's branch through its guest (#1321): how billet
// publishes a finished run's branch with no credential in its agent's hands.
type Publishes interface {
	// Head is the commit branch points at in ws's checkout, the guest's word.
	Head(ctx context.Context, ws workspace.Workspace, branch string) PublishAnswer
	// Push pushes branch from ws's checkout to its repository, as itself, never forced, and
	// answers the commit it pushed.
	Push(ctx context.Context, ws workspace.Workspace, branch string) PublishAnswer
}

// PublishAnswer is a guest's answer to a head read or a push: Told false is an answer nothing
// gave, could-not-tell; Refused a closed reason (schedule.Publish*), and Head the commit
// otherwise.
type PublishAnswer struct {
	Told    bool
	Head    string
	Refused string
}

// OpenAsk is a pull request billet opens for a run: its owner by GitHub's ids, proved again
// before the open.
type OpenAsk struct {
	Repository              string
	RepositoryID            int64
	OwnerID, OrganisationID int64
	Head, Base, Title, Body string
}

// Opened is GitHub's answer to billet's open: Told false is could-not-tell; Number the pull
// request opened; Exists an open one GitHub already holds for the head; Refused a closed
// reason (schedule.Publish*).
type Opened struct {
	Told    bool
	Number  int
	URL     string
	Exists  bool
	Refused string
}

// publishFor bounds how long after a publish began a run is held in ending while GitHub or its
// guest cannot answer: past it, the publish is recorded unread and the run ends. publishEvery is
// how often one run's publish is asked while it is held, so a guest that cannot push now never
// holds every other run's pass.
const (
	publishFor   = 10 * time.Minute
	publishEvery = 30 * time.Second
)

// publishAttempt bounds one attempt at a publish: its branch read, its reads of GitHub, a push
// (the guest's own bound and the plane's read of its answer) and the open, whatever any of them
// does with its own bound.
const publishAttempt = 4 * time.Minute

// published is what a publish came to, which ending records: decided false holds the run in
// ending, to be asked again next pass.
type published struct {
	decided bool
	publish schedule.Publish
	detail  string
	by      schedule.PRBy
	pushed  string
	number  int
	url     string
}

func refusedFor(why string) published {
	return published{decided: true, publish: schedule.PublishRefused, detail: why}
}

// refusedWith is refusedFor keeping whether GitHub says the branch is pushed, and never a pull
// request, which a refused branch's is not the run's.
func refusedWith(why string, pr PullRequest) published {
	p := refusedFor(why)
	p.pushed = pr.Pushed

	return p
}

// undecided is a publish GitHub or the guest could not answer: asked again next pass.
var undecided = published{}

// publish publishes a finished run's branch (#1321), one bounded step a pass:
//
//   - a branch that is none, the schedule's base or the repository's default is refused;
//   - a branch GitHub holds with an open pull request is recorded as found, nothing opened, only
//     where the checkout's branch is at the very commit GitHub holds; else it is a stale branch;
//   - a branch GitHub holds with none is opened only where the checkout's branch is at the
//     very commit GitHub holds, never a stale branch of the same name, which is refused;
//   - a branch GitHub does not hold is pushed through the guest, as itself, never forced, and
//     opened only once GitHub says it holds the commit pushed;
//   - billet's open records the pull request as billet's only on GitHub's own 201; GitHub's 422
//     for an open one already there is read again and recorded as found.
//
// Anything GitHub or the guest could not answer is undecided, never a refusal: a branch the
// guest names as none among it, since a detached checkout and a read that failed say the same.
func (c *Controller) publish(ctx context.Context, run schedule.Run, s schedule.Schedule, ws workspace.Workspace,
	branch string,
) published {
	if branch == "" {
		return undecided
	}

	pr := c.find(ctx, s, branch)

	switch {
	case pr.Pushed == schedule.Unknown:
		return undecided
	case branch == baseOf(s), branch == pr.DefaultBranch:
		return refusedWith(schedule.PublishBaseBranch, pr)
	case run.StartCommit == "":
		// NOTHING SAYS WHERE IT STARTED (#1425), so nothing proves its branch its own: never pushed.
		return refusedWith(schedule.PublishNotTheRuns, pr)
	case pr.Pushed == schedule.Pushed:
		a := c.publishes.Head(ctx, ws, branch)

		switch {
		case !a.Told:
			return undecided
		case a.Refused != "":
			return refusedWith(a.Refused, pr)
		case a.Head != pr.Head:
			// A STALE BRANCH OF THE SAME NAME, a pull request open for it or not, is never
			// published over, nor recorded as this run's: its runs use another branch, or its
			// owner deletes the stale one.
			return refusedWith(schedule.PublishBranchDiffers, pr)
		}

		// THE RUN'S OWN, ON GITHUB'S WORD (#1425), before its pull request is recorded or opened.
		switch why, told := c.runsOwn(ctx, run, s, ws, a.Head, pr.Open); {
		case !told:
			return undecided
		case why != "":
			return refusedWith(why, pr)
		case pr.Open:
			return published{decided: true, publish: schedule.PublishFound, by: schedule.PRByFound,
				pushed: schedule.Pushed, number: pr.Number, url: pr.URL}
		}

		return c.open(ctx, run, s, branch, a.Head)
	default:
		a := c.publishes.Push(ctx, ws, branch)

		switch {
		case !a.Told:
			return undecided
		case a.Refused != "":
			return refusedWith(a.Refused, pr)
		}

		// OPENED ONLY ON GITHUB'S WORD THAT IT HOLDS THE COMMIT PUSHED, and that it is the run's own
		// (#1425): a branch the guest pushed of commits the run did not make stays pushed, never
		// opened.
		again := c.find(ctx, s, branch)
		if again.Pushed != schedule.Pushed || again.Head != a.Head {
			return undecided
		}

		switch why, told := c.runsOwn(ctx, run, s, ws, a.Head, false); {
		case !told:
			return undecided
		case why != "":
			return refusedWith(why, again)
		}

		return c.open(ctx, run, s, branch, a.Head)
	}
}

// runsOwn says why GitHub does not prove head, the very commit the run's branch was found at, the
// run's own (#1425), empty where it does: built on the commit the run started from, which it adds
// to, and every commit it adds that its base does not hold now (its base's head now, read at the
// ref the run's workspace was made at, compared with it, so the base's own commits since the start,
// cloned or merged in, are never judged) listed, each made under the identity the run's guest
// commits as (its owner's noreply address, #1521) or by its owner's GitHub account, as GitHub maps
// the email git recorded. A pull request found open must hold commits its owner authored; one
// billet opens may hold commits its owner only committed (a rebase's or a cherry-pick's), which
// make a head of their own that no existing pull request is at. told is false where GitHub could
// not answer.
func (c *Controller) runsOwn(ctx context.Context, run schedule.Run, s schedule.Schedule, ws workspace.Workspace,
	head string, found bool,
) (string, bool) {
	if s.OwnerID <= 0 {
		return schedule.PublishNotTheRuns, true
	}

	compareCtx, cancel := context.WithTimeout(ctx, 3*githubBound)
	defer cancel()

	built := c.prs.Compare(compareCtx, s.Repository, s.RepositoryID, run.StartCommit, head)

	switch {
	case !built.Told:
		return "", false
	case built.Status != "ahead":
		return schedule.PublishNotTheRuns, true
	}

	now := c.prs.StartOf(compareCtx, s.Repository, s.RepositoryID, ws.Ref)
	if !now.Told {
		return "", false
	}

	added := built
	if now.Commit != run.StartCommit {
		added = c.prs.Compare(compareCtx, s.Repository, s.RepositoryID, now.Commit, head)
	}

	// NOTHING THE BASE DOES NOT HOLD is nothing of the run's: GitHub lists no commit for a head the
	// base holds (behind or identical, measured 2026-12-13).
	switch {
	case !added.Told:
		return "", false
	case len(added.Commits) == 0:
		return schedule.PublishNotTheRuns, true
	case !added.Listed:
		return schedule.PublishCommitsUnlisted, true
	}

	identity := strconv.FormatInt(s.OwnerID, 10) + "+" + s.Owner + "@users.noreply.github.com"

	for _, by := range added.Commits {
		authored := strings.EqualFold(by.AuthorEmail, identity) || by.AuthorID == s.OwnerID
		committed := strings.EqualFold(by.CommitterEmail, identity) || by.CommitterID == s.OwnerID

		if !authored && (found || !committed) {
			return schedule.PublishNotTheRuns, true
		}
	}

	return "", true
}

// baseOf is the branch the schedule's ref names, by its short name, which is how a checkout's
// branch and GitHub's default are named.
func baseOf(s schedule.Schedule) string { return strings.TrimPrefix(s.Ref, "refs/heads/") }

// open opens the run's pull request, from branch at head into the schedule's ref, or the
// default branch where it is none.
func (c *Controller) open(ctx context.Context, run schedule.Run, s schedule.Schedule, branch, head string,
) published {
	openCtx, cancel := context.WithTimeout(ctx, githubBound)
	defer cancel()

	o := c.prs.Open(openCtx, OpenAsk{
		Repository: s.Repository, RepositoryID: s.RepositoryID, OwnerID: s.OwnerID, OrganisationID: s.OrganisationID,
		Head: branch, Base: baseOf(s), Title: s.Name + ": " + branch, Body: pullRequestBody(run, s),
	})

	switch {
	case !o.Told:
		return undecided
	case o.Number > 0:
		return published{decided: true, publish: schedule.PublishOpened, by: schedule.PRByBillet,
			pushed: schedule.Pushed, number: o.Number, url: o.URL}
	case o.Refused != "":
		p := refusedFor(o.Refused)
		p.pushed = schedule.Pushed

		return p
	case o.Exists:
		// OPENED ALREADY, by billet before a failover or by another: read again, and recorded
		// as found, never as billet's, only at the checkout's very commit.
		if pr := c.find(ctx, s, branch); pr.Pushed == schedule.Pushed && pr.Open && pr.Head == head {
			return published{decided: true, publish: schedule.PublishFound, by: schedule.PRByFound,
				pushed: schedule.Pushed, number: pr.Number, url: pr.URL}
		}
	}

	return undecided
}

// find reads what GitHub says of branch, bounded.
func (c *Controller) find(ctx context.Context, s schedule.Schedule, branch string) PullRequest {
	findCtx, cancel := context.WithTimeout(ctx, githubBound)
	defer cancel()

	return c.prs.Find(findCtx, s.Repository, s.RepositoryID, branch)
}

// pullRequestBody is what billet's pull request says of itself: who and what it was opened
// for, never the prompt, which is its owner's alone.
func pullRequestBody(run schedule.Run, s schedule.Schedule) string {
	body := "billet opened this pull request for " + s.Owner + "'s schedule " + s.Name + ", run " + run.ID + "."
	if !run.StartedAt.IsZero() {
		body += "\n\nThe run started at " + run.StartedAt.UTC().Format(time.RFC3339) + "."
	}

	return body
}
