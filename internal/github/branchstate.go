package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/billet-dev/billet/internal/guestclone"
)

// BranchState is what GitHub says of a branch of a repository (#1321): whether the
// repository holds it and the commit it points at, and the newest pull request whose head it
// is in that same repository, PRNumber zero for none, and whether that one is open; and the
// repository's default branch, as its read says.
type BranchState struct {
	Pushed        bool
	Head          string
	PRNumber      int
	PRURL         string
	PROpen        bool
	DefaultBranch string
}

// branchReadToken is what a branch and its pull requests are read with: one repository, its
// contents and its pull requests read, and nothing else. The installation's own token holds
// metadata alone, which GitHub refuses a branch's read (403, "Resource not accessible by
// integration", measured on 2026-12-06 against a workspaces App).
var branchReadToken = map[string]string{"contents": "read", "pull_requests": "read"}

// BranchState reads, through the workspaces App's installation, whether repository (by its
// id, which must still name it) holds branch, and the newest pull request whose head is that
// branch of that repository, with a token minted for that one repository that may only read
// them, revoked whatever GitHub answered. Anything but GitHub's definite answer is an error: a
// 404 for the branch is definite only once the repository itself was read. Nothing GitHub
// wrote is quoted.
func (w WorkspaceTokens) BranchState(ctx context.Context, repository string, repositoryID int64, branch string,
) (BranchState, error) {
	if _, _, err := w.inScope(repository); err != nil {
		return BranchState{}, err
	}

	if repositoryID <= 0 || branch == "" || strings.ContainsAny(branch, "\x00\n") {
		return BranchState{}, fmt.Errorf("%w: a branch is read of a repository by its id", errNoAnswer)
	}

	// THE REPOSITORY BY ITS ID FIRST, which must still be the one named, and then a token GitHub
	// says reaches it: a 404 below is then the branch's, never a repository the App no longer
	// reaches (a branch that is not there read 404 with that token, measured on 2026-12-06).
	repo, err := w.readRepository(ctx, fmt.Sprintf("%s/repositories/%d", w.base, repositoryID), repository)
	if err != nil {
		return BranchState{}, err
	}

	tok, err := w.mintFor(ctx, repositoryID, repository, PurposeBranchRead)
	if err != nil {
		return BranchState{}, err
	}

	// REVOKED WHATEVER THE READ ANSWERED, under a context of its own, within revokeBound: the
	// schedule controller's pass waits for it.
	defer func() {
		revoke, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeBound)
		defer cancel()

		_ = w.Revoke(revoke, tok) //nolint:errcheck // an hour's token it could not revoke expires; logged by none.
	}()

	out, err := BranchStateWith(ctx, w.client, w.base, tok, branch)
	if err != nil {
		return BranchState{}, err
	}

	out.DefaultBranch = repo.DefaultBranch

	return out, nil
}

// BranchStateWith reads branch of tok's one repository, and the newest pull request whose head
// is that branch of that repository, with tok, a token that may read that repository's contents
// and pull requests: what BranchState reads with the token it mints, and what a harness whose
// token is minted otherwise reads with. It names no default branch. Anything but GitHub's
// definite answer is an error, and nothing GitHub wrote is quoted.
func BranchStateWith(ctx context.Context, client *http.Client, base string, tok RepositoryToken, branch string,
) (BranchState, error) {
	repository, repositoryID := tok.Repository, tok.RepositoryID

	owner, name, ok := strings.Cut(repository, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") || repositoryID <= 0 || branch == "" ||
		strings.ContainsAny(branch, "\x00\n") {
		return BranchState{}, fmt.Errorf("%w: a branch is read of a repository, owner/name, by its id", errNoAnswer)
	}

	if base == "" {
		base = apiBase
	}

	get := func(endpoint, operation string) (int, []byte, error) {
		return getWith(ctx, client, tok, endpoint, operation)
	}

	status, body, err := get(fmt.Sprintf("%s/repositories/%d/branches/%s", base, repositoryID, branchPath(branch)),
		"read the branch")
	if err != nil {
		return BranchState{}, err
	}

	var out BranchState

	switch status {
	case http.StatusOK:
		var got struct {
			Name   string `json:"name"`
			Commit struct {
				SHA string `json:"sha"`
			} `json:"commit"`
		}

		// THE COMMIT IT POINTS AT, an object name and nothing else, of the branch asked.
		if json.Unmarshal(body, &got) != nil || got.Name != branch || !guestclone.IsCanonicalCommit(got.Commit.SHA) {
			return BranchState{}, fmt.Errorf("%w: the branch's answer was not one billet can read", errNoAnswer)
		}

		out.Pushed, out.Head = true, got.Commit.SHA
	case http.StatusNotFound:
		return out, nil
	default:
		return BranchState{}, unshownRead("read the branch", status, body)
	}

	query := url.Values{"head": {owner + ":" + branch}, "state": {"all"}, "sort": {"created"},
		"direction": {"desc"}, "per_page": {"10"}}

	status, body, err = get(fmt.Sprintf("%s/repositories/%d/pulls?%s", base, repositoryID, query.Encode()),
		"read the branch's pull requests")
	if err != nil {
		return BranchState{}, err
	}

	if status != http.StatusOK {
		return BranchState{}, unshownRead("read the branch's pull requests", status, body)
	}

	var pulls []struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
		State   string `json:"state"`
		Head    struct {
			Ref  string `json:"ref"`
			Repo *struct {
				ID int64 `json:"id"`
			} `json:"repo"`
		} `json:"head"`
	}

	if err := json.Unmarshal(body, &pulls); err != nil {
		return BranchState{}, fmt.Errorf("%w: the pull requests' answer was not one billet can read", errNoAnswer)
	}

	// THE NEWEST OPEN ONE WHOSE HEAD IS THIS BRANCH OF THIS REPOSITORY, else the newest of
	// any state: by the repository's id, never a fork's of the same name, its link held to the
	// repository's own pull path. A newer closed one never hides an open one.
	prefix := "https://github.com/" + repository + "/pull/"
	found := false

	for _, p := range pulls {
		if p.Number <= 0 || p.Head.Ref != branch || p.Head.Repo == nil || p.Head.Repo.ID != repositoryID {
			continue
		}

		if !strings.EqualFold(p.HTMLURL, prefix+strconv.Itoa(p.Number)) {
			continue
		}

		open := p.State == "open"
		if !found || open && !out.PROpen {
			out.PRNumber, out.PRURL, out.PROpen = p.Number, p.HTMLURL, open
			found = true
		}

		if open {
			break
		}
	}

	return out, nil
}

// getWith is one GET of endpoint with tok: an answer that carries the token, or names a field
// twice, is not read.
func getWith(ctx context.Context, client *http.Client, tok RepositoryToken, endpoint, operation string,
) (int, []byte, error) {
	status, _, body, err := exchange(ctx, client, defaultPolicyBounds.request, http.MethodGet, endpoint, tok.Bearer(),
		nil)
	if err != nil {
		return 0, nil, fmt.Errorf("github: %s: %w", operation, err)
	}

	if len(body) > 0 && carries(body, tok.Bearer()) {
		return 0, nil, fmt.Errorf("%w: %s: the answer carried the request's credential, so it is not read",
			errNoAnswer, operation)
	}

	if status == http.StatusOK && repeatsAKey(body) {
		return 0, nil, fmt.Errorf("%w: %s: the answer names a field twice, or is not one document", errNoAnswer,
			operation)
	}

	return status, body, nil
}

// unshownRead is GitHub's refusal of a read with a minted token, by its status alone: an answer
// that came with a credential could quote one.
func unshownRead(operation string, status int, body []byte) error {
	return fmt.Errorf("github: %s: %w", operation,
		unshownAPIError(status, nil, body, "GitHub's answer to a read with a minted token is not shown"))
}
