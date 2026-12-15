package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awsssm"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
)

// The leaves a target's workspaces and comments App keys live under in the identity store
// (#991): names of their own, never github-app-key's, so no target's runner key is
// either whatever the targets are called.
const (
	workspacesKeyParameter = "github-workspaces-app-key"
	commentsKeyParameter   = "github-comments-app-key"
)

// storedKeyFor is how long a second App's key read from the identity store is used before it
// is read again: a key removed from the store refuses within this, never at once, and a
// workspace's every proof and mint is not a request to the store.
const storedKeyFor = 5 * time.Minute

// secondKeyName is a second App's leaf for the target named target: the bare leaf for the
// default target, a suffixed one for the rest. BY THE TARGET'S OWN NAME, never its runner
// App's holder: a second App is the target's own, never shared through `app`.
func secondKeyName(base, target string) string {
	if target == "" || target == config.DefaultTargetName {
		return base
	}

	return base + "-" + target
}

// WorkspacesKeyPath is where target's workspaces App key lives in Parameter Store.
func WorkspacesKeyPath(ssm *config.IdentitySSMConfig, target string) string {
	return awsssm.PathFor(ssm.Prefix, secondKeyName(workspacesKeyParameter, target))
}

// CommentsKeyPath is where target's comments App key lives in Parameter Store.
func CommentsKeyPath(ssm *config.IdentitySSMConfig, target string) string {
	return awsssm.PathFor(ssm.Prefix, secondKeyName(commentsKeyParameter, target))
}

// keyParameters reads one parameter of the identity store by name.
type keyParameters interface {
	Get(ctx context.Context, name string) (awsssm.Parameter, error)
}

// identityParameters is the identity store cfg names.
func identityParameters(ssm *config.IdentitySSMConfig) keyParameters {
	return awsssm.New(ssm.Region, awscreds.Default())
}

// secondApp is which of a target's second Apps a key is: its noun, the create flag that
// writes it, and where it lives in a store.
type secondApp struct {
	noun, flag string
	path       func(*config.IdentitySSMConfig, string) string
}

var (
	workspacesSecond = secondApp{noun: "workspaces App", flag: "--workspaces", path: WorkspacesKeyPath}
	commentsSecond   = secondApp{noun: "comments App", flag: "--comments", path: CommentsKeyPath}
)

// resolveSecondKey reads target's key for which: a refusal under a broker (#2149), the
// store's parameter under aws-ssm, else the file at path through the validating reader.
// A parameter the store says is not there is fs.ErrNotExist, as a missing file is, so
// a caller tells an absent key from one it could not read alike; any other failure of the
// store is could-not-tell, never an absent key.
func resolveSecondKey(ctx context.Context, cfg *config.Config, params func(*config.IdentitySSMConfig) keyParameters,
	which secondApp, target, path string,
) (github.AppKey, error) {
	if cfg.Server != nil && cfg.Server.TokenBroker != nil {
		return nil, fmt.Errorf("target %s's %s key is not on a brokered deployment: a broker mints no %s token "+
			"yet (%s)", target, which.noun, which.noun, config.BrokerSecondAppsFollowUp)
	}

	if cfg.Server == nil || cfg.Server.IdentityBackendKind() != config.IdentitySSM {
		return github.ReadPrivateKeyFile(path)
	}

	ssm := cfg.Server.IdentitySSM()
	name := which.path(ssm, target)

	param, err := params(ssm).Get(ctx, name)

	switch {
	case errors.Is(err, awsssm.ErrNotFound):
		return nil, fmt.Errorf("this deployment keeps its keys in Parameter Store and there is nothing at %s for "+
			"target %s's %s; publish its key with `billet github-app store-key %s --target %s --from <file>`, "+
			"or generate a new key on the App's settings page: %w", name, target, which.noun, which.flag, target,
			fs.ErrNotExist)
	case err != nil:
		return nil, fmt.Errorf("read target %s's %s key at %s: %w", target, which.noun, name, err)
	}

	// PARSED HERE TOO, so the store refuses exactly what the file refuses.
	key := github.AppKey(param.Value)
	if err := key.Validate(); err != nil {
		return nil, fmt.Errorf("the value at %s is not a usable GitHub App private key: %w", name, err)
	}

	return key, nil
}

// secondKeyLocation is what a diagnostic calls the place target's key for which lives.
func secondKeyLocation(cfg *config.Config, which secondApp, target, path string) string {
	switch {
	case cfg.Server != nil && cfg.Server.TokenBroker != nil:
		return "none on a brokered deployment"
	case cfg.Server != nil && cfg.Server.IdentityBackendKind() == config.IdentitySSM:
		return "AWS Parameter Store " + which.path(cfg.Server.IdentitySSM(), target)
	}

	return path
}

// WorkspacesKeyLocation is where target's workspaces App key is read from, for a diagnostic.
func WorkspacesKeyLocation(cfg *config.Config, target config.GitHubTarget) string {
	path := ""
	if target.WorkspacesApp != nil {
		path = target.WorkspacesApp.PrivateKeyPath
	}

	return secondKeyLocation(cfg, workspacesSecond, target.Name, path)
}

// CommentsKeyLocation is where target's comments App key is read from, for a diagnostic.
func CommentsKeyLocation(cfg *config.Config, target string) string {
	path := ""
	if c, ok := cfg.CommentsAppOf(target); ok {
		path = c.PrivateKeyPath
	}

	return secondKeyLocation(cfg, commentsSecond, target, path)
}

// storedKeys keeps a second App's key read from the identity store for storedKeyFor, by
// the parameter's name; a failed read is never kept, and a file is never kept at all.
type storedKeys struct {
	params func(*config.IdentitySSMConfig) keyParameters
	now    func() time.Time

	mu   sync.Mutex
	kept map[string]storedKey
}

type storedKey struct {
	key  github.AppKey
	read time.Time
}

func newStoredKeys() *storedKeys {
	return &storedKeys{params: identityParameters, now: time.Now, kept: map[string]storedKey{}}
}

// resolve is resolveSecondKey, a store's answer kept for storedKeyFor.
//
// THE STORE IS ASKED OUTSIDE THE LOCK: a slow answer holds no other target's key.
func (s *storedKeys) resolve(ctx context.Context, cfg *config.Config, which secondApp, target, path string,
) (github.AppKey, error) {
	if cfg.Server == nil || cfg.Server.TokenBroker != nil || cfg.Server.IdentityBackendKind() != config.IdentitySSM {
		return resolveSecondKey(ctx, cfg, s.params, which, target, path)
	}

	name := which.path(cfg.Server.IdentitySSM(), target)

	s.mu.Lock()
	kept, ok := s.kept[name]
	s.mu.Unlock()

	if ok && s.now().Sub(kept.read) < storedKeyFor {
		return kept.key, nil
	}

	key, err := resolveSecondKey(ctx, cfg, s.params, which, target, path)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	s.kept[name] = storedKey{key: key, read: s.now()}
	s.mu.Unlock()

	return key, nil
}
