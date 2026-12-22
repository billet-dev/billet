package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// A pull request billet asked GitHub to open, and GitHub refused for a reason billet acts on
// (#1321). Anything else GitHub refused is its own error, never quoted.
var (
	// ErrPullRequestExists is GitHub's 422 for a head that already has an open pull request
	// into the same base: a failover between billet's open and its record, or one another
	// opened, which a read of the branch tells apart.
	ErrPullRequestExists = errors.New("github: a pull request is already open for that branch")
	// ErrNoCommitsBetween is GitHub's 422 for a head with nothing its base lacks.
	ErrNoCommitsBetween = errors.New("github: the branch has no commits its base lacks")
	// ErrHeadIsBase is a pull request asked from the base itself, or from the repository's
	// default branch, which billet never opens.
	ErrHeadIsBase = errors.New("github: a pull request is never opened from its base or the default branch")
)

// PullRequestAsk is a pull request billet opens for a scheduled run (#1321): from Head, a
// branch of Repository (named by its id, which must still name it), into Base, or the
// repository's default branch where Base is empty or is no branch of it.
type PullRequestAsk struct {
	Repository   string
	RepositoryID int64
	Head, Base   string
	Title, Body  string
}

// OpenedPullRequest is the pull request GitHub opened.
type OpenedPullRequest struct {
	Number int
	URL    string
	// Base is the branch it was opened into.
	Base string
}

// pullRequestToken is what a pull request is opened with: one repository, pull_requests
// write and contents read, and nothing else. GitHub refuses an open with pull_requests write
// alone (422, measured on 2026-12-06 against a workspaces App on a private repository): the
// open reads the head and the base.
var pullRequestToken = map[string]string{"pull_requests": "write", "contents": "read"}

// OpenPullRequest opens ask's pull request for req's owner (#1321): it proves again, by
// their ids, that they may write the repository; reads the repository, refusing a head that is
// its default branch; mints a token for that one repository that may only write pull requests
// and read its contents; reads the base with it, refusing a head that is the base; opens it;
// and revokes the token. The owner never holds the token, and neither does their guest.
func (w WorkspaceTokens) OpenPullRequest(ctx context.Context, req WorkspaceRequest, ask PullRequestAsk,
) (OpenedPullRequest, error) {
	if ask.Repository != req.Repository || ask.RepositoryID != req.RepositoryID {
		return OpenedPullRequest{}, errors.New("github: a pull request is opened on the repository its owner was " +
			"proved for")
	}

	proof, err := w.ProveWriteAccess(ctx, req)
	if err != nil {
		return OpenedPullRequest{}, err
	}

	repo, err := w.readRepository(ctx, fmt.Sprintf("%s/repositories/%d", w.base, proof.RepositoryID), proof.Repository)
	if err != nil {
		return OpenedPullRequest{}, err
	}

	if repo.DefaultBranch == "" {
		return OpenedPullRequest{}, fmt.Errorf("%w: the repository's answer named no default branch", errNoAnswer)
	}

	if ask.Head == "" || ask.Head == repo.DefaultBranch || ask.Head == ask.Base {
		return OpenedPullRequest{}, ErrHeadIsBase
	}

	tok, err := w.mintFor(ctx, proof.RepositoryID, proof.Repository, PurposePullRequest)
	if err != nil {
		return OpenedPullRequest{}, err
	}

	// REVOKED WHATEVER THE OPEN ANSWERED, under a context of its own: a caller's that ended
	// must not leave the token alive for its hour.
	defer func() {
		revoke, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.request)
		defer cancel()

		_ = w.Revoke(revoke, tok) //nolint:errcheck // an hour's token it could not revoke expires; logged by none.
	}()

	// THE BASE, READ WITH THE TOKEN, which may read a branch: the installation's own may not.
	base := repo.DefaultBranch

	if ask.Base != "" && ask.Base != repo.DefaultBranch {
		isBranch, err := w.isBranch(ctx, tok, ask.Base)
		if err != nil {
			return OpenedPullRequest{}, err
		}

		if isBranch {
			base = ask.Base
		}
	}

	ask.Repository, ask.RepositoryID, ask.Base = proof.Repository, proof.RepositoryID, base

	return OpenPullRequestWith(ctx, w.client, w.base, tok, ask)
}

// isBranch says tok's repository holds branch: GitHub's 200 or 404, anything else an error.
func (w WorkspaceTokens) isBranch(ctx context.Context, tok RepositoryToken, branch string) (bool, error) {
	if strings.ContainsAny(branch, "\x00\n") {
		return false, nil
	}

	status, body, err := getWith(ctx, w.client, tok, fmt.Sprintf("%s/repositories/%d/branches/%s", w.base,
		tok.RepositoryID, branchPath(branch)), "read the base branch")
	if err != nil {
		return false, err
	}

	switch status {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, unshownRead("read the base branch", status, body)
	}
}

// branchPath is branch as a URL path, each of its segments escaped.
func branchPath(branch string) string {
	segments := strings.Split(branch, "/")
	for i := range segments {
		segments[i] = url.PathEscape(segments[i])
	}

	return strings.Join(segments, "/")
}

// maxPullRequestAnswer bounds what is read of GitHub's answer to an open.
const maxPullRequestAnswer = 1 << 20

// OpenPullRequestWith opens ask's pull request on GitHub's REST API at base (the real
// GitHub when empty) with tok, a token for ask's repository alone: the POST and the reading
// of its answer, which OpenPullRequest asks after its proof and its mint. A 201 is opened only
// when its answer names a pull request of that repository, from that head into that base, at
// the repository's own pull path; GitHub's 422 for an open pull request of the head, or for a
// head with nothing to merge, is ErrPullRequestExists or ErrNoCommitsBetween; anything else is
// GitHub's error, never quoting what GitHub wrote.
func OpenPullRequestWith(ctx context.Context, client *http.Client, base string, tok RepositoryToken,
	ask PullRequestAsk,
) (OpenedPullRequest, error) {
	if base == "" {
		base = apiBase
	}

	if ask.RepositoryID <= 0 || ask.Head == "" || ask.Base == "" || ask.Title == "" {
		return OpenedPullRequest{}, errors.New("github: a pull request is opened from a head into a base, titled, " +
			"on a repository by its id")
	}

	sent, err := json.Marshal(struct {
		Title               string `json:"title"`
		Head                string `json:"head"`
		Base                string `json:"base"`
		Body                string `json:"body"`
		MaintainerCanModify bool   `json:"maintainer_can_modify"`
	}{ask.Title, ask.Head, ask.Base, ask.Body, false})
	if err != nil {
		return OpenedPullRequest{}, err
	}

	status, header, body, err := exchange(ctx, client, defaultPolicyBounds.request, http.MethodPost,
		fmt.Sprintf("%s/repositories/%d/pulls", base, ask.RepositoryID), tok.Bearer(), sent)
	if err != nil {
		return OpenedPullRequest{}, fmt.Errorf("github: open a pull request: %w", err)
	}

	if len(body) > maxPullRequestAnswer {
		return OpenedPullRequest{}, fmt.Errorf("%w: the answer to a pull request's open is too large", errNoAnswer)
	}

	// AN ANSWER THAT CARRIES THE TOKEN IS NOT READ, whatever it says.
	if carries(body, tok.Bearer()) {
		return OpenedPullRequest{}, fmt.Errorf("%w: the answer to a pull request's open carried its credential",
			errNoAnswer)
	}

	switch status {
	case http.StatusCreated:
		return openedFrom(body, ask)
	case http.StatusUnprocessableEntity:
		return OpenedPullRequest{}, unprocessable(status, header, body)
	default:
		return OpenedPullRequest{}, fmt.Errorf("github: open a pull request: %w",
			unshownAPIError(status, header, body, "GitHub's answer to a pull request's open is not shown"))
	}
}

// openedFrom reads a 201's pull request, held to what was asked.
func openedFrom(body []byte, ask PullRequestAsk) (OpenedPullRequest, error) {
	var pr struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
		State   string `json:"state"`
		Head    struct {
			Ref  string `json:"ref"`
			Repo *struct {
				ID int64 `json:"id"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}

	if repeatsAKey(body) || json.Unmarshal(body, &pr) != nil {
		return OpenedPullRequest{}, fmt.Errorf("%w: the opened pull request's answer was not one billet can read",
			errNoAnswer)
	}

	want := "https://github.com/" + ask.Repository + "/pull/" + strconv.Itoa(pr.Number)

	switch {
	case pr.Number <= 0, pr.State != "open", !strings.EqualFold(pr.HTMLURL, want):
		return OpenedPullRequest{}, fmt.Errorf("%w: the opened pull request's answer named no open pull request "+
			"of the repository", errNoAnswer)
	case pr.Head.Ref != ask.Head, pr.Head.Repo == nil, pr.Head.Repo.ID != ask.RepositoryID, pr.Base.Ref != ask.Base:
		return OpenedPullRequest{}, fmt.Errorf("%w: the opened pull request's answer named another head or base",
			errNoAnswer)
	}

	return OpenedPullRequest{Number: pr.Number, URL: pr.HTMLURL, Base: pr.Base.Ref}, nil
}

// unprocessable is a 422 to an open, by the reason GitHub gave in its errors' messages, read
// and never quoted: an open pull request of the head, a head with nothing to merge, or
// GitHub's error.
func unprocessable(status int, header http.Header, body []byte) error {
	var answer struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}

	if json.Unmarshal(body, &answer) == nil {
		for _, e := range answer.Errors {
			switch {
			case strings.HasPrefix(e.Message, "A pull request already exists for"):
				return ErrPullRequestExists
			case strings.HasPrefix(e.Message, "No commits between"):
				return ErrNoCommitsBetween
			}
		}
	}

	return fmt.Errorf("github: open a pull request: %w",
		unshownAPIError(status, header, body, "GitHub's refusal of a pull request's open is not shown"))
}
