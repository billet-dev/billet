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

// commentsKeysRead bounds the reads of every comments App key together when the control plane
// opens: however many targets hold one, a slow store delays the start by no more than this.
const commentsKeysRead = 20 * time.Second

// BuildPullRequestComments is `server.pull_request_comments` assembled (#519): each target's
// comments App with its key read, and the edge's origin each job's page is linked on. Nil
// where comments are off. A target whose comments App's key cannot be read is logged and
// comments on nothing, and stops nothing else, since nothing but a comment reads it.
func BuildPullRequestComments(ctx context.Context, cfg *config.Config, log *slog.Logger) *server.PullRequestComments {
	return buildPullRequestComments(ctx, cfg, log, identityParameters)
}

// buildPullRequestComments is BuildPullRequestComments reading a store's keys through params.
func buildPullRequestComments(ctx context.Context, cfg *config.Config, log *slog.Logger,
	params func(*config.IdentitySSMConfig) keyParameters,
) *server.PullRequestComments {
	if !cfg.CommentsEnabled() {
		return nil
	}

	// ONE DEADLINE FOR EVERY KEY, never one a target: a key read from a slow store delays the start by
	// commentsKeysRead at most, and a key not read by then comments on nothing.
	ctx, cancel := context.WithTimeout(ctx, commentsKeysRead)
	defer cancel()

	out := &server.PullRequestComments{ByTarget: map[string]server.CommentsTarget{}}
	if cfg.Server.Edge != nil && cfg.Server.Edge.Secure() {
		out.Edge = cfg.Server.Edge.Origin()
	}

	// A BROKER HOLDS THE KEYS (ADR-025's amendment, #2149): each comments App's tokens are the broker's.
	if cfg.Server.TokenBroker != nil {
		for _, t := range cfg.GitHubTargets() {
			if c, ok := cfg.CommentsAppOf(t.Name); ok {
				cred, err := TargetCredentialOf(ctx, cfg, t)
				if err != nil {
					log.Warn("the token broker's client could not be made, so this target comments on no pull "+
						"request", "target", t.Name, "error", err)

					continue
				}

				out.ByTarget[t.Name] = server.CommentsTarget{
					Commenter: pullRequestCommenter{github.NewCommentsAppFromBroker(GitHubAPIBase, GitHubTargetOf(t),
						c.AppID, c.InstallationID, cred.Broker)},
					Writer: alloc.CommentWriter{Path: t.Path(), AppID: c.AppID},
				}
			}
		}

		return out
	}

	for _, t := range cfg.GitHubTargets() {
		c, ok := cfg.CommentsAppOf(t.Name)
		if !ok {
			continue
		}

		key, err := resolveSecondKey(ctx, cfg, params, commentsSecond, t.Name, c.PrivateKeyPath)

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
