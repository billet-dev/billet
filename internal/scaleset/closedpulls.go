package scaleset

import (
	"context"
	"errors"
	"fmt"
	"time"

	billetgithub "github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/server"
)

var _ server.PullRequestEvidence = (*Client)(nil)

// ClosedPullRequestsSince lists a repository's closed pull requests through the target's App
// client (#1733), in the server's terms: an installation refused them, an App without
// pull_requests: read among them, is server.ErrPullRequestsRefused, and a throttle
// server.ErrPullRequestsThrottled.
func (c *Client) ClosedPullRequestsSince(ctx context.Context, owner, repository string, since time.Time,
	pages int, proceed func() bool,
) (server.ClosedPullRequests, error) {
	reader, ok := c.policy.(billetgithub.PullRequestReader)
	if c.policy == nil || !ok {
		return server.ClosedPullRequests{}, fmt.Errorf("scaleset: %w: %w", server.ErrPullRequestsRefused,
			billetgithub.ErrRunEvidenceUnavailable)
	}

	listed, err := reader.ClosedPullRequestsSince(ctx, owner, repository, since, pages, proceed)
	if errors.Is(err, billetgithub.ErrPullRequestsUnreadable) || errors.Is(err, billetgithub.ErrRunEvidenceUnavailable) {
		return server.ClosedPullRequests{}, fmt.Errorf("scaleset: %w: %w", server.ErrPullRequestsRefused, err)
	}

	if err != nil {
		return server.ClosedPullRequests{}, installationError(err, server.ErrPullRequestsThrottled,
			server.ErrPullRequestsRefused)
	}

	return server.ClosedPullRequests{Numbers: listed.Numbers, AsOf: listed.AsOf, Whole: listed.Whole}, nil
}
