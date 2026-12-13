package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/server"
)

// BuildPullRequestComments is `server.pull_request_comments` assembled (#519): each target's
// comments App with its key read, and the edge's origin each job's page is linked on. Nil
// where comments are off. A target whose comments App's key cannot be read is logged and
// comments on nothing, and stops nothing else, since nothing but a comment reads it.
func BuildPullRequestComments(cfg *config.Config, log *slog.Logger) *server.PullRequestComments {
	if !cfg.CommentsEnabled() {
		return nil
	}

	out := &server.PullRequestComments{ByTarget: map[string]server.PullRequestCommenter{}}
	if cfg.Server.Edge != nil && cfg.Server.Edge.Secure() {
		out.Edge = cfg.Server.Edge.Origin()
	}

	for _, t := range cfg.GitHubTargets() {
		c, ok := cfg.CommentsAppOf(t.Name)
		if !ok {
			continue
		}

		key, err := ResolveCommentsAppKey(cfg, t.Name)
		if err != nil {
			log.Warn("target's comments App key could not be read, so its pull requests are not commented on",
				"target", t.Name, "error", err)

			continue
		}

		out.ByTarget[t.Name] = pullRequestCommenter{github.NewCommentsAppAt(GitHubAPIBase, GitHubTargetOf(t), c.AppID,
			c.InstallationID, key)}
	}

	return out
}

// pullRequestCommenter is a comments App as the control plane's loop asks it, its refusals in the
// loop's own words.
type pullRequestCommenter struct{ app github.CommentsApp }

func (p pullRequestCommenter) WriteComment(ctx context.Context, ask server.PullRequestCommentAsk) (int64, error) {
	id, err := p.app.WriteComment(ctx, github.CommentAsk{RepositoryID: ask.RepositoryID, Number: int(ask.Number),
		Body: ask.Body, Marker: ask.Marker, CommentID: ask.CommentID})
	if err != nil {
		return 0, commenterError(err)
	}

	return id, nil
}

// commenterError is a comments App's error in the loop's words, GitHub's kept beneath.
func commenterError(err error) error {
	switch {
	case errors.Is(err, github.ErrCommentRefused):
		return fmt.Errorf("%w: %w", server.ErrCommentRefused, err)
	case errors.Is(err, github.ErrNoSuchPullRequest), errors.Is(err, github.ErrNotCovered),
		errors.Is(err, github.ErrOutsideTarget), errors.Is(err, github.ErrScopeMismatch):
		return fmt.Errorf("%w: %w", server.ErrCommentNotReached, err)
	default:
		return err
	}
}
