package app

import (
	"fmt"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
)

// ResolveCommentsAppKey reads a target's comments App key (#519) through the same validating reader the
// runner App's file key goes through, as ResolveWorkspacesAppKey does a workspaces App's. Under a token
// broker or the identity store there is none (#991), which config refuses at load and this refuses again
// for a config that never went through it.
func ResolveCommentsAppKey(cfg *config.Config, target string) (github.AppKey, error) {
	c, ok := cfg.CommentsAppOf(target)
	if !ok {
		return nil, fmt.Errorf("target %s has no comments_app", target)
	}

	if cfg.Server != nil && (cfg.Server.TokenBroker != nil || cfg.Server.IdentityBackendKind() == config.IdentitySSM) {
		return nil, fmt.Errorf("target %s's comments App key is kept only in a file under the file identity "+
			"backend so far (%s)", target, config.WorkspacesAppKeyFollowUp)
	}

	return github.ReadPrivateKeyFile(c.PrivateKeyPath)
}
