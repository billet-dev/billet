package github

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func runEvidenceServer(t *testing.T, run, repository string) (*runnerGroupPolicyClient, *atomic.Int32) {
	t.Helper()

	key, _ := testKeyPKCS1(t)
	var repositoryReads atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /app/installations/22/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":"installation-secret","expires_at":%q}`,
			time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	})
	mux.HandleFunc("GET /repos/acme/api/actions/runs/31", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer installation-secret" {
			t.Errorf("Authorization = %q", got)
		}
		fmt.Fprint(w, run)
	})
	mux.HandleFunc("GET /repos/acme/api", func(w http.ResponseWriter, _ *http.Request) {
		repositoryReads.Add(1)
		fmt.Fprint(w, repository)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return newRunnerGroupPolicyClient(defaultPolicyBounds, srv.URL, OrganizationTarget("acme"), 11, 22, key),
		&repositoryReads
}

const pullRequestRun = `{"id":31,"event":"pull_request","head_branch":"feature",
	"head_repository":{"full_name":"acme/api"},"repository":{"full_name":"acme/api","id":1428,"owner":{"id":3456}},
	"pull_requests":[{"number":7,"base":{"ref":"main"}}],
	"path":".github/workflows/ci.yml","head_sha":"abc123",
	"referenced_workflows":[{"path":"acme/api/.github/workflows/build.yml@refs/heads/main","sha":"def456"}]}`

// THE RUN'S OWN BRANCH, EVENT AND HEAD REPOSITORY ARE READ AS GITHUB RECORDS
// THEM, pull requests included, because those are what prove which ref a job
// may write.
func TestAWorkflowRunIsReadAsGitHubRecordsIt(t *testing.T) {
	t.Parallel()

	c, _ := runEvidenceServer(t, pullRequestRun, `{}`)
	run, err := c.WorkflowRun(t.Context(), "acme", "api", 31)
	if err != nil {
		t.Fatalf("WorkflowRun: %v", err)
	}
	if run.ID != 31 || run.Event != "pull_request" || run.HeadBranch != "feature" ||
		run.HeadRepository != "acme/api" || run.Repository != "acme/api" ||
		len(run.PullRequests) != 1 || run.PullRequests[0] != (RunPullRequest{Number: 7, Base: "main"}) ||
		run.Path != ".github/workflows/ci.yml" || run.HeadSHA != "abc123" ||
		len(run.ReferencedWorkflows) != 1 || run.ReferencedWorkflows[0] != (ReferencedWorkflow{
		Path: "acme/api/.github/workflows/build.yml@refs/heads/main", SHA: "def456"}) {
		t.Fatalf("run = %+v", run)
	}
}

// AN INCOMPLETE ANSWER IS REFUSED, NEVER READ AS EMPTY. An absent head
// repository read as "" would compare unequal and refuse anyway, but an absent
// pull-request list read as empty would drop a base branch; every field is
// required so the rule cannot depend on which absence is harmless.
func TestAnIncompleteWorkflowRunIsRefused(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"no head repository": strings.Replace(pullRequestRun,
			`"head_repository":{"full_name":"acme/api"},`, "", 1),
		"a head repository with no name": strings.Replace(pullRequestRun,
			`"head_repository":{"full_name":"acme/api"}`, `"head_repository":{"full_name":""}`, 1),
		"no event":                           strings.Replace(pullRequestRun, `"event":"pull_request",`, "", 1),
		"no pull requests":                   strings.Replace(pullRequestRun, `"pull_requests"`, `"x"`, 1),
		"another run":                        strings.Replace(pullRequestRun, `"id":31`, `"id":32`, 1),
		"no path":                            strings.Replace(pullRequestRun, `"path":".github/workflows/ci.yml",`, "", 1),
		"no head commit":                     strings.Replace(pullRequestRun, `"head_sha":"abc123",`, "", 1),
		"a reusable workflow with no commit": strings.Replace(pullRequestRun, `,"sha":"def456"`, "", 1),
		"a pull request with no base": strings.Replace(pullRequestRun,
			`,"base":{"ref":"main"}`, "", 1),
	} {
		c, _ := runEvidenceServer(t, body, `{}`)
		if run, err := c.WorkflowRun(t.Context(), "acme", "api", 31); err == nil {
			t.Errorf("%s: accepted %+v", name, run)
		}
	}
}

// THE DEFAULT BRANCH IS ASKED EVERY TIME, because a rename between two
// questions must change the second answer.
func TestTheDefaultBranchIsNeverCached(t *testing.T) {
	t.Parallel()

	c, reads := runEvidenceServer(t, pullRequestRun, `{"default_branch":"main"}`)
	for range 2 {
		branch, err := c.DefaultBranch(t.Context(), "acme", "api")
		if err != nil || branch != "main" {
			t.Fatalf("DefaultBranch = %q, %v", branch, err)
		}
	}
	if reads.Load() != 2 {
		t.Errorf("repository reads = %d, want one per question", reads.Load())
	}
}

// ACTIONS: READ IS REQUIRED WHERE IT IS NEEDED and accepted everywhere else,
// because billet requests it by default: a deployment that needs it is told an
// installation without it cannot prove a branch, and one that does not is not
// told an installation holding it has more than billet claims.
func TestRunEvidenceAddsActionsReadAndNothingElse(t *testing.T) {
	t.Parallel()

	for _, scope := range []Scope{ScopeOrganization, ScopeRepository} {
		without, with := Permissions(scope, ActionsNone), Permissions(scope, ActionsRead)
		if _, ok := without["actions"]; ok {
			t.Errorf("%s: actions requested without run evidence", scope)
		}
		if with["actions"] != "read" || len(with) != len(without)+1 {
			t.Errorf("%s: run evidence set = %v, want %v plus actions: read", scope, with, without)
		}

		granted := &Installation{Permissions: with}
		if problems := granted.PermissionMismatches(scope, ActionsRead); len(problems) != 0 {
			t.Errorf("%s: the requested set was refused: %v", scope, problems)
		}
		if problems := granted.PermissionMismatches(scope, ActionsNone); len(problems) != 0 {
			t.Errorf("%s: actions: read held where no tier needs it = %v, want it accepted", scope, problems)
		}
		plain := &Installation{Permissions: without}
		if problems := plain.PermissionMismatches(scope, ActionsRead); len(problems) != 1 ||
			!strings.Contains(problems[0], "actions: want read, not granted") {
			t.Errorf("%s: missing actions: read = %v", scope, problems)
		}
	}
}

// A PATH SEGMENT FROM A MESSAGE CANNOT STEER THE REQUEST ELSEWHERE.
func TestARepositorySegmentThatIsNotOneIsRefused(t *testing.T) {
	t.Parallel()

	c, _ := runEvidenceServer(t, pullRequestRun, `{"default_branch":"main"}`)
	for _, repository := range []string{"", "..", "api/../other", "api?x=1", "api%2f"} {
		if _, err := c.DefaultBranch(t.Context(), "acme", repository); err == nil {
			t.Errorf("repository %q was requested", repository)
		}
	}
}

// A RUN'S IDENTITY IS GITHUB'S IDS FOR ITS REPOSITORY AND OWNER (#519), every field required and every
// id positive, the run the one asked; and a redirect is the answer, never followed, so a run a moved
// name points elsewhere for proves nothing.
func TestARunsIdentityIsItsRepositorysIDs(t *testing.T) {
	t.Parallel()

	c, _ := runEvidenceServer(t, pullRequestRun, `{}`)
	got, err := c.RunIdentity(t.Context(), "acme", "api", 31)
	if err != nil || got.ID != 31 || got.Repository != "acme/api" || got.RepositoryID != 1428 || got.OwnerID != 3456 {
		t.Fatalf("RunIdentity = %+v, %v", got, err)
	}

	for name, body := range map[string]string{
		"no repository id":    strings.Replace(pullRequestRun, `"id":1428,`, "", 1),
		"a repository id 0":   strings.Replace(pullRequestRun, `"id":1428,`, `"id":0,`, 1),
		"no owner":            strings.Replace(pullRequestRun, `,"owner":{"id":3456}`, "", 1),
		"no owner id":         strings.Replace(pullRequestRun, `"owner":{"id":3456}`, `"owner":{}`, 1),
		"a negative owner id": strings.Replace(pullRequestRun, `"owner":{"id":3456}`, `"owner":{"id":-1}`, 1),
		"another run":         strings.Replace(pullRequestRun, `"id":31`, `"id":32`, 1),
	} {
		c, _ := runEvidenceServer(t, body, `{}`)
		if got, err := c.RunIdentity(t.Context(), "acme", "api", 31); err == nil {
			t.Errorf("%s: accepted %+v", name, got)
		}
	}

	key, _ := testKeyPKCS1(t)
	mux := http.NewServeMux()
	// THE MINT IS REDIRECTED AND FOLLOWS IT, as every read's does; only the identity's own request does not.
	mux.HandleFunc("POST /app/installations/22/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/app/installations/22/minted", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("POST /app/installations/22/minted", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":"installation-secret","expires_at":%q}`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	})
	followed := false
	mux.HandleFunc("GET /repos/acme/api/actions/runs/31", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere/runs/31", http.StatusMovedPermanently)
	})
	mux.HandleFunc("GET /elsewhere/runs/31", func(w http.ResponseWriter, _ *http.Request) {
		followed = true
		fmt.Fprint(w, pullRequestRun)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	moved := newRunnerGroupPolicyClient(defaultPolicyBounds, srv.URL, OrganizationTarget("acme"), 11, 22, key)
	_, err = moved.RunIdentity(t.Context(), "acme", "api", 31)
	var answer *APIError
	if !errors.As(err, &answer) || answer.Status != http.StatusMovedPermanently || followed {
		t.Errorf("a redirected run's identity = %v, followed %v; want the redirect as the answer, not followed", err, followed)
	}
}

// A RUN'S PULL REQUESTS ARE READ BESIDE ITS IDS (#519), each by its number and its base repository's id; and a
// list that is not what billet reads is NOT READ, never "none", and fails nothing of the run's ids.
func TestARunsPullRequestsAreReadBesideItsIDs(t *testing.T) {
	t.Parallel()

	with := func(list string) string {
		return strings.Replace(pullRequestRun, `"pull_requests":[{"number":7,"base":{"ref":"main"}}],`, list, 1)
	}
	for name, tc := range map[string]struct {
		body  string
		read  bool
		pulls []RunPullRequestRef
	}{
		"two": {body: with(`"pull_requests":[{"number":7,"base":{"ref":"main","repo":{"id":1428}}},` +
			`{"number":9,"base":{"repo":{"id":99}}}],`), read: true,
			pulls: []RunPullRequestRef{{Number: 7, BaseRepositoryID: 1428}, {Number: 9, BaseRepositoryID: 99}}},
		"none":                       {body: with(`"pull_requests":[],`), read: true, pulls: []RunPullRequestRef{}},
		"absent":                     {body: with(``)},
		"null":                       {body: with(`"pull_requests":null,`)},
		"no base repository":         {body: pullRequestRun},
		"a number 0":                 {body: with(`"pull_requests":[{"number":0,"base":{"repo":{"id":1428}}}],`)},
		"a base id 0":                {body: with(`"pull_requests":[{"number":7,"base":{"repo":{"id":0}}}],`)},
		"not a list":                 {body: with(`"pull_requests":{"number":7},`)},
		"a number not a number":      {body: with(`"pull_requests":[{"number":"7","base":{"repo":{"id":1428}}}],`)},
		"a number named twice":       {body: with(`"pull_requests":[{"number":7,"number":8,"base":{"repo":{"id":1428}}}],`)},
		"the list named twice":       {body: with(`"pull_requests":[{"number":7,"base":{"repo":{"id":1428}}}],"pull_requests":[],`)},
		"a number spelled twice":     {body: with(`"pull_requests":[{"number":7,"Number":8,"base":{"repo":{"id":1428}}}],`)},
		"a base id spelled twice":    {body: with(`"pull_requests":[{"number":7,"base":{"repo":{"id":1428,"ID":99}}}],`)},
		"a base spelled twice":       {body: with(`"pull_requests":[{"number":7,"base":{"repo":{"id":1428}},"Base":{"repo":{"id":99}}}],`)},
		"a null entry":               {body: with(`"pull_requests":[null],`)},
		"the list spelled otherwise": {body: with(`"PULL_REQUESTS":[],`)},
		"too many": {body: with(`"pull_requests":[` + strings.Repeat(`{"number":7,"base":{"repo":{"id":1428}}},`, 64) +
			`{"number":8,"base":{"repo":{"id":1428}}}],`)},
	} {
		c, _ := runEvidenceServer(t, tc.body, `{}`)
		got, err := c.RunIdentity(t.Context(), "acme", "api", 31)
		if err != nil || got.RepositoryID != 1428 || got.OwnerID != 3456 {
			t.Errorf("%s: the run's ids were not proved: %+v, %v", name, got, err)

			continue
		}
		if got.PullRequestsRead != tc.read || len(got.PullRequests) != len(tc.pulls) {
			t.Errorf("%s: read %v with %+v; want read %v with %+v", name, got.PullRequestsRead, got.PullRequests, tc.read,
				tc.pulls)

			continue
		}
		for i := range tc.pulls {
			if got.PullRequests[i] != tc.pulls[i] {
				t.Errorf("%s: pull request %d is %+v, want %+v", name, i, got.PullRequests[i], tc.pulls[i])
			}
		}
	}
}
