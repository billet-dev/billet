package app

import (
	"context"
	"fmt"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
)

// ResolveCommentsAppKey reads a target's comments App key (#519) as ResolveWorkspacesAppKey reads a
// workspaces App's: the identity store's parameter under aws-ssm (#991), else the file through the
// validating reader, and none under a token broker (#2149). An absent key is ErrAppKeyMissing.
func ResolveCommentsAppKey(ctx context.Context, cfg *config.Config, target string) (github.AppKey, error) {
	c, ok := cfg.CommentsAppOf(target)
	if !ok {
		return nil, fmt.Errorf("target %s has no comments_app", target)
	}

	return resolveSecondKey(ctx, cfg, identityParameters, commentsSecond, target, c.PrivateKeyPath)
}
