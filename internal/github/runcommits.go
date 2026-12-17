package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/billet-dev/billet/internal/guestclone"
)

// RunCommits is what GitHub says of a scheduled run's branch against a commit it is judged from
// (#1425): how the two relate, and the commits the branch adds where they meet, each by the emails
// git recorded for its author and its committer and the accounts GitHub maps them to.
type RunCommits struct {
	// Status is GitHub's word for the branch against the start: ahead, identical, behind or
	// diverged.
	Status string
	// Commits are the commits the branch adds to the start, as GitHub listed them.
	Commits []RunCommit
	// Listed says Commits is every commit the branch adds: GitHub listed as many as it counted.
	Listed bool
}

// RunCommit is one commit a run's branch adds, by its object name, the emails its author and
// committer recorded (empty where git recorded none), and the GitHub accounts GitHub maps them to
// (zero for none): an email a person verified maps to their account (measured 2026-12-13 on
// billet-testbed/ws-proof-a), and a commit made on github.com is committed by web-flow's.
type RunCommit struct {
	SHA, AuthorEmail, CommitterEmail string
	AuthorID, CommitterID            int64
}

// maxRunCommits is how many commits a comparison is asked to list on its one page.
const maxRunCommits = 100

// CommitOf reads which commit ref names in repository (by its id, which must still name it), the
// default branch's head where ref is empty, through the workspaces App's installation with a token
// minted for that one repository that may only read it, revoked whatever GitHub answered: the
// commit a scheduled run starts from (#1425). Anything but a whole commit GitHub
// answered is an error, a 404 included, and nothing GitHub wrote is quoted.
func (w WorkspaceTokens) CommitOf(ctx context.Context, repository string, repositoryID int64, ref string,
) (string, error) {
	tok, done, err := w.readToken(ctx, repository, repositoryID)
	if err != nil {
		return "", err
	}

	defer done()

	return CommitOfWith(ctx, w.client, w.base, tok, ref)
}

// CommitOfWith is CommitOf with tok, a token that may read its one repository's contents.
func CommitOfWith(ctx context.Context, client *http.Client, base string, tok RepositoryToken, ref string,
) (string, error) {
	const operation = "read the commit the run starts from"

	if tok.RepositoryID <= 0 || strings.ContainsAny(ref, "\x00\n") || guestclone.CheckRef(ref) != nil {
		return "", fmt.Errorf("%w: a run's start is read of a repository by its id, at a ref", errNoAnswer)
	}

	if base == "" {
		base = apiBase
	}

	// HEAD NAMES THE DEFAULT BRANCH'S HEAD (measured 2026-12-07, ChangesSince), and GitHub's sha
	// media type answers the commit alone.
	path := "HEAD"
	if ref != "" {
		path = branchPath(ref)
	}

	status, header, body, err := exchangeBounded(ctx, client, defaultPolicyBounds.request, http.MethodGet,
		fmt.Sprintf("%s/repositories/%d/commits/%s", base, tok.RepositoryID, path), tok.Bearer(), nil,
		"application/vnd.github.sha", nil, maxPolicyResponse)
	if err != nil {
		return "", fmt.Errorf("github: %s: %w", operation, err)
	}

	// A WHOLE COMMIT IS ITS OBJECT NAME AND NOTHING ELSE (40 digits, or 64 in a SHA-256 repository),
	// which holds no credential; any other answer is scanned before any of it is read, and one that
	// is not JSON is taken to carry it.
	switch {
	case status == http.StatusOK && guestclone.IsCanonicalCommit(string(body)):
		return string(body), nil
	case len(body) > 0 && carries(body, tok.Bearer()):
		return "", fmt.Errorf("%w: github: %s: the answer carried the request's credential, so it is not read",
			errNoAnswer, operation)
	case status == http.StatusOK:
		return "", fmt.Errorf("%w: github: %s answered no whole commit", errNoAnswer, operation)
	}

	return "", unshown(operation, status, header, body)
}

// RunCommitsOf reads how head relates to from in repository (by its id, which must still name it),
// both whole commits, and the commits head adds to where the two meet, through the workspaces App's
// installation with a token minted for that one repository that may only read it, revoked
// whatever GitHub answered (#1425): a scheduled run's branch, by the very commit it was found at,
// against the commit its run started from or its base's head now. Never a name GitHub would
// resolve again, which could have moved since or name another ref. Anything but GitHub's whole
// comparison is an error, a 404 included, and nothing GitHub wrote is quoted.
func (w WorkspaceTokens) RunCommitsOf(ctx context.Context, repository string, repositoryID int64, from,
	head string,
) (RunCommits, error) {
	tok, done, err := w.readToken(ctx, repository, repositoryID)
	if err != nil {
		return RunCommits{}, err
	}

	defer done()

	return RunCommitsWith(ctx, w.client, w.base, tok, from, head)
}

// RunCommitsWith is RunCommitsOf with tok, a token that may read its one repository's contents.
func RunCommitsWith(ctx context.Context, client *http.Client, base string, tok RepositoryToken, from,
	head string,
) (RunCommits, error) {
	const operation = "compare the run's branch with the commit it is judged from"

	if tok.RepositoryID <= 0 || !guestclone.IsCanonicalCommit(from) || !guestclone.IsCanonicalCommit(head) {
		return RunCommits{}, fmt.Errorf("%w: a run's branch is compared as two whole commits", errNoAnswer)
	}

	if base == "" {
		base = apiBase
	}

	endpoint := fmt.Sprintf("%s/repositories/%d/compare/%s...%s?per_page=%d", base, tok.RepositoryID, from, head,
		maxRunCommits)

	status, header, body, err := exchangeBounded(ctx, client, defaultPolicyBounds.request, http.MethodGet, endpoint,
		tok.Bearer(), nil, "", nil, maxCompareResponse)
	if err != nil {
		return RunCommits{}, fmt.Errorf("github: %s: %w", operation, err)
	}

	switch {
	case len(body) > 0 && carries(body, tok.Bearer()):
		return RunCommits{}, fmt.Errorf("%w: github: %s: the answer carried the request's credential, so it is "+
			"not read", errNoAnswer, operation)
	case status != http.StatusOK:
		return RunCommits{}, unshown(operation, status, header, body)
	case repeatsAKey(body):
		return RunCommits{}, fmt.Errorf("%w: github: %s: the answer names a field twice, or is not one document",
			errNoAnswer, operation)
	}

	var doc struct {
		Status       *string `json:"status"`
		TotalCommits *int    `json:"total_commits"`
		Commits      []*struct {
			SHA       string      `json:"sha"`
			Author    *gitAccount `json:"author"`
			Committer *gitAccount `json:"committer"`
			Commit    *struct {
				Author    *gitPerson `json:"author"`
				Committer *gitPerson `json:"committer"`
			} `json:"commit"`
		} `json:"commits"`
	}

	if err := json.Unmarshal(body, &doc); err != nil || doc.Status == nil || doc.TotalCommits == nil ||
		*doc.TotalCommits < 0 || doc.Commits == nil || slices.Contains(doc.Commits, nil) {
		return RunCommits{}, fmt.Errorf("%w: github: %s: the answer is not a comparison", errNoAnswer, operation)
	}

	switch *doc.Status {
	case "ahead", "identical", "behind", "diverged":
	default:
		return RunCommits{}, fmt.Errorf("%w: github: %s: the comparison's status is not one billet knows", errNoAnswer,
			operation)
	}

	out := RunCommits{Status: *doc.Status, Listed: len(doc.Commits) == *doc.TotalCommits}

	for _, c := range doc.Commits {
		if !guestclone.IsCanonicalCommit(c.SHA) || c.Commit == nil {
			return RunCommits{}, fmt.Errorf("%w: github: %s: a commit is not one billet can read", errNoAnswer,
				operation)
		}

		out.Commits = append(out.Commits, RunCommit{SHA: c.SHA, AuthorEmail: emailOf(c.Commit.Author),
			CommitterEmail: emailOf(c.Commit.Committer), AuthorID: idOf(c.Author), CommitterID: idOf(c.Committer)})
	}

	return out, nil
}

// gitPerson is an author or a committer as git recorded it in a comparison's commit.
type gitPerson struct {
	Email *string `json:"email"`
}

// gitAccount is the GitHub account a comparison's commit's author or committer maps to, null for
// none.
type gitAccount struct {
	ID int64 `json:"id"`
}

// idOf is a's id, zero for none.
func idOf(a *gitAccount) int64 {
	if a == nil {
		return 0
	}

	return a.ID
}

// emailOf is the email p recorded, empty for none.
func emailOf(p *gitPerson) string {
	if p == nil || p.Email == nil {
		return ""
	}

	return *p.Email
}

// readToken resolves repository by its id, which must still name it, and mints a token for that
// one repository that may read its contents and pull requests, with the function that revokes it
// under a context of its own, within revokeBound.
func (w WorkspaceTokens) readToken(ctx context.Context, repository string, repositoryID int64,
) (RepositoryToken, func(), error) {
	if _, _, err := w.inScope(repository); err != nil {
		return RepositoryToken{}, nil, err
	}

	if repositoryID <= 0 {
		return RepositoryToken{}, nil, errors.New("github: a repository is read by its id")
	}

	if _, err := w.readRepository(ctx, fmt.Sprintf("%s/repositories/%d", w.base, repositoryID), repository); err != nil {
		return RepositoryToken{}, nil, err
	}

	tok, err := w.mintFor(ctx, repositoryID, repository, PurposeBranchRead)
	if err != nil {
		return RepositoryToken{}, nil, err
	}

	return tok, func() {
		revoke, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeBound)
		defer cancel()

		_ = w.Revoke(revoke, tok) //nolint:errcheck // an hour's token it could not revoke expires; logged by none.
	}, nil
}
