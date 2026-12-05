package schedulectl

import (
	"context"
	"time"

	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/workspace"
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
// guest cannot answer: past it, the publish is recorded unread and the run ends.
const publishFor = 10 * time.Minute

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

// undecided is a publish GitHub or the guest could not answer: asked again next pass.
var undecided = published{}

// publish publishes a finished run's branch (#1321), one bounded step a pass:
//
//   - a branch that is none, the schedule's base or the repository's default is refused;
//   - a branch GitHub holds with an open pull request is recorded as found, nothing opened;
//   - a branch GitHub holds with none is opened only where the checkout's branch is at the
//     very commit GitHub holds, never a stale branch of the same name, which is refused;
//   - a branch GitHub does not hold is pushed through the guest, as itself, never forced, and
//     opened only once GitHub says it holds the commit pushed;
//   - billet's open records the pull request as billet's only on GitHub's own 201; GitHub's 422
//     for an open one already there is read again and recorded as found.
//
// Anything GitHub or the guest could not answer is undecided, never a refusal.
func (c *Controller) publish(ctx context.Context, run schedule.Run, s schedule.Schedule, ws workspace.Workspace,
	branch string,
) published {
	if branch == "" {
		return refusedFor(schedule.PublishNoBranch)
	}

	pr := c.find(ctx, s, branch)

	switch {
	case pr.Pushed == schedule.Unknown:
		return undecided
	case branch == s.Ref, branch == pr.DefaultBranch:
		return refusedFor(schedule.PublishBaseBranch)
	case pr.Pushed == schedule.Pushed && pr.Open:
		return published{decided: true, publish: schedule.PublishFound, by: schedule.PRByFound,
			pushed: schedule.Pushed, number: pr.Number, url: pr.URL}
	case pr.Pushed == schedule.Pushed:
		a := c.publishes.Head(ctx, ws, branch)

		switch {
		case !a.Told:
			return undecided
		case a.Refused != "":
			return refusedFor(a.Refused)
		case a.Head != pr.Head:
			// A STALE BRANCH OF THE SAME NAME is never published over, nor its pull request
			// opened: its owner renames the schedule's branch, or deletes the stale one.
			return refusedFor(schedule.PublishBranchDiffers)
		}
	default:
		a := c.publishes.Push(ctx, ws, branch)

		switch {
		case !a.Told:
			return undecided
		case a.Refused != "":
			return refusedFor(a.Refused)
		}

		// OPENED ONLY ON GITHUB'S WORD THAT IT HOLDS THE COMMIT PUSHED.
		if again := c.find(ctx, s, branch); again.Pushed != schedule.Pushed || again.Head != a.Head {
			return undecided
		}
	}

	return c.open(ctx, run, s, branch)
}

// open opens the run's pull request, from branch into the schedule's ref, or the default
// branch where it is none.
func (c *Controller) open(ctx context.Context, run schedule.Run, s schedule.Schedule, branch string) published {
	openCtx, cancel := context.WithTimeout(ctx, githubBound)
	defer cancel()

	o := c.prs.Open(openCtx, OpenAsk{
		Repository: s.Repository, RepositoryID: s.RepositoryID, OwnerID: s.OwnerID, OrganisationID: s.OrganisationID,
		Head: branch, Base: s.Ref, Title: s.Name + ": " + branch, Body: pullRequestBody(run, s),
	})

	switch {
	case !o.Told:
		return undecided
	case o.Number > 0:
		return published{decided: true, publish: schedule.PublishOpened, by: schedule.PRByBillet,
			pushed: schedule.Pushed, number: o.Number, url: o.URL}
	case o.Refused != "":
		return refusedFor(o.Refused)
	case o.Exists:
		// OPENED ALREADY, by billet before a failover or by another: read again, and recorded
		// as found, never as billet's.
		if pr := c.find(ctx, s, branch); pr.Pushed == schedule.Pushed && pr.Open {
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
