package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/tokenbroker"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// ErrNoWorkspacesApp is a repository whose target has no workspaces_app, that no
// target serves, or that two targets serve alike: nothing can prove its owner may
// write, so nothing is created or minted for it.
var ErrNoWorkspacesApp = errors.New("no one target's workspaces App serves this repository")

// ErrWorkspacesAppAmbiguous is a repository two targets serve: the controller cannot
// tell whose workspaces App to ask, which says nothing about the repository.
var ErrWorkspacesAppAmbiguous = errors.New("more than one target serves this repository")

// ResolveWorkspacesAppKey reads a target's workspaces App key (#512): from the identity
// store's parameter under aws-ssm (#991), else through the validating reader the runner
// App's file key goes through. Under a token broker there is none (#2149), which config
// refuses at load and this refuses again for a config that never went through it. An
// absent key is ErrAppKeyMissing wherever it is kept.
func ResolveWorkspacesAppKey(ctx context.Context, cfg *config.Config, target config.GitHubTarget,
) (github.AppKey, error) {
	w := target.WorkspacesApp
	if w == nil {
		return nil, fmt.Errorf("target %s has no workspaces_app", target.Name)
	}

	return resolveSecondKey(ctx, cfg, identityParameters, workspacesSecond, target.Name, w.PrivateKeyPath)
}

// WorkspacesTargetFor is the target whose workspaces App serves repository: a
// repository target naming it exactly, before an organisation target owning it, as
// GitHub's own scopes nest. A repository no target serves, whose target has no
// workspaces App, or that two equally specific targets serve, is ErrNoWorkspacesApp:
// which App proves it never depends on the order the config was written in.
func WorkspacesTargetFor(cfg *config.Config, repository string) (config.GitHubTarget, error) {
	owner, _, ok := config.SplitRepository(repository)
	if !ok {
		return config.GitHubTarget{}, fmt.Errorf("%q is not a repository as owner/name", repository)
	}

	var exact, byOwner []config.GitHubTarget

	for _, t := range cfg.GitHubTargets() {
		switch {
		case t.IsRepository() && strings.EqualFold(t.Repository, repository):
			exact = append(exact, t)
		case !t.IsRepository() && strings.EqualFold(t.Org, owner):
			byOwner = append(byOwner, t)
		}
	}

	matches := exact
	if len(matches) == 0 {
		matches = byOwner
	}

	switch {
	case len(matches) == 0:
		return config.GitHubTarget{}, fmt.Errorf("%w: no target serves %s", ErrNoWorkspacesApp, repository)
	case len(matches) > 1:
		return config.GitHubTarget{}, fmt.Errorf("%w: %w: targets %s and %s both serve %s", ErrNoWorkspacesApp,
			ErrWorkspacesAppAmbiguous, matches[0].Name, matches[1].Name, repository)
	case matches[0].WorkspacesApp == nil:
		return config.GitHubTarget{}, fmt.Errorf("%w: target %s serves %s and has no workspaces_app",
			ErrNoWorkspacesApp, matches[0].Name, repository)
	}

	return matches[0], nil
}

// WorkspaceAccess is the control plane's proof that a workspace's owner may write,
// and the mint of a workspace's repository token after it, through whichever
// target's workspaces App serves the repository (ADR-017, #512).
//
// THE KEY IS READ ON EVERY CALL, never at startup, so a missing key refuses
// workspaces and nothing else; the App built from it is kept per target while the
// key's bytes are the same, so its proof token is reused rather than minted again.
type WorkspaceAccess struct {
	cfg *config.Config
	// allowances is the record every answer to the App's requests is counted into: the process's one
	// (workspacesAllowances), whoever built this access (#2102).
	allowances *github.Allowances

	// keys reads each target's key, one from the identity store kept for storedKeyFor.
	keys *storedKeys

	mu   sync.Mutex
	apps map[string]keptApp
	// broker is the deployment's token broker client, made once it is first needed, under a broker
	// (ADR-025's amendment, #2149).
	broker *tokenbroker.Client
}

// keptApp is a target's App and the digest of the key it was built from, compared
// against the key read on every call. The App holds the key it signs with, as the
// runner App does for the process's life; it renders redacted, and a key removed from
// disk refuses the next call though the App is still cached.
type keptApp struct {
	keyDigest [sha256.Size]byte
	tokens    github.WorkspaceTokens
}

// The controller's proof is this; it fails the build if it stops being one.
var (
	_ workspacectl.WriteAccess   = (*WorkspaceAccess)(nil)
	_ workspacectl.GranteeAccess = (*WorkspaceAccess)(nil)
	_ workspacectl.RebuildAccess = (*WorkspaceAccess)(nil)
)

// NewWorkspaceAccess is the workspaces Apps cfg declares, read when asked.
func NewWorkspaceAccess(cfg *config.Config) *WorkspaceAccess {
	return &WorkspaceAccess{cfg: cfg, allowances: workspacesAllowances, keys: newStoredKeys(),
		apps: map[string]keptApp{}}
}

// ResolveRepository names a repository by GitHub's id, for a golden built for it.
func (a *WorkspaceAccess) ResolveRepository(ctx context.Context, repository string) (int64, error) {
	tokens, err := a.tokensFor(ctx, repository)
	if err != nil {
		return 0, err
	}

	ref, err := tokens.ResolveRepository(ctx, repository)
	if err != nil {
		return 0, err
	}

	return ref.ID, nil
}

// ReadGoldenFile reads the repository's golden declaration at ref through the workspaces
// App serving it, with a build token minted for the read and revoked after it (#518).
func (a *WorkspaceAccess) ReadGoldenFile(ctx context.Context, repository, ref string) (github.GoldenFile, error) {
	tokens, err := a.tokensFor(ctx, repository)
	if err != nil {
		return github.GoldenFile{}, err
	}

	return tokens.ReadGoldenFile(ctx, repository, ref, goldenspec.Path)
}

// ChangesSince reads what changed on a repository's default branch since base, by its id, on
// GitHub's tag etag, through the workspaces App serving it, with a build token minted for the
// read and revoked after it (#1588).
func (a *WorkspaceAccess) ChangesSince(ctx context.Context, repository string, repositoryID int64, base,
	etag string,
) (github.HeadChanges, error) {
	tokens, err := a.tokensFor(ctx, repository)
	if err != nil {
		return github.HeadChanges{}, err
	}

	return tokens.ChangesSince(ctx, repository, repositoryID, base, etag)
}

// ProveNewOwner resolves a new workspace's owner, organisation and repository to
// GitHub's ids and proves the owner may write to it.
func (a *WorkspaceAccess) ProveNewOwner(ctx context.Context, owner, organisation, repository string,
) (alloc.ProvedOwner, error) {
	// THE ORGANISATION IS THE REPOSITORY'S OWNER: CheckOwner held the logins to that,
	// and the id the resolution reads is what the workspace records.
	if repoOwner, _, _ := config.SplitRepository(repository); !strings.EqualFold(repoOwner, organisation) {
		return alloc.ProvedOwner{}, fmt.Errorf("%s is not in organisation %s", repository, organisation)
	}

	tokens, err := a.tokensFor(ctx, repository)
	if err != nil {
		return alloc.ProvedOwner{}, err
	}

	req, err := tokens.ResolveWorkspaceRequest(ctx, repository, owner)
	if err != nil {
		return alloc.ProvedOwner{}, err
	}

	if _, err := tokens.ProveWriteAccess(ctx, req); err != nil {
		return alloc.ProvedOwner{}, err
	}

	return alloc.ProvedOwner{User: req.UserID, Organisation: req.OrgID, Repository: req.RepositoryID}, nil
}

// ProveOwner proves, by the ids a workspace recorded, that its owner may still write.
func (a *WorkspaceAccess) ProveOwner(ctx context.Context, repository string, owner alloc.ProvedOwner) error {
	tokens, err := a.tokensFor(ctx, repository)
	if err != nil {
		return err
	}

	_, err = tokens.ProveWriteAccess(ctx, requestFor(repository, owner))

	return err
}

// ProveReader proves, by GitHub's ids, that a person a workspace is shared with may
// still read its repository (#1322).
func (a *WorkspaceAccess) ProveReader(ctx context.Context, repository string, who alloc.ProvedOwner) error {
	tokens, err := a.tokensFor(ctx, repository)
	if err != nil {
		return err
	}

	_, err = tokens.ProveReadAccess(ctx, requestFor(repository, who))

	return err
}

// ProveGranteeWriter proves, by GitHub's ids, that a person a workspace is shared with may
// still write its repository, every flag of their role agreeing (#1322).
func (a *WorkspaceAccess) ProveGranteeWriter(ctx context.Context, repository string, who alloc.ProvedOwner) error {
	tokens, err := a.tokensFor(ctx, repository)
	if err != nil {
		return err
	}

	_, err = tokens.ProveGranteeWrite(ctx, requestFor(repository, who))

	return err
}

// ResolveGrantee names a person a workspace's owner shares it with, by GitHub's id for
// the login, read through the App serving the repository. It proves nothing about their
// access.
func (a *WorkspaceAccess) ResolveGrantee(ctx context.Context, repository, login string) (int64, error) {
	tokens, err := a.tokensFor(ctx, repository)
	if err != nil {
		return 0, err
	}

	req, err := tokens.ResolveWorkspaceRequest(ctx, repository, login)
	if err != nil {
		return 0, err
	}

	return req.UserID, nil
}

// ResolveRef names a repository by GitHub's ids, read by its owner/name through the
// App serving it. It proves nothing about anyone's access.
func (a *WorkspaceAccess) ResolveRef(ctx context.Context, repository string) (github.RepositoryRef, error) {
	tokens, err := a.tokensFor(ctx, repository)
	if err != nil {
		return github.RepositoryRef{}, err
	}

	return tokens.ResolveRepository(ctx, repository)
}

// ProveAdmin proves the user by GitHub's id an admin of the repository ref names.
func (a *WorkspaceAccess) ProveAdmin(ctx context.Context, ref github.RepositoryRef, userID int64) error {
	tokens, err := a.tokensFor(ctx, ref.FullName)
	if err != nil {
		return err
	}

	_, err = tokens.ProveRepositoryAdmin(ctx, github.WorkspaceRequest{Repository: ref.FullName,
		RepositoryID: ref.ID, OrgID: ref.OwnerID, UserID: userID})

	return err
}

// BranchState reads what GitHub says of a branch of a repository by its id, through the
// workspaces App serving it (#1321).
func (a *WorkspaceAccess) BranchState(ctx context.Context, repository string, repositoryID int64, branch string,
) (github.BranchState, error) {
	tokens, err := a.tokensFor(ctx, repository)
	if err != nil {
		return github.BranchState{}, err
	}

	return tokens.BranchState(ctx, repository, repositoryID, branch)
}

// CommitOf reads which commit ref names in repository, the default branch's head where ref is
// empty, through the workspaces App serving it: a scheduled run's start (#1425).
func (a *WorkspaceAccess) CommitOf(ctx context.Context, repository string, repositoryID int64, ref string,
) (string, error) {
	tokens, err := a.tokensFor(ctx, repository)
	if err != nil {
		return "", err
	}

	return tokens.CommitOf(ctx, repository, repositoryID, ref)
}

// RunCommitsOf reads how head relates to from, both whole commits of repository, and the commits it
// adds, through the workspaces App serving it (#1425).
func (a *WorkspaceAccess) RunCommitsOf(ctx context.Context, repository string, repositoryID int64, from,
	head string,
) (github.RunCommits, error) {
	tokens, err := a.tokensFor(ctx, repository)
	if err != nil {
		return github.RunCommits{}, err
	}

	return tokens.RunCommitsOf(ctx, repository, repositoryID, from, head)
}

// OpenPullRequest opens a scheduled run's pull request (#1321) through the workspaces App
// serving its repository, its owner proved again by req's ids, with a token of its own that
// may only write pull requests and read its contents.
func (a *WorkspaceAccess) OpenPullRequest(ctx context.Context, req github.WorkspaceRequest,
	ask github.PullRequestAsk,
) (github.OpenedPullRequest, error) {
	tokens, err := a.tokensFor(ctx, ask.Repository)
	if err != nil {
		return github.OpenedPullRequest{}, err
	}

	return tokens.OpenPullRequest(ctx, req, ask)
}

// ProveWriter proves the user by GitHub's id may write to the repository ref names.
func (a *WorkspaceAccess) ProveWriter(ctx context.Context, ref github.RepositoryRef, userID int64) error {
	tokens, err := a.tokensFor(ctx, ref.FullName)
	if err != nil {
		return err
	}

	_, err = tokens.ProveWriteAccess(ctx, github.WorkspaceRequest{Repository: ref.FullName,
		RepositoryID: ref.ID, OrgID: ref.OwnerID, UserID: userID})

	return err
}

// Mint proves a workspace's owner may still write and mints its repository token,
// what a launch puts in the guest's metadata and every renewal replaces there
// before github.RepositoryTokenRenewal is left on the last.
func (a *WorkspaceAccess) Mint(ctx context.Context, ws workspace.Workspace) (github.RepositoryToken, error) {
	tokens, err := a.tokensFor(ctx, ws.Repository)
	if err != nil {
		return github.RepositoryToken{}, err
	}

	return tokens.Mint(ctx, requestFor(ws.Repository, alloc.ProvedOwner{User: ws.OwnerID,
		Organisation: ws.OrganisationID, Repository: ws.RepositoryID}))
}

// Revoke ends a workspace's repository token at GitHub, for a workspace destroyed
// or an owner a renewal no longer proves. The token authenticates its own
// revocation, so a target removed or a key lost since does not keep it alive.
func (a *WorkspaceAccess) Revoke(ctx context.Context, tok github.RepositoryToken) error {
	return github.RevokeRepositoryToken(ctx, GitHubAPIBase, tok)
}

// MintBuildToken mints a golden build's token (#518): read access to the repository's
// contents, through the workspaces App serving it, which the controller hands the build's
// guest and revokes before it is captured.
func (a *WorkspaceAccess) MintBuildToken(ctx context.Context, repository string) (github.RepositoryToken, error) {
	tokens, err := a.tokensFor(ctx, repository)
	if err != nil {
		return github.RepositoryToken{}, err
	}

	return tokens.MintBuildToken(ctx, repository)
}

func requestFor(repository string, owner alloc.ProvedOwner) github.WorkspaceRequest {
	return github.WorkspaceRequest{Repository: repository, RepositoryID: owner.Repository,
		OrgID: owner.Organisation, UserID: owner.User}
}

// tokensFor is the App serving repository, built again only when its key changed.
func (a *WorkspaceAccess) tokensFor(ctx context.Context, repository string) (github.WorkspaceTokens, error) {
	target, err := WorkspacesTargetFor(a.cfg, repository)
	if err != nil {
		return github.WorkspaceTokens{}, err
	}

	// A BROKER HOLDS THE KEY (ADR-025's amendment, #2149): the App's proofs read through its read token,
	// and its tokens are the broker's, for a purpose; the App is built once a target.
	if a.cfg.Server != nil && a.cfg.Server.TokenBroker != nil {
		return a.brokerTokensFor(target)
	}

	key, err := a.keys.resolve(ctx, a.cfg, workspacesSecond, target.Name, target.WorkspacesApp.PrivateKeyPath)
	if err != nil {
		return github.WorkspaceTokens{}, err
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	digest := sha256.Sum256(key)

	if kept, ok := a.apps[target.Name]; ok && kept.keyDigest == digest {
		return kept.tokens, nil
	}

	// EVERY ANSWER IS COUNTED INTO THE PROCESS'S ONE RECORD of the installation's allowance (#2102), which a
	// key's rotation, building the App again, keeps.
	tokens := github.NewWorkspaceTokensAt(GitHubAPIBase, GitHubTargetOf(target), target.WorkspacesApp.AppID,
		target.WorkspacesApp.InstallationID, key).CountedBy(a.allowances)
	a.apps[target.Name] = keptApp{keyDigest: digest, tokens: tokens}

	return tokens, nil
}

// brokerTokensFor is target's workspaces App through the deployment's token broker, built once.
func (a *WorkspaceAccess) brokerTokensFor(target config.GitHubTarget) (github.WorkspaceTokens, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if kept, ok := a.apps[target.Name]; ok {
		return kept.tokens, nil
	}

	if a.broker == nil {
		client, err := NewBrokerClient(a.cfg)
		if err != nil {
			return github.WorkspaceTokens{}, fmt.Errorf("the token broker's client: %w", err)
		}

		a.broker = client
	}

	tokens := github.NewWorkspaceTokensFromBroker(GitHubAPIBase, GitHubTargetOf(target), target.WorkspacesApp.AppID,
		target.WorkspacesApp.InstallationID, a.broker).CountedBy(a.allowances)
	a.apps[target.Name] = keptApp{tokens: tokens}

	return tokens, nil
}

// workspacesInstallation is the installation of the workspaces App serving repository, by the configuration
// alone, and false where none serves it.
func workspacesInstallation(cfg *config.Config, repository string) (int64, bool) {
	target, err := WorkspacesTargetFor(cfg, repository)
	if err != nil {
		return 0, false
	}

	return target.WorkspacesApp.InstallationID, true
}

// anyWorkspacesApp reports whether some target declares a workspaces App.
func anyWorkspacesApp(cfg *config.Config) bool {
	for _, t := range cfg.GitHubTargets() {
		if t.WorkspacesApp != nil {
			return true
		}
	}

	return false
}
