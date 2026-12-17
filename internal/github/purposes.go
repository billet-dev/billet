package github

import (
	"context"
	"maps"
	"time"
)

// TokenPurpose is what a one-repository token of a target's second App is for (ADR-025's
// amendment, #2149): a closed set, each carrying billet's own permissions, so a token broker's
// caller names a purpose and never a grant.
type TokenPurpose string

// The purposes, a closed set.
const (
	// PurposeWorkspace is a workspace's token (#512): what it pushes and opens its pull request with.
	PurposeWorkspace TokenPurpose = "workspace"
	// PurposeGoldenBuild is a golden build's token (#518): the repository's contents, read.
	PurposeGoldenBuild TokenPurpose = "golden-build"
	// PurposeBranchRead is what a scheduled run's branch and commits are read with (#1321).
	PurposeBranchRead TokenPurpose = "branch-read"
	// PurposePullRequest is what a scheduled run's pull request is opened with (#1321).
	PurposePullRequest TokenPurpose = "pull-request"
	// PurposeComment is what a pull request's comment is written with (ADR-061).
	PurposeComment TokenPurpose = "comment"
)

// The kinds of App a purpose belongs to, as a broker's registration names them.
const (
	KindWorkspaces = "workspaces"
	KindComments   = "comments"
)

// Permissions are the purpose's permissions, a copy, and false for a word billet does not know.
func (p TokenPurpose) Permissions() (map[string]string, bool) {
	var held map[string]string

	switch p {
	case PurposeWorkspace:
		held = mintedPermissions
	case PurposeGoldenBuild:
		held = buildPermissions
	case PurposeBranchRead:
		held = branchReadToken
	case PurposePullRequest:
		held = pullRequestToken
	case PurposeComment:
		held = commentToken
	default:
		return nil, false
	}

	return maps.Clone(held), true
}

// Kind is the App a purpose's token is minted by, empty for a word billet does not know.
func (p TokenPurpose) Kind() string {
	switch p {
	case PurposeWorkspace, PurposeGoldenBuild, PurposeBranchRead, PurposePullRequest:
		return KindWorkspaces
	case PurposeComment:
		return KindComments
	default:
		return ""
	}
}

// RepositoryNameByID is a repository's owner/name now, read by its id through the installation: a
// broker holds a request to its registration by it. A repository the installation does not reach
// is ErrNotCovered; GitHub not answering is could-not-tell (Undecided).
func (w WorkspaceTokens) RepositoryNameByID(ctx context.Context, id int64) (string, error) {
	repo, err := w.readRepositoryByID(ctx, id)
	if err != nil {
		return "", err
	}

	return repo.FullName, nil
}

// MintForPurpose mints repository's token, by its id, carrying purpose's permissions and nothing
// else, and holds GitHub's answer to them as every mint is: a token that is anything else is revoked
// and refused. The caller has proved whatever entitles it.
func (w WorkspaceTokens) MintForPurpose(ctx context.Context, repositoryID int64, repository string,
	purpose TokenPurpose,
) (RepositoryToken, error) {
	asked, ok := purpose.Permissions()
	if !ok {
		return RepositoryToken{}, errUnknownPurpose(purpose)
	}

	return w.mint(ctx, repositoryID, repository, asked)
}

// NewPurposeToken is a repository token a token broker minted for a purpose (ADR-025's amendment):
// its bearer, expiry and the permissions and repository its broker said it carries, each of which
// the caller has held to what it asked.
func NewPurposeToken(bearer string, expiresAt time.Time, permissions map[string]string, repositoryID int64,
	repository string,
) RepositoryToken {
	return RepositoryToken{token: NewToken(bearer, expiresAt, permissions), RepositoryID: repositoryID,
		Repository: repository}
}

// errUnknownPurpose is a purpose billet does not know.
func errUnknownPurpose(p TokenPurpose) error {
	return &unknownPurposeError{purpose: p}
}

type unknownPurposeError struct{ purpose TokenPurpose }

func (e *unknownPurposeError) Error() string {
	return "github: " + boundedText(string(e.purpose)) + " is not a purpose billet mints a token for"
}
