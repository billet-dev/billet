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

// ErrAppKeyMissing is a second App's key proved absent: its file not there, or the store's
// word that its parameter is not. Nothing else is: a key that could not be read is
// could-not-tell, never missing.
var ErrAppKeyMissing = errors.New("the App's key is not there")

// ErrAppKeyUnread is a second App's key the identity store could not be asked for, or did not
// answer whole: could-not-tell, neither missing nor there.
var ErrAppKeyUnread = errors.New("the App's key could not be read from the identity store")

// secureString is Parameter Store's type for a value encrypted at rest, the only one an App
// key is kept as.
const secureString = "SecureString"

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
// A file that is not there and a parameter the store says is not there are ErrAppKeyMissing,
// so a caller tells an absent key from one it could not read alike; any other failure of the
// store is could-not-tell, never an absent key, and a parameter that is not a SecureString is
// refused.
func resolveSecondKey(ctx context.Context, cfg *config.Config, params func(*config.IdentitySSMConfig) keyParameters,
	which secondApp, target, path string,
) (github.AppKey, error) {
	if cfg.Server != nil && cfg.Server.TokenBroker != nil {
		return nil, fmt.Errorf("target %s's %s key is not on a brokered deployment: the broker holds it, and "+
			"mints its tokens (ADR-025's amendment, %s)", target, which.noun, config.BrokerSecondAppsFollowUp)
	}

	if cfg.Server == nil || cfg.Server.IdentityBackendKind() != config.IdentitySSM {
		key, err := github.ReadPrivateKeyFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %w", ErrAppKeyMissing, err)
		}

		return key, err
	}

	ssm := cfg.Server.IdentitySSM()
	if ssm == nil {
		return nil, errors.New("server.identity.backend is aws-ssm and names no aws_ssm block to read keys from")
	}

	name := which.path(ssm, target)

	param, err := params(ssm).Get(ctx, name)

	switch {
	case errors.Is(err, awsssm.ErrNotFound):
		return nil, fmt.Errorf("%w: this deployment keeps its keys in Parameter Store and there is nothing at %s "+
			"for target %s's %s; publish its key with `billet github-app store-key %s --config <billet.yaml> "+
			"--target %s --from <file>`, or generate a new key on the App's settings page", ErrAppKeyMissing, name,
			target, which.noun, which.flag, target)
	case err != nil:
		// NOT WRAPPED: whatever the store's failure wraps, it is could-not-tell, never a missing key.
		cause := err.Error()

		return nil, fmt.Errorf("%w: target %s's %s key at %s: %s", ErrAppKeyUnread, target, which.noun, name, cause)
	case param.Name != name || param.Version <= 0 || (param.Type != secureString && param.Type != "String" &&
		param.Type != "StringList"):
		// AN ANSWER NOT WHOLE says nothing of the key: could-not-tell, never a defect of the config.
		return nil, fmt.Errorf("%w: target %s's %s key at %s: the store's answer was not whole", ErrAppKeyUnread,
			target, which.noun, name)
	case param.Type != secureString:
		return nil, fmt.Errorf("%s is a %s, not a SecureString: an App key is kept encrypted at rest, so it is "+
			"not used", name, param.Type)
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

	mu sync.Mutex
	// reading is each parameter's turn, a channel of one held across its read, so one parameter
	// is read once at a time while another target's is read beside it, and a caller waiting for
	// its turn stops waiting when its context ends.
	reading map[string]chan struct{}
	kept    map[string]storedKey
}

type storedKey struct {
	key github.AppKey
	// asked is when the read that answered it began, which its bound is counted from.
	asked time.Time
}

func newStoredKeys() *storedKeys {
	return &storedKeys{params: identityParameters, now: time.Now, reading: map[string]chan struct{}{},
		kept: map[string]storedKey{}}
}

// resolve is resolveSecondKey, a store's answer kept for storedKeyFor from when it was asked.
//
// ONE READ OF A PARAMETER AT A TIME: two reads in flight could land in either order, and an older
// answer kept after a newer one saw the key removed would use it for another bound.
func (s *storedKeys) resolve(ctx context.Context, cfg *config.Config, which secondApp, target, path string,
) (github.AppKey, error) {
	if cfg.Server == nil || cfg.Server.TokenBroker != nil || cfg.Server.IdentityBackendKind() != config.IdentitySSM ||
		cfg.Server.IdentitySSM() == nil {
		return resolveSecondKey(ctx, cfg, s.params, which, target, path)
	}

	name := which.path(cfg.Server.IdentitySSM(), target)

	s.mu.Lock()
	turn, ok := s.reading[name]
	if !ok {
		turn = make(chan struct{}, 1)
		s.reading[name] = turn
	}
	s.mu.Unlock()

	select {
	case turn <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("wait to read target %s's %s key: %w", target, which.noun, ctx.Err())
	}

	defer func() { <-turn }()

	s.mu.Lock()
	kept, ok := s.kept[name]
	s.mu.Unlock()

	if ok && s.now().Sub(kept.asked) < storedKeyFor {
		return kept.key, nil
	}

	asked := s.now()

	key, err := resolveSecondKey(ctx, cfg, s.params, which, target, path)

	s.mu.Lock()
	defer s.mu.Unlock()

	if err != nil {
		delete(s.kept, name)

		return nil, err
	}

	s.kept[name] = storedKey{key: key, asked: asked}

	return key, nil
}
