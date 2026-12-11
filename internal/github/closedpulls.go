package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"
)

// A REPOSITORY'S CLOSED PULL REQUESTS (#1733), what retires the caches a pull request's merge
// ref published once it closes. Read with `pull_requests: read`, which a runner App holds only
// where its installation accepted it, newest update first, until an update older than the
// caller's bound; a pull request reopened since is open, and absent.
const (
	// closedPullsPerPage is a page's size: each pull request carries its head's and its base's
	// repositories whole, so a page of a hundred can pass a megabyte.
	closedPullsPerPage = 30
	// maxClosedPullsPage bounds one page's body.
	maxClosedPullsPage = 4 << 20
)

// ClosedPullRequests is what GitHub listed of a repository's pull requests closed since a time.
type ClosedPullRequests struct {
	// Numbers are the pull requests GitHub listed as closed, merged or not.
	Numbers []int64
	// AsOf is when GitHub was asked, before its first page: a pull request reopened after it
	// may be listed.
	AsOf time.Time
	// Whole says the list reached an update older than the bound; false is a list cut at
	// its pages, whose numbers are still closed, and which says nothing of the rest.
	Whole bool
}

// PullRequestReader lists a repository's closed pull requests (#1733).
type PullRequestReader interface {
	ClosedPullRequestsSince(ctx context.Context, owner, repository string, since time.Time, pages int,
		proceed func() bool) (ClosedPullRequests, error)
}

var _ PullRequestReader = (*runnerGroupPolicyClient)(nil)

// ErrPullRequestsUnreadable is GitHub refusing to list a repository's pull requests to this
// installation: an App without `pull_requests: read`, or a repository it does not reach.
var ErrPullRequestsUnreadable = errors.New("github: this installation may not read the repository's pull requests")

// ClosedPullRequestsSince lists the repository's pull requests closed and last updated at or
// after since, at most pages pages; each page is asked only while proceed says so, which a
// caller keeping off the installation's reserve answers.
func (c *runnerGroupPolicyClient) ClosedPullRequestsSince(ctx context.Context, owner, repository string,
	since time.Time, pages int, proceed func() bool,
) (ClosedPullRequests, error) {
	if !c.configured() {
		return ClosedPullRequests{}, ErrRunEvidenceUnavailable
	}

	endpoint, err := repositoryEndpoint(c.base, owner, repository)
	if err != nil {
		return ClosedPullRequests{}, err
	}

	token, err := c.installationToken(ctx)
	if err != nil {
		return ClosedPullRequests{}, err
	}

	out := ClosedPullRequests{AsOf: time.Now()}

	for page := 1; page <= pages; page++ {
		if proceed != nil && !proceed() {
			return out, nil
		}

		query := url.Values{"state": {"closed"}, "sort": {"updated"}, "direction": {"desc"},
			"per_page": {strconv.Itoa(closedPullsPerPage)}, "page": {strconv.Itoa(page)}}

		body, err := c.getLimited(ctx, token, endpoint+"/pulls?"+query.Encode(), "list closed pull requests",
			maxClosedPullsPage)
		if err != nil {
			if api, ok := errors.AsType[*APIError](err); ok &&
				(api.Status == 403 && !api.RateLimited || api.Status == 404) {
				return ClosedPullRequests{}, fmt.Errorf("%w: %w", ErrPullRequestsUnreadable, err)
			}

			return ClosedPullRequests{}, err
		}

		var listed []struct {
			Number    *int64     `json:"number"`
			State     *string    `json:"state"`
			UpdatedAt *time.Time `json:"updated_at"`
		}
		if err := json.Unmarshal(body, &listed); err != nil {
			return ClosedPullRequests{}, fmt.Errorf("github: decode list closed pull requests: %w", err)
		}

		for _, pr := range listed {
			// A PULL REQUEST GITHUB DOES NOT SAY IS CLOSED is none of these, whatever it was asked.
			if pr.Number == nil || *pr.Number <= 0 || pr.State == nil || *pr.State != "closed" ||
				pr.UpdatedAt == nil {
				return ClosedPullRequests{}, errors.New("github: a closed pull request was listed without its " +
					"number, its state or its update")
			}

			if pr.UpdatedAt.Before(since) {
				out.Whole = true

				return out, nil
			}

			out.Numbers = append(out.Numbers, *pr.Number)
		}

		if len(listed) < closedPullsPerPage {
			out.Whole = true

			return out, nil
		}
	}

	return out, nil
}
