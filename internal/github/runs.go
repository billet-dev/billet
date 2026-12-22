package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// RunEvidence reads what GitHub's REST API records about a workflow run and a
// repository, which is what a cache authority proves a job's branch from.
//
// THE RUN IS THE EVIDENCE, NOT THE SCALE-SET MESSAGE'S WORKFLOW REF. A job
// inside a reusable workflow can carry the called workflow's ref, so a push to
// a feature branch calling `owner/repo/.github/workflows/x.yml@main` would read
// as a default-branch push while running the feature branch's code. The run's
// head branch and event are the run's own.
//
// Needs the App's `actions: read` permission, which only a deployment that
// publishes caches from a default branch asks for.
type RunEvidence interface {
	WorkflowRun(ctx context.Context, owner, repository string, runID int64) (WorkflowRun, error)
	DefaultBranch(ctx context.Context, owner, repository string) (string, error)
}

// WorkflowRun is the part of GitHub's workflow-run record a cache authority
// reads. Every field is required; a response missing one is refused rather
// than read as empty.
type WorkflowRun struct {
	ID    int64
	Event string
	// HeadBranch is the branch the run is for, without refs/heads/.
	HeadBranch string
	// HeadRepository is the full name of the repository the head commit lives
	// in, which differs from the run's repository for a fork's pull request.
	HeadRepository string
	// Repository is the full name of the repository the run belongs to.
	Repository string
	// PullRequests are the same-repository pull requests GitHub associated
	// with the run, each with its base branch. GitHub leaves this empty for a
	// fork's pull request.
	PullRequests []RunPullRequest
	// Path is the run's top-level workflow file, `.github/workflows/x.yml`.
	Path string
	// HeadSHA is the commit the run is for.
	HeadSHA string
	// ReferencedWorkflows are the reusable workflows the run called, each as
	// `owner/repo/.github/workflows/x.yml@ref` with the commit it resolved to.
	ReferencedWorkflows []ReferencedWorkflow
}

// ReferencedWorkflow is one reusable workflow a run called.
type ReferencedWorkflow struct {
	Path string
	SHA  string
}

// RunPullRequest is one pull request associated with a workflow run.
type RunPullRequest struct {
	Number int64
	Base   string
}

// ErrRunEvidenceUnavailable says the client was built without the credentials
// to read run evidence at all.
var ErrRunEvidenceUnavailable = errors.New("github: run evidence is not configured")

// WorkflowRun reads one run of a repository the App is installed on.
func (c *runnerGroupPolicyClient) WorkflowRun(
	ctx context.Context, owner, repository string, runID int64,
) (WorkflowRun, error) {
	if !c.configured() {
		return WorkflowRun{}, ErrRunEvidenceUnavailable
	}
	if runID <= 0 {
		return WorkflowRun{}, fmt.Errorf("github: a workflow run needs a positive id, not %d", runID)
	}
	endpoint, err := repositoryEndpoint(c.base, owner, repository)
	if err != nil {
		return WorkflowRun{}, err
	}

	var body struct {
		ID             *int64  `json:"id"`
		Event          *string `json:"event"`
		HeadBranch     *string `json:"head_branch"`
		HeadRepository *struct {
			FullName *string `json:"full_name"`
		} `json:"head_repository"`
		Repository *struct {
			FullName *string `json:"full_name"`
		} `json:"repository"`
		PullRequests *[]struct {
			Number *int64 `json:"number"`
			Base   *struct {
				Ref *string `json:"ref"`
			} `json:"base"`
		} `json:"pull_requests"`
		Path                *string `json:"path"`
		HeadSHA             *string `json:"head_sha"`
		ReferencedWorkflows []struct {
			Path *string `json:"path"`
			SHA  *string `json:"sha"`
		} `json:"referenced_workflows"`
	}
	if err := c.getJSON(ctx, endpoint+"/actions/runs/"+strconv.FormatInt(runID, 10),
		"read workflow run", &body); err != nil {
		return WorkflowRun{}, err
	}

	if body.ID == nil || body.Event == nil || body.HeadBranch == nil ||
		body.HeadRepository == nil || body.HeadRepository.FullName == nil ||
		body.Repository == nil || body.Repository.FullName == nil || body.PullRequests == nil ||
		*body.HeadRepository.FullName == "" || *body.Repository.FullName == "" ||
		body.Path == nil || body.HeadSHA == nil {
		return WorkflowRun{}, errors.New("github: the workflow run response was incomplete")
	}
	if *body.ID != runID {
		return WorkflowRun{}, fmt.Errorf("github: asked for workflow run %d and was answered with %d",
			runID, *body.ID)
	}

	run := WorkflowRun{
		ID: *body.ID, Event: *body.Event, HeadBranch: *body.HeadBranch,
		HeadRepository: *body.HeadRepository.FullName, Repository: *body.Repository.FullName,
		Path: *body.Path, HeadSHA: *body.HeadSHA,
	}
	for _, called := range body.ReferencedWorkflows {
		if called.Path == nil || called.SHA == nil {
			return WorkflowRun{}, errors.New("github: the workflow run named an incomplete reusable workflow")
		}
		run.ReferencedWorkflows = append(run.ReferencedWorkflows,
			ReferencedWorkflow{Path: *called.Path, SHA: *called.SHA})
	}
	for _, pr := range *body.PullRequests {
		if pr.Number == nil || *pr.Number <= 0 || pr.Base == nil || pr.Base.Ref == nil {
			return WorkflowRun{}, errors.New("github: the workflow run named an incomplete pull request")
		}
		run.PullRequests = append(run.PullRequests, RunPullRequest{Number: *pr.Number, Base: *pr.Base.Ref})
	}

	return run, nil
}

// RunIdentities reads which repository a run belongs to, by GitHub's ids (#519).
type RunIdentities interface {
	RunIdentity(ctx context.Context, owner, repository string, runID int64) (RunIdentity, error)
}

// RunIdentity is the part of GitHub's record of a run that says whose it is: the run,
// the repository's full name, and GitHub's ids for the repository and its owner,
// which never change and are never given to another. Measured on 2026-12-12 on the
// test organization: the run's record carries both ids, a job's carries neither, and
// a run asked under another repository's name answers 404.
type RunIdentity struct {
	ID           int64
	Repository   string
	RepositoryID int64
	OwnerID      int64
	// PullRequests is the pull requests the same record lists the run as belonging to, each by
	// its number and its base repository's id (#519), and PullRequestsRead whether that list was
	// read at all. A list absent, malformed, naming one without a positive number and base
	// repository id, or longer than maxRunPullRequests is NOT READ, never "none": it leaves the
	// run's ids proved and says nothing of its pull requests. Read, an empty list is none.
	PullRequests     []RunPullRequestRef
	PullRequestsRead bool
}

// RunPullRequestRef is a pull request a run's record lists, by GitHub's number and its base
// repository's id.
type RunPullRequestRef struct {
	Number           int64
	BaseRepositoryID int64
}

// maxRunPullRequests is the most pull requests a run's list is read for; a longer list is not
// read.
const maxRunPullRequests = 64

// runPullRequestsOf reads a run's record's pull_requests, and says whether it read them.
func runPullRequestsOf(raw json.RawMessage) ([]RunPullRequestRef, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, false
	}

	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil || list == nil || len(list) > maxRunPullRequests {
		return nil, false
	}

	out := make([]RunPullRequestRef, 0, len(list))
	for _, entry := range list {
		// EACH FIELD BY ITS EXACT NAME, the object holding no other spelling of it: encoding/json matches a
		// field without case and keeps the last, so {"number":7,"Number":8} would read as either.
		pr, ok := exactObject(entry, "number", "base")
		if !ok {
			return nil, false
		}
		base, ok := exactObject(pr["base"], "repo")
		if !ok {
			return nil, false
		}
		repo, ok := exactObject(base["repo"], "id")
		if !ok {
			return nil, false
		}

		var number, baseID int64
		if json.Unmarshal(pr["number"], &number) != nil || number <= 0 || json.Unmarshal(repo["id"], &baseID) != nil ||
			baseID <= 0 {
			return nil, false
		}
		out = append(out, RunPullRequestRef{Number: number, BaseRepositoryID: baseID})
	}

	return out, true
}

// exactObject is raw as a JSON object whose every name in want is present exactly once, under that
// exact spelling, and is no other key's spelling without case; false for anything else.
func exactObject(raw json.RawMessage, want ...string) (map[string]json.RawMessage, bool) {
	var obj map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &obj) != nil || obj == nil {
		return nil, false
	}

	for _, name := range want {
		if _, ok := obj[name]; !ok {
			return nil, false
		}
		for key := range obj {
			if key != name && strings.EqualFold(key, name) {
				return nil, false
			}
		}
	}

	return obj, true
}

// RunIdentity reads whose a run is, asked by its id under a repository's name, and
// FOLLOWS NO REDIRECT: a run a renamed repository's old name redirects to is not
// proved by an answer from wherever the redirect pointed, so the redirect is the
// answer, which proves nothing. Every field is required and every id positive.
func (c *runnerGroupPolicyClient) RunIdentity(
	ctx context.Context, owner, repository string, runID int64,
) (RunIdentity, error) {
	if !c.configured() {
		return RunIdentity{}, ErrRunEvidenceUnavailable
	}
	if runID <= 0 {
		return RunIdentity{}, fmt.Errorf("github: a workflow run needs a positive id, not %d", runID)
	}
	endpoint, err := repositoryEndpoint(c.base, owner, repository)
	if err != nil {
		return RunIdentity{}, err
	}

	var body struct {
		ID         *int64 `json:"id"`
		Repository *struct {
			FullName *string `json:"full_name"`
			ID       *int64  `json:"id"`
			Owner    *struct {
				ID *int64 `json:"id"`
			} `json:"owner"`
		} `json:"repository"`
	}
	// THE TOKEN IS MINTED AS EVERY READ'S IS; only the identity's own request follows no redirect.
	token, err := c.installationToken(ctx)
	if err != nil {
		return RunIdentity{}, err
	}
	raw, err := c.get(withoutRedirects(ctx), token, endpoint+"/actions/runs/"+strconv.FormatInt(runID, 10),
		"read workflow run identity")
	if err != nil {
		return RunIdentity{}, err
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return RunIdentity{}, fmt.Errorf("github: decode read workflow run identity: %w", err)
	}
	if body.ID == nil || body.Repository == nil || body.Repository.FullName == nil || body.Repository.ID == nil ||
		*body.Repository.ID <= 0 || body.Repository.Owner == nil || body.Repository.Owner.ID == nil ||
		*body.Repository.Owner.ID <= 0 {
		return RunIdentity{}, errors.New("github: the workflow run's identity was incomplete")
	}
	if *body.ID != runID {
		return RunIdentity{}, fmt.Errorf("github: asked for workflow run %d and was answered with %d", runID, *body.ID)
	}

	// THE LIST BY ITS EXACT NAME, as each of its fields is, so a field spelled otherwise is no list read;
	// and RAW, so a list that is not what billet reads fails nothing of the run's ids.
	var pulls []RunPullRequestRef
	read := false
	if top, ok := exactObject(raw, "pull_requests"); ok {
		pulls, read = runPullRequestsOf(top["pull_requests"])
	}
	// A RECORD THAT SAYS TWO THINGS says nothing of the run's pull requests: a field named twice is
	// one decoders keep either of. Its ids are held to the rule above all the same.
	if repeatsAKey(raw) {
		pulls, read = nil, false
	}

	return RunIdentity{ID: *body.ID, Repository: *body.Repository.FullName, RepositoryID: *body.Repository.ID,
		OwnerID: *body.Repository.Owner.ID, PullRequests: pulls, PullRequestsRead: read}, nil
}

// DefaultBranch reads a repository's current default branch.
//
// UNCACHED ON PURPOSE: a default branch can be renamed, and a publication
// decided against the old name would write into the baseline the new default
// reads.
func (c *runnerGroupPolicyClient) DefaultBranch(
	ctx context.Context, owner, repository string,
) (string, error) {
	if !c.configured() {
		return "", ErrRunEvidenceUnavailable
	}
	endpoint, err := repositoryEndpoint(c.base, owner, repository)
	if err != nil {
		return "", err
	}

	var body struct {
		DefaultBranch *string `json:"default_branch"`
	}
	if err := c.getJSON(ctx, endpoint, "read repository", &body); err != nil {
		return "", err
	}
	if body.DefaultBranch == nil || strings.TrimSpace(*body.DefaultBranch) == "" {
		return "", errors.New("github: the repository response named no default branch")
	}

	return *body.DefaultBranch, nil
}

// getJSON reads one bounded JSON document with the installation token.
func (c *runnerGroupPolicyClient) getJSON(ctx context.Context, endpoint, operation string,
	into any,
) error {
	token, err := c.installationToken(ctx)
	if err != nil {
		return err
	}
	body, err := c.get(ctx, token, endpoint, operation)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, into); err != nil {
		return fmt.Errorf("github: decode %s: %w", operation, err)
	}

	return nil
}

// repositoryEndpoint is `/repos/{owner}/{repository}` with both segments
// checked and escaped, because they come from a scale-set message.
func repositoryEndpoint(base, owner, repository string) (string, error) {
	for _, segment := range []string{owner, repository} {
		if segment == "" || segment == "." || segment == ".." ||
			strings.ContainsAny(segment, "/\\?#%\x00\r\n") {
			return "", fmt.Errorf("github: %q is not a repository path segment", segment)
		}
	}

	return base + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repository), nil
}
