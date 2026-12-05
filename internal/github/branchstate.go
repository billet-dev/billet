package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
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

// BranchState reads, through the workspaces App's installation, whether repository (by its
// id, which must still name it) holds branch, and the newest pull request whose head is that
// branch of that repository. Anything but GitHub's definite answer is an error: a 404 for
// the branch is definite only once the repository itself was read. Nothing GitHub wrote is
// quoted.
func (w WorkspaceTokens) BranchState(ctx context.Context, repository string, repositoryID int64, branch string,
) (BranchState, error) {
	owner, _, err := w.inScope(repository)
	if err != nil {
		return BranchState{}, err
	}

	if repositoryID <= 0 || branch == "" || strings.ContainsAny(branch, "\x00\n") {
		return BranchState{}, fmt.Errorf("%w: a branch is read of a repository by its id", errNoAnswer)
	}

	// THE REPOSITORY BY ITS ID FIRST, which must still be the one named: a 404 below is then
	// the branch's, never a repository the App no longer reaches.
	repo, err := w.readRepository(ctx, fmt.Sprintf("%s/repositories/%d", w.base, repositoryID), repository)
	if err != nil {
		return BranchState{}, err
	}

	status, body, err := w.get(ctx, fmt.Sprintf("%s/repositories/%d/branches/%s", w.base, repositoryID,
		branchPath(branch)), "read the branch")
	if err != nil {
		return BranchState{}, err
	}

	out := BranchState{DefaultBranch: repo.DefaultBranch}

	switch status {
	case http.StatusOK:
		var got struct {
			Name   string `json:"name"`
			Commit struct {
				SHA string `json:"sha"`
			} `json:"commit"`
		}

		// THE COMMIT IT POINTS AT, an object name and nothing else, of the branch asked.
		if json.Unmarshal(body, &got) != nil || got.Name != branch || !objectName(got.Commit.SHA) {
			return BranchState{}, fmt.Errorf("%w: the branch's answer was not one billet can read", errNoAnswer)
		}

		out.Pushed, out.Head = true, got.Commit.SHA
	case http.StatusNotFound:
		return out, nil
	default:
		return BranchState{}, notAnswered("read the branch", status, body)
	}

	query := url.Values{"head": {owner + ":" + branch}, "state": {"all"}, "sort": {"created"},
		"direction": {"desc"}, "per_page": {"10"}}

	status, body, err = w.get(ctx, fmt.Sprintf("%s/repositories/%d/pulls?%s", w.base, repositoryID, query.Encode()),
		"read the branch's pull requests")
	if err != nil {
		return BranchState{}, err
	}

	if status != http.StatusOK {
		return BranchState{}, notAnswered("read the branch's pull requests", status, body)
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

	// THE NEWEST WHOSE HEAD IS THIS BRANCH OF THIS REPOSITORY, by its id, never a fork's of
	// the same name, its link held to the repository's own pull path.
	prefix := "https://github.com/" + repository + "/pull/"

	for _, p := range pulls {
		if p.Number <= 0 || p.Head.Ref != branch || p.Head.Repo == nil || p.Head.Repo.ID != repositoryID {
			continue
		}

		if !strings.EqualFold(p.HTMLURL, prefix+strconv.Itoa(p.Number)) {
			continue
		}

		out.PRNumber, out.PRURL, out.PROpen = p.Number, p.HTMLURL, p.State == "open"

		break
	}

	return out, nil
}

// objectName says s is a git object name as GitHub writes one: 40 lowercase hex digits, or
// 64 for a repository of SHA-256 objects.
func objectName(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}

	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}
