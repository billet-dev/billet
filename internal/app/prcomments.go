package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/server"
)

// commentsKeyRead bounds each comments App key's read when the control plane opens.
const commentsKeyRead = 20 * time.Second

// BuildPullRequestComments is `server.pull_request_comments` assembled (#519): each target's
// comments App with its key read, and the edge's origin each job's page is linked on. Nil
// where comments are off. A target whose comments App's key cannot be read is logged and
// comments on nothing, and stops nothing else, since nothing but a comment reads it.
func BuildPullRequestComments(ctx context.Context, cfg *config.Config, log *slog.Logger) *server.PullRequestComments {
	if !cfg.CommentsEnabled() {
		return nil
	}

	out := &server.PullRequestComments{ByTarget: map[string]server.CommentsTarget{}}
	if cfg.Server.Edge != nil && cfg.Server.Edge.Secure() {
		out.Edge = cfg.Server.Edge.Origin()
	}

	for _, t := range cfg.GitHubTargets() {
		c, ok := cfg.CommentsAppOf(t.Name)
		if !ok {
			continue
		}

		// BOUNDED: an optional key read from a slow store delays the control plane's start no longer.
		readCtx, cancel := context.WithTimeout(ctx, commentsKeyRead)
		key, err := ResolveCommentsAppKey(readCtx, cfg, t.Name)
		cancel()

		if err != nil {
			log.Warn("target's comments App key could not be read, so its pull requests are not commented on",
				"target", t.Name, "error", err)

			continue
		}

		out.ByTarget[t.Name] = server.CommentsTarget{
			Commenter: pullRequestCommenter{github.NewCommentsAppAt(GitHubAPIBase, GitHubTargetOf(t), c.AppID,
				c.InstallationID, key)},
			Writer: alloc.CommentWriter{Path: t.Path(), AppID: c.AppID},
		}
	}

	return out
}

// pullRequestCommenter is a comments App as the control plane's loop asks it, its refusals in the
// loop's own words.
type pullRequestCommenter struct{ app github.CommentsApp }

func (p pullRequestCommenter) Open(ctx context.Context, repositoryID int64) (server.PullRequestCommentSession, error) {
	session, err := p.app.Open(ctx, repositoryID)
	if err != nil {
		return nil, commenterError(err)
	}

	return commentSession{session}, nil
}

func (p pullRequestCommenter) Settle(ctx context.Context) { p.app.Settle(ctx) }

// commentSession is a comments App's session, its refusals in the loop's own words.
type commentSession struct{ s *github.CommentSession }

func (c commentSession) Find(ctx context.Context, number int64, marker string) (server.FoundComment, bool, error) {
	found, ok, err := c.s.Find(ctx, number, marker)
	if err != nil {
		return server.FoundComment{}, false, commenterError(err)
	}

	return server.FoundComment{ID: found.ID, Body: found.Body}, ok, nil
}

func (c commentSession) Edit(ctx context.Context, id int64, body string) error {
	return commenterError(c.s.Edit(ctx, id, body))
}

func (c commentSession) Create(ctx context.Context, number int64, body string) (int64, error) {
	id, err := c.s.Create(ctx, number, body)

	return id, commenterError(err)
}

func (c commentSession) Close(ctx context.Context) { c.s.Close(ctx) }

// commenterError is a comments App's error in the loop's words, GitHub's kept beneath.
func commenterError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, github.ErrCommentRefused):
		return fmt.Errorf("%w: %w", server.ErrCommentRefused, err)
	case errors.Is(err, github.ErrNoSuchPullRequest), errors.Is(err, github.ErrNotCovered),
		errors.Is(err, github.ErrOutsideTarget), errors.Is(err, github.ErrScopeMismatch):
		return fmt.Errorf("%w: %w", server.ErrCommentNotReached, err)
	default:
		return err
	}
}
