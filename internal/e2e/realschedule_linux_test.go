//go:build linux

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/node"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/realsandbox"
	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/schedulectl"
	"github.com/billet-dev/billet/internal/store/ceph"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// mintedTokens is what the shared host minted for one real run (#1321): an installation token
// of the test organisation's workspaces App, scoped to one repository and three permissions,
// and the GitHub ids of its writer, its organisation and the repository, read from a root-only
// 0600 file BILLET_TEST_SCHEDULE_TOKENS names. The App's key never reaches this host.
type mintedTokens struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	// ReadToken and OpenToken, where the minter wrote them, are tokens of the repository with
	// exactly the permissions production mints a branch's read and an open with (contents and
	// pull_requests read; pull_requests write and contents read): the read and the open are
	// then GitHub's answer to production's grant, never the workspace token's wider one.
	ReadToken      string `json:"read_token,omitempty"`
	OpenToken      string `json:"open_token,omitempty"`
	Repository     string `json:"repository"`
	RepositoryID   int64  `json:"repository_id"`
	Writer         string `json:"writer"`
	WriterID       int64  `json:"writer_id"`
	Organisation   string `json:"organisation"`
	OrganisationID int64  `json:"organisation_id"`
}

// mintedTokensFloor is how long the token must still live when the run starts, longer than the
// run's own bound.
const mintedTokensFloor = 50 * time.Minute

// requireMintedTokens skips without the minted file and refuses one that is not root's alone,
// incomplete, or expires within mintedTokensFloor. Its token is never printed.
func requireMintedTokens(t *testing.T) mintedTokens {
	t.Helper()

	path := os.Getenv("BILLET_TEST_SCHEDULE_TOKENS")
	if path == "" {
		t.Skip("set BILLET_TEST_SCHEDULE_TOKENS: a scheduled run opens a pull request on a real repository")
	}

	st, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("the minted tokens: %v", err)
	}

	sys, ok := st.Sys().(*syscall.Stat_t)
	if !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 || !ok || sys.Uid != 0 {
		t.Fatalf("the minted tokens at %s are not a regular file of root's alone, mode 0600", path)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the minted tokens: %v", err)
	}

	var m mintedTokens
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("the minted tokens are not one JSON object")
	}

	org, _, _ := strings.Cut(m.Repository, "/")

	switch {
	case m.Token == "" || m.RepositoryID == 0 || m.WriterID == 0 || m.OrganisationID == 0 || m.Writer == "" ||
		org == "" || org != m.Organisation:
		t.Fatalf("the minted tokens name no token, repository, writer or organisation, by name and id")
	case time.Until(m.ExpiresAt) < mintedTokensFloor:
		t.Fatalf("the minted token expires at %s, within %s: mint it again", m.ExpiresAt.UTC().Format(time.RFC3339),
			mintedTokensFloor)
	}

	return m
}

// proved is the writer as GitHub's ids name them.
func (m mintedTokens) proved() alloc.ProvedOwner {
	return alloc.ProvedOwner{User: m.WriterID, Organisation: m.OrganisationID, Repository: m.RepositoryID}
}

// githubHTTP is the test's own client of GitHub: it resolves through a public resolver over the
// sandbox's uplink, since the sandbox's own resolver is the node's guests' once the node runs,
// answering each guest's allowlist and nothing for the test's process.
var githubHTTP = &http.Client{Transport: &http.Transport{
	DialContext: (&net.Dialer{Timeout: 10 * time.Second, Resolver: &net.Resolver{PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer

			return d.DialContext(ctx, "udp", "1.1.1.1:53")
		}}}).DialContext,
	TLSHandshakeTimeout: 10 * time.Second,
}}

// api asks GitHub's REST API with the minted token, bounded, answering the status and body.
func (m mintedTokens) api(ctx context.Context, method, path string, body any, accept string) (int, []byte, error) {
	var payload bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&payload).Encode(body); err != nil {
			return 0, nil, err
		}
	}

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, method, "https://api.github.com"+path, &payload)
	if err != nil {
		return 0, nil, err
	}

	req.Header.Set("Authorization", "Bearer "+m.Token)
	req.Header.Set("Accept", accept)

	resp, err := githubHTTP.Do(req)
	if err != nil {
		// A URL ERROR NAMES THE URL AND THE CAUSE, never a header: the token is in none.
		return 0, nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	read, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	return resp.StatusCode, read, err
}

// mintedAccess is the stack's write access over the minted token: it proves the writer by the
// ids the shared host resolved with the App (GitHub's word, read there), mints by handing each
// workspace that token, and reads the repository's declaration as absent at its head commit.
type mintedAccess struct{ m mintedTokens }

func (a mintedAccess) ResolveRepository(_ context.Context, repository string) (int64, error) {
	if !strings.EqualFold(repository, a.m.Repository) {
		return 0, github.ErrNotCovered
	}

	return a.m.RepositoryID, nil
}

func (a mintedAccess) ProveNewOwner(_ context.Context, owner, organisation, repository string) (alloc.ProvedOwner,
	error,
) {
	if !strings.EqualFold(owner, a.m.Writer) || !strings.EqualFold(organisation, a.m.Organisation) ||
		!strings.EqualFold(repository, a.m.Repository) {
		return alloc.ProvedOwner{}, github.ErrNoWriteAccess
	}

	return a.m.proved(), nil
}

func (a mintedAccess) ProveOwner(_ context.Context, repository string, owner alloc.ProvedOwner) error {
	if !strings.EqualFold(repository, a.m.Repository) || owner != a.m.proved() {
		return github.ErrNoWriteAccess
	}

	return nil
}

func (a mintedAccess) token() github.RepositoryToken {
	return github.NewRepositoryToken(a.m.Token, a.m.ExpiresAt, a.m.RepositoryID, a.m.Repository)
}

func (a mintedAccess) Mint(_ context.Context, ws workspace.Workspace) (github.RepositoryToken, error) {
	if ws.RepositoryID != a.m.RepositoryID {
		return github.RepositoryToken{}, github.ErrNotCovered
	}

	return a.token(), nil
}

// Revoke leaves the one token to the run's own cleanup, which revokes it once.
func (a mintedAccess) Revoke(context.Context, github.RepositoryToken) error { return nil }

func (a mintedAccess) MintBuildToken(_ context.Context, repository string) (github.RepositoryToken, error) {
	if !strings.EqualFold(repository, a.m.Repository) {
		return github.RepositoryToken{}, github.ErrNotCovered
	}

	return a.token(), nil
}

func (a mintedAccess) ReadGoldenFile(ctx context.Context, repository, ref string) (github.GoldenFile, error) {
	if !strings.EqualFold(repository, a.m.Repository) || ref != "" {
		return github.GoldenFile{}, github.ErrNotCovered
	}

	status, sha, err := a.m.api(ctx, http.MethodGet, "/repos/"+a.m.Repository+"/commits/HEAD", nil,
		"application/vnd.github.sha")
	if err != nil || status != http.StatusOK || len(bytes.TrimSpace(sha)) != 40 {
		if err == nil {
			err = fmt.Errorf("status %d, %d bytes", status, len(sha))
		}

		return github.GoldenFile{}, fmt.Errorf("read %s's head commit: %w", repository, err)
	}

	return github.GoldenFile{RepositoryID: a.m.RepositoryID, Repository: a.m.Repository,
		Commit: string(bytes.TrimSpace(sha))}, nil
}

func (a mintedAccess) ResolveGrantee(context.Context, string, string) (int64, error) {
	return 0, github.ErrNotCovered
}

func (a mintedAccess) ProveReader(context.Context, string, alloc.ProvedOwner) error {
	return github.ErrNoWriteAccess
}

func (a mintedAccess) ProveGranteeWriter(context.Context, string, alloc.ProvedOwner) error {
	return github.ErrNoWriteAccess
}

// mintedPulls is the schedule controller's GitHub over the minted tokens, standing in for
// internal/app's schedulePulls and the WorkspaceAccess beneath it: the branch read and the open are
// production's own (github.BranchStateWith, github.OpenPullRequestWith); the owner's proof, the
// mint, the default branch's read, the base's choice and the mapping to the controller's words are
// this stand-in's, which schedulePulls' own tests hold.
type mintedPulls struct{ m mintedTokens }

// tokenFor is the minted token a read or an open is made with: production's own grant where the
// minter wrote it, else the workspace's.
func (p mintedPulls) tokenFor(narrow string) github.RepositoryToken {
	bearer := narrow
	if bearer == "" {
		bearer = p.m.Token
	}

	return github.NewRepositoryToken(bearer, p.m.ExpiresAt, p.m.RepositoryID, p.m.Repository)
}

// defaultBranch is the repository's default branch, as GitHub says, or none.
func (p mintedPulls) defaultBranch(ctx context.Context) string {
	status, body, err := p.m.api(ctx, http.MethodGet, "/repositories/"+strconv.FormatInt(p.m.RepositoryID, 10), nil,
		"application/vnd.github+json")
	if err != nil || status != http.StatusOK {
		return ""
	}

	var repo struct {
		FullName      string `json:"full_name"`
		DefaultBranch string `json:"default_branch"`
	}

	if json.Unmarshal(body, &repo) != nil || !strings.EqualFold(repo.FullName, p.m.Repository) {
		return ""
	}

	return repo.DefaultBranch
}

func (p mintedPulls) Find(ctx context.Context, repository string, repositoryID int64, branch string,
) schedulectl.PullRequest {
	if !strings.EqualFold(repository, p.m.Repository) || repositoryID != p.m.RepositoryID {
		return schedulectl.PullRequest{Pushed: schedule.Unknown}
	}

	defaultBranch := p.defaultBranch(ctx)
	if defaultBranch == "" {
		return schedulectl.PullRequest{Pushed: schedule.Unknown}
	}

	got, err := github.BranchStateWith(ctx, githubHTTP, "", p.tokenFor(p.m.ReadToken), branch)

	switch {
	case err != nil:
		return schedulectl.PullRequest{Pushed: schedule.Unknown}
	case !got.Pushed:
		return schedulectl.PullRequest{Pushed: schedule.NotPushed, DefaultBranch: defaultBranch}
	}

	return schedulectl.PullRequest{Pushed: schedule.Pushed, Head: got.Head, Number: got.PRNumber, URL: got.PRURL,
		Open: got.PROpen, DefaultBranch: defaultBranch}
}

// StartOf reads the run's start as production does once its token is minted (#1425), with
// production's own read (github.CommitOfWith).
func (p mintedPulls) StartOf(ctx context.Context, repository string, repositoryID int64, ref string,
) schedulectl.Start {
	if !strings.EqualFold(repository, p.m.Repository) || repositoryID != p.m.RepositoryID {
		return schedulectl.Start{}
	}

	commit, err := github.CommitOfWith(ctx, githubHTTP, "", p.tokenFor(p.m.ReadToken), ref)
	if err != nil {
		return schedulectl.Start{}
	}

	return schedulectl.Start{Told: true, Commit: commit}
}

// Compare compares the run's branch's commit with another as production does once its token is
// minted (#1425), with production's own read (github.RunCommitsWith).
func (p mintedPulls) Compare(ctx context.Context, repository string, repositoryID int64, from, head string,
) schedulectl.Compared {
	if !strings.EqualFold(repository, p.m.Repository) || repositoryID != p.m.RepositoryID {
		return schedulectl.Compared{}
	}

	got, err := github.RunCommitsWith(ctx, githubHTTP, "", p.tokenFor(p.m.ReadToken), from, head)
	if err != nil {
		return schedulectl.Compared{}
	}

	out := schedulectl.Compared{Told: true, Status: got.Status, Listed: got.Listed}
	for _, c := range got.Commits {
		out.Commits = append(out.Commits, schedulectl.CommitBy{AuthorEmail: c.AuthorEmail,
			CommitterEmail: c.CommitterEmail, AuthorID: c.AuthorID, CommitterID: c.CommitterID})
	}

	return out
}

// Open opens the run's pull request as production does once its owner is proved and its token
// minted: into the schedule's ref where GitHub says it is a branch, else the default branch.
func (p mintedPulls) Open(ctx context.Context, ask schedulectl.OpenAsk) schedulectl.Opened {
	if !strings.EqualFold(ask.Repository, p.m.Repository) || ask.RepositoryID != p.m.RepositoryID ||
		ask.OwnerID != p.m.WriterID || ask.OrganisationID != p.m.OrganisationID {
		return schedulectl.Opened{Told: true, Refused: schedule.PublishNoWriteAccess}
	}

	defaultBranch := p.defaultBranch(ctx)
	if defaultBranch == "" {
		return schedulectl.Opened{}
	}

	tok := p.tokenFor(p.m.OpenToken)
	base := defaultBranch

	if ask.Base != "" && ask.Base != defaultBranch {
		got, err := github.BranchStateWith(ctx, githubHTTP, "", tok, ask.Base)
		if err != nil {
			return schedulectl.Opened{}
		}

		if got.Pushed {
			base = ask.Base
		}
	}

	if ask.Head == "" || ask.Head == base || ask.Head == defaultBranch {
		return schedulectl.Opened{Told: true, Refused: schedule.PublishBaseBranch}
	}

	opened, err := github.OpenPullRequestWith(ctx, githubHTTP, "", tok, github.PullRequestAsk{
		Repository: p.m.Repository, RepositoryID: p.m.RepositoryID, Head: ask.Head, Base: base, Title: ask.Title,
		Body: ask.Body})

	switch {
	case err == nil:
		return schedulectl.Opened{Told: true, Number: opened.Number, URL: opened.URL}
	case errors.Is(err, github.ErrPullRequestExists):
		return schedulectl.Opened{Told: true, Exists: true}
	case errors.Is(err, github.ErrNoCommitsBetween):
		return schedulectl.Opened{Told: true, Refused: schedule.PublishNoCommits}
	case errors.Is(err, github.ErrHeadIsBase):
		return schedulectl.Opened{Told: true, Refused: schedule.PublishBaseBranch}
	}

	return schedulectl.Opened{}
}

// confirmOpened asks GitHub, as the run's own record cannot say, that the pull request the run
// recorded is open, from the run's branch of the repository into its default branch.
func confirmOpened(t *testing.T, m mintedTokens, run schedule.Run, branch string) {
	t.Helper()

	status, body, err := m.api(t.Context(), http.MethodGet, "/repos/"+m.Repository+"/pulls/"+
		strconv.Itoa(run.PRNumber), nil, "application/vnd.github+json")
	if err != nil || status != http.StatusOK {
		t.Errorf("GitHub's read of pull request %d answered %d, %v", run.PRNumber, status, err)

		return
	}

	var pr struct {
		State   string `json:"state"`
		HTMLURL string `json:"html_url"`
		Head    struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}

	defaultBranch := mintedPulls{m: m}.defaultBranch(t.Context())

	if err := json.Unmarshal(body, &pr); err != nil || pr.State != "open" || pr.Head.Ref != branch ||
		pr.HTMLURL != run.PRURL || defaultBranch == "" || pr.Base.Ref != defaultBranch {
		t.Errorf("GitHub says pull request %d is %s from %q at %s (%v); want open from %s", run.PRNumber, pr.State,
			pr.Head.Ref, pr.HTMLURL, err, branch)
	}

	t.Logf("MEASURED: GitHub says pull request %d is %s from %s at %.12s", run.PRNumber, pr.State, pr.Head.Ref,
		pr.Head.SHA)
}

// endMinted closes the run's pull request when it opened one, deletes its branch, and revokes
// the minted token, never printing it.
func endMinted(t *testing.T, ctx context.Context, m mintedTokens, number int, branch string) {
	t.Helper()

	ask := func(method, path string, body any) {
		status, _, err := m.api(ctx, method, path, body, "application/vnd.github+json")
		if err != nil || (status >= 300 && status != http.StatusNotFound && status != http.StatusUnprocessableEntity) {
			t.Errorf("cleanup: %s %s answered %d, %v", method, path, status, err)
		}
	}

	if number > 0 {
		ask(http.MethodPatch, "/repos/"+m.Repository+"/pulls/"+strconv.Itoa(number), map[string]string{"state": "closed"})
	}

	if branch != "" {
		ask(http.MethodDelete, "/repos/"+m.Repository+"/git/refs/heads/"+url.PathEscape(branch), nil)
	}

	ask(http.MethodDelete, "/installation/token", nil)
}

// paneKinds are what an agent's pane may show, in Claude Code 2.1.331's own words (measured
// 2026-12-05 on the shared host with a dummy key): each is logged as a count of lines, never
// as text, since a pane may show a sign-in's account or a session's link.
var paneKinds = []struct {
	name string
	re   *regexp.Regexp
}{
	{"bypass-dialog", regexp.MustCompile(`(?i)running in bypass permissions mode|yes, i accept`)},
	{"trust-dialog", regexp.MustCompile(`(?i)trust this folder|do you trust`)},
	{"api-key-dialog", regexp.MustCompile(`(?i)use this api key`)},
	{"sign-in", regexp.MustCompile(`(?i)select login method|not logged in|run /login`)},
	{"auto-mode-on", regexp.MustCompile(`(?i)auto mode on`)},
	{"manual-mode-on", regexp.MustCompile(`(?i)manual mode on`)},
	{"bypass-mode-on", regexp.MustCompile(`(?i)bypass permissions on`)},
	{"switched-to-manual", regexp.MustCompile(`(?i)switched to manual`)},
	{"blocked-or-denied", regexp.MustCompile(`(?i)\bblocked\b|\bdenied\b`)},
	{"error", regexp.MustCompile(`(?i)\berror\b|failed`)},
}

// capturePane keeps the agent's pane whole in a file of its own under BILLET_TEST_PANE_DIR,
// 0600 on the host and never in the log, and logs which paneKinds it shows and whether it shows
// the run's nonce. It answers whether it shows bypassPermissions' dialog.
func capturePane(t *testing.T, sh *homeShell, label, nonce string) bool {
	t.Helper()

	out, status, err := sh.runErr(agentTmux + "capture-pane -p -t " + agentPane + " -S -300")
	if err != nil {
		t.Logf("MEASURED: the agent's pane (%s) was not captured", label)

		return false
	}

	if dir := os.Getenv("BILLET_TEST_PANE_DIR"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, "pane-"+label+".txt"), []byte(out), 0o600); err != nil {
			t.Logf("the agent's pane (%s) was not kept: %v", label, err)
		}
	}

	var kinds []string

	bypass := false

	for _, k := range paneKinds {
		n := 0

		for line := range strings.SplitSeq(out, "\n") {
			if k.re.MatchString(line) {
				n++
			}
		}

		if n > 0 {
			kinds = append(kinds, k.name+"="+strconv.Itoa(n))
			bypass = bypass || k.name == "bypass-dialog"
		}
	}

	t.Logf("MEASURED: the agent's pane (%s, status %s): %s; the run's nonce shown: %t", label, status,
		strings.Join(kinds, " "), strings.Contains(out, nonce))

	return bypass
}

// transcriptSummary is run as root in a guest: for each of the agent's newest conversations in
// the home, every tool call (its name and its command or path, cut short) and every tool
// result that is an error or says it was denied or blocked (cut short), anything shaped like a
// GitHub token replaced; then one line counting them.
const transcriptSummary = `import glob, json, os, re
red = re.compile(r"(gh[pousr]_[A-Za-z0-9_]{20,}|github_pat_[A-Za-z0-9_]{20,}|x-access-token:[^@\s]+|sk-ant-[A-Za-z0-9_-]{10,})")
paths = sorted(glob.glob("/var/lib/billet/home/claude/projects/*/*.jsonl"), key=os.path.getmtime)[-3:]
calls = errors = denied = 0
for p in paths:
    print("== conversation", os.path.basename(p))
    for line in open(p, errors="replace"):
        try:
            o = json.loads(line)
        except ValueError:
            continue
        content = (o.get("message") or {}).get("content")
        if not isinstance(content, list):
            continue
        for c in content:
            if not isinstance(c, dict):
                continue
            if c.get("type") == "tool_use":
                calls += 1
                i = c.get("input") or {}
                what = i.get("command") or i.get("file_path") or i.get("url") or ""
                print("CALL", c.get("name"), red.sub("[token]", str(what))[:400].replace("\n", " "))
            elif c.get("type") == "tool_result":
                text = c.get("content")
                if isinstance(text, list):
                    text = " ".join(x.get("text", "") for x in text if isinstance(x, dict))
                text = str(text or "")
                bad = re.search(r"(?i)denied|blocked|not allowed|permission", text)
                if c.get("is_error") or bad:
                    errors += 1 if c.get("is_error") else 0
                    denied += 1 if bad else 0
                    print("RESULT", "error" if c.get("is_error") else "", red.sub("[token]", text)[:600].replace("\n", " "))
print("== summary conversations=%d calls=%d errors=%d denied_or_blocked=%d" % (len(paths), calls, errors, denied))
`

// keepTranscripts keeps transcriptSummary of instance's home in BILLET_TEST_PANE_DIR, root's
// alone on the host and never in the log, and logs its summary line alone.
func keepTranscripts(t *testing.T, sh *homeShell, instance string) {
	t.Helper()

	script := base64.StdEncoding.EncodeToString([]byte(transcriptSummary))

	out, status, err := sh.runErr("echo " + script + " | base64 -d | sudo timeout 60 python3 -")
	if err != nil {
		t.Logf("MEASURED: the agent's conversations in %s were not read", instance)

		return
	}

	if dir := os.Getenv("BILLET_TEST_PANE_DIR"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, "transcript-"+instance+".txt"), []byte(out), 0o600); err != nil {
			t.Logf("the agent's conversations in %s were not kept: %v", instance, err)
		}
	}

	summary := "none"

	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, "== summary ") {
			summary = strings.TrimPrefix(line, "== summary ")
		}
	}

	t.Logf("MEASURED: the agent's conversations in %s (status %s): %s", instance, status, summary)
}

// A SCHEDULED RUN OPENS A PULL REQUEST, ON A REAL FIRECRACKER HOST, A REAL CEPHFS HOME AND A
// REAL REPOSITORY (#1321's done-when): the owner signs their home into claude.ai once, in a
// workspace of their own, through BILLET_TEST_LOGIN_HOLD; a schedule of theirs is fired; the
// control plane proves them again by GitHub's ids, opens the run's workspace from a golden of
// the repository, and its agent, Claude Code, is asked the schedule's prompt where its
// conversation begins, with nobody at its terminal. The agent only commits: billet publishes
// (ADR-056), pushing the run's branch through its guest and opening its pull request, and the
// run records it opened by billet, on GitHub's word, and asks its workspace's guarded removal.
// On the way it records what the real agent was started with and what its pane shows
// (classified in the log, kept whole only in BILLET_TEST_PANE_DIR on the host). At its end the
// pull request is closed, its branch deleted, and the agent signed out.
//
// It skips without BILLET_TEST_LOGIN_HOLD and the test organisation's workspaces App, as
// well as wherever the homes test does.
func TestRealFirecrackerAScheduledRunOpensAPullRequest(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	realScheduledRun(t, env, false, false)
}

// A SCHEDULED RUN PUBLISHES WHAT ITS CHECKOUT HOLDS, REHEARSED WITH NOBODY SIGNED IN (#1321): the
// owner-attended run above, with its agent's part played from the guest's terminal. Its home is
// mounted, never signed in, so its agent cannot work: the test commits on the run's branch as
// the workspace's account and records the agent's finish through the command its hooks run,
// under the attempt that runs now, and billet then pushes the branch through the guest and opens
// the pull request, through production's GitHub, which the run records as billet's. It needs
// what the run above needs but the owner.
func TestRealFirecrackerAScheduledRunPublishesWhatItsCheckoutHolds(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	realScheduledRun(t, env, true, false)
}

// A SCHEDULE FIRES AT ITS PLANNED SLOT, A PAUSED ONE FIRES NOTHING, AND A SLOT FALLING WHILE ITS
// SCHEDULE'S RUN IS OPEN IS SKIPPED (#1749), on a real host with nobody signed in. Three schedules
// share a rule at the next half hour: the first is fired by the schedule controller at that slot,
// never by RunNow, and its run starts its workspace with its prompt; the second is paused, and
// fires nothing; the third is fired by its owner's hand before the slot, so its slot falls while
// that run is open and is recorded skipped for the overlap, with no workspace of its own. That a
// run ends in the pull request billet opens is #1321's Run 4, which RunNow fired; this proves the
// slots. It waits up to half an hour for its slot, and needs what the rehearsal above needs.
func TestRealFirecrackerASchedulesSlotsFireAsPlanned(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	realScheduledRun(t, env, true, true)
}

// realScheduledRun is a scheduled run on a real host, its agent's part played by the owner's
// signed-in Claude Code, or, rehearsed, from the guest's terminal, inside the sandbox its test
// entered; or, with slots, three schedules' slots fired by the schedule controller.
func realScheduledRun(t *testing.T, env realWorkspaceHost, rehearse, slots bool) {
	t.Helper()

	homes := requireRealHomes(t)
	live := requireMintedTokens(t)

	if hold, err := time.ParseDuration(os.Getenv("BILLET_TEST_LOGIN_HOLD")); !rehearse && (err != nil || hold <= 0) {
		t.Skip("set BILLET_TEST_LOGIN_HOLD: a scheduled run's agent needs its owner's sign-in")
	}

	access := mintedAccess{m: live}
	owner := live.proved()

	var (
		current     provider.Provider
		computes    []string
		volumes     []string
		golden      workspace.Golden
		given       = map[string]agentauth.Owner{}
		provisioner *ceph.Homes
		signedIn    bool
		signedOut   bool
		// keeper is the sign-in workspace's compute, from which the login is revoked.
		keeper string
		// opened is the pull request the run opened, and its branch, which the cleanup ends.
		opened int
		branch string
	)

	homeOwner := agentauth.Owner{Org: owner.Organisation, User: owner.User}
	nonce := "sched-" + strings.ToLower(rand.Text()[:10])

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		if signedIn && !signedOut {
			t.Errorf("cleanup: the run's sign-in may still be live; revoke its session at claude.ai")
		}

		// THE PULL REQUEST AND ITS BRANCH, on the repository the run wrote to, and the minted
		// token, revoked last.
		endMinted(t, ctx, live, opened, branch)

		settled := env.settleComputes(t, ctx, current, provisioner, computes, volumes, given)

		// A HOME IS MADE ONLY FOR A COMPUTE: a run that launched none left none.
		if provisioner != nil && len(computes) > 0 {
			all := true
			for _, c := range computes {
				all = all && settled[c]
			}

			if all {
				homeCtx, cancelHome := settleContext(t)
				out, err := exec.CommandContext(homeCtx, "ceph", "--conf", homes.cfg.ConfPath, "--keyring",
					homes.adminKeyring, "fs", "subvolume", "rm", homes.cfg.FS, provisioner.Name(homeOwner),
					"--group_name", homes.cfg.Group, "--force").CombinedOutput()
				cancelHome()

				if err != nil {
					t.Errorf("cleanup: remove the home: %v: %s", err, bytes.TrimSpace(out))
				}
			} else {
				t.Errorf("cleanup: the home %s is left: a VMM of its owner is not proved gone, or its key not revoked",
					provisioner.Name(homeOwner))
			}
		}

		if golden.ID != "" {
			env.removeGolden(t, golden)
		}
	})

	build := func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		current = env.build(t, deployment)

		return current
	}

	nodeHomes := func(t *testing.T, deployment string) map[string]node.HomeAttacher {
		t.Helper()

		attachers, err := app.NodeHomes(&config.Config{Node: &config.NodeConfig{Ceph: &config.CephConfig{
			User: "billet", Homes: &config.CephHomesConfig{PublicNetwork: homes.network}}}})
		if err != nil {
			t.Fatalf("app.NodeHomes: %v", err)
		}

		t.Cleanup(func() {
			if err := realsandbox.DropHomesMarkers(t, deployment); err != nil {
				t.Errorf("%v", err)
			}
		})

		if provisioner, err = ceph.NewHomes(homes.cfg, deployment); err != nil {
			t.Fatalf("ceph.NewHomes: %v", err)
		}

		return attachers
	}

	// THE WORKSPACES REACH CLAUDE.AI AND GITHUB, the two the run's agent works with.
	s := newStack(t, overTheWire, withBackend(config.ProviderFirecracker, build), withWriteAccess(access),
		withScheduleSteering(schedulectl.WithPullRequests(mintedPulls{m: live})),
		withNodeHomes(nodeHomes), withConfigure(func(c *config.Config) {
			c.Server.Workspaces = &config.WorkspacesConfig{
				GoldenImages: []string{env.image}, MaxVCPU: 2, MaxMemory: 2 * config.GiB,
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{
					"api.anthropic.com", "claude.ai", "claude.com", "platform.claude.com",
					"github.com", "api.github.com", "codeload.github.com", "objects.githubusercontent.com"}}},
				Homes:     &config.HomesConfig{Backend: config.HomesCephFS, CephFS: &homes.cfg},
				Schedules: &config.WorkspaceSchedulesConfig{Timezone: "UTC", Grace: "15m"},
			}
		}))
	stop := s.run(t)
	defer stop()

	// A FAILED RUN KEEPS ITS GUESTS' LOGS, registered before the sign-out so it runs after it.
	t.Cleanup(func() {
		if !t.Failed() || current == nil {
			return
		}

		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		for i := len(computes) - 1; i >= 0; i-- {
			instance := provider.InstanceName(computes[i])

			in, found, err := current.Find(ctx, instance)
			if err != nil || !found || in == nil || !in.Running {
				t.Logf("diagnosis: %s is not running, or could not be read, so nothing of it is kept", instance)

				continue
			}

			sh, closeShell, err := openHomeShellErr(ctx, current, instance, time.Minute)
			if err != nil {
				t.Logf("diagnosis: no terminal could be opened in %s", instance)

				continue
			}

			out, status, err := sh.runErr(guestDiagnosis)
			if err != nil {
				closeShell()
				t.Logf("diagnosis of %s: its terminal's answer did not end (status %q)", instance, status)

				continue
			}

			t.Logf("diagnosis of %s, kept before its teardown:\n%s", instance, diagnosisLines(out))

			keepTranscripts(t, sh, instance)
			closeShell()
		}
	})

	// THE LOGIN MADE FOR THE RUN IS REVOKED BEFORE ANYTHING IS TORN DOWN, from the sign-in
	// workspace, which shares the home.
	t.Cleanup(func() {
		if !signedIn || signedOut || current == nil {
			return
		}

		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		signedOut = signOutFrom(t, ctx, current, []string{keeper}, computes)
	})

	ctl := s.scheduler.Workspaces()

	g, err := ctl.BuildGolden(t.Context(), alloc.GoldenBuildRequest{
		Scope: live.Repository, Image: env.image, VCPU: 2, Memory: 2 * config.GiB, RequestedBy: "e2e",
	}, workspacectl.DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	golden = g

	waitUntilWithin(t, 10*time.Minute, "golden "+g.ID+" to be published", func() bool {
		got, err := s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		golden = got

		return got.State == workspace.GoldenPublished
	})

	waitUntilWithin(t, time.Minute, "the node's fingerprint", func() bool {
		known, err := s.alloc.NodeFingerprints(t.Context(), golden.FingerprintKey())
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		return known[s.node] == golden.Evidence.Fingerprint
	})

	// THE OWNER SIGNS THEIR HOME IN ONCE, in a workspace of their own: what a scheduled run's
	// admission requires (a home proved mounted) and its agent's Remote Control needs.
	signIn, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: live.Writer, Organisation: live.Organisation,
		Repository: live.Repository, Name: "sched-signin", GoldenID: golden.ID, By: live.Writer, OwnerID: owner.User})
	if err != nil {
		t.Fatalf("Create the sign-in workspace: %v", err)
	}

	computes, volumes = append(computes, signIn.CurrentCompute), append(volumes, signIn.Volume)
	given[signIn.CurrentCompute], keeper = homeOwner, signIn.CurrentCompute

	waitUntilWithin(t, 5*time.Minute, "the sign-in workspace to run", func() bool {
		return workspaceIn(t, s, signIn.ID).State == workspace.StateRunning
	})

	shSignIn := openHomeShell(t, s.provider, provider.InstanceName(signIn.CurrentCompute))

	waitUntilWithin(t, 2*time.Minute, "the sign-in workspace's agent to run", func() bool {
		out, _ := shSignIn.run(t, "systemctl is-active billet-guest-coding-agent.service")

		return out == "active"
	})

	// REHEARSED, THE HOME IS MOUNTED AND NEVER SIGNED IN: what admission requires, and all.
	if !rehearse {
		signedIn = true
		t.Logf("SIGN IN with /login in the agent's session, wait for it to say you are signed in, then detach " +
			"(ctrl-b d). Nothing else is needed: the scheduled run works alone.")
		holdForLogin(t, s.provider, provider.InstanceName(signIn.CurrentCompute))

		signedInNow, _ := shSignIn.run(t, "sudo -u runner env CLAUDE_CONFIG_DIR=/var/lib/billet/home/claude "+
			"timeout 30 /usr/local/bin/claude auth status </dev/null >/dev/null 2>&1 && echo yes || echo no")
		t.Logf("MEASURED: after the hold the home is signed in: %s", signedInNow)

		if signedInNow != "yes" {
			t.Fatalf("the owner's home is not signed in after the hold; a scheduled run's agent could not start")
		}
	}

	// THE SCHEDULE, in auto so its agent works with nobody to approve it. It only commits on a
	// branch of its own: billet pushes the branch and opens the pull request (ADR-056).
	branch = "billet/" + nonce
	prompt := fmt.Sprintf("In this repository: create and switch to a branch named %s, add a file named %s.md "+
		"whose only line is %s, and commit it. Do not push and do not open a pull request: that is done for you "+
		"once you finish. When the commit is made, stop.", branch, nonce, nonce)

	if slots {
		realScheduleSlots(t, s, live, owner, prompt, nonce, &computes, &volumes, given, homeOwner)

		return
	}

	sched, err := s.alloc.CreateSchedule(t.Context(), alloc.ScheduleRequest{
		Owner: live.Writer, Organisation: live.Organisation, OwnerID: owner.User, OrganisationID: owner.Organisation,
		Repository: live.Repository, RepositoryID: owner.Repository, Name: "nightly", Prompt: prompt,
		Agent: schedule.AgentClaudeCode, PermissionMode: schedule.PermissionAuto, TimeLimit: 20 * time.Minute,
		End:      schedule.EndDestroy,
		Rule:     schedule.Rule{Interval: 1, Unit: schedule.UnitDay, Days: schedule.AllDays, At: 9 * 60},
		Timezone: "UTC", CreatedBy: live.Writer, By: cliHand,
	}, schedule.Quotas{Schedules: 10, ConcurrentRuns: 2, RunsPerDay: 24})
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	// FIRED NOW, as the owner's `billet ws schedule run` fires it: a slot's own firing is the
	// end-to-end suite's, at a pace a real run cannot wait out.
	run, err := s.alloc.RunNow(t.Context(), sched.ID, alloc.Firing{Grace: 15 * time.Minute, Homes: true,
		Quotas: schedule.Quotas{Schedules: 10, ConcurrentRuns: 2, RunsPerDay: 24}})
	if err != nil || run.State != schedule.RunFiring {
		t.Fatalf("fire the schedule: %+v, %v", run, err)
	}

	var started schedule.Run

	waitUntilWithin(t, 10*time.Minute, "the run's workspace to run", func() bool {
		got, err := s.alloc.ScheduleRun(t.Context(), run.ID)
		if err != nil {
			t.Fatalf("read the run: %v", err)
		}

		started = got

		if got.State == schedule.RunEnded {
			t.Fatalf("the run ended before its workspace ran: %s/%s", got.Outcome, got.Reason)
		}

		return got.State == schedule.RunRunning
	})

	computes, volumes = append(computes, started.ComputeID), append(volumes, workspaceIn(t, s, started.WorkspaceID).Volume)
	given[started.ComputeID] = homeOwner

	shRun := openHomeShell(t, s.provider, provider.InstanceName(started.ComputeID))
	enteredAt := time.Now()

	// WHAT THE REAL AGENT WAS STARTED WITH, judged in the guest from its one process's command
	// line, which never leaves it: the prompt last after "--", the mode, the conversation. THE
	// PANE RUNS `billet guest agent exec`, which starts Claude Code as its child and gives the
	// prompt to it alone (#1391), so the child's line is read, never the pane's own.
	argv, status := shRun.run(t, agentTmux+"list-panes -t "+agentPane+" -F '#{pane_pid}' | head -n 1 | "+
		"{ read -r pid && child=$(pgrep -o -P \"$pid\") && "+
		"tr '\\0' '\\n' </proc/$child/cmdline >/tmp/argv && n=$(wc -l </tmp/argv) && "+
		"last=$(tail -n 1 /tmp/argv) && dash=$(tail -n 2 /tmp/argv | head -n 1) && "+
		"printf 'args=%s dashdash-before-last=%s prompt-last=%s session-id=%s permission-mode=%s\\n' \"$n\" "+
		"\"$([ \"$dash\" = -- ] && echo yes || echo no)\" "+
		"\"$(grep -qF -- "+strconv.Quote(nonce)+" <<<\"$last\" && echo yes || echo no)\" "+
		"\"$(grep -qx -- --session-id /tmp/argv && echo yes || echo no)\" "+
		"\"$(grep -A1 -x -- --permission-mode /tmp/argv | tail -n 1)\"; rm -f /tmp/argv; }")
	t.Logf("MEASURED: the scheduled agent's command line (%s): %s", status, argv)

	// ITS MODE, NAMED (#1321), and its prompt last after "--": what the owner's agent works in.
	// Rehearsed, with no sign-in, the agent may have exited already, so it is only said.
	if !rehearse && (!strings.Contains(argv, "permission-mode=auto") ||
		!strings.Contains(argv, "dashdash-before-last=yes") || !strings.Contains(argv, "prompt-last=yes")) {
		t.Errorf("the scheduled agent's command line reads %q, want its prompt last after -- in auto", argv)
	}

	// WHAT ITS PANE SHOWS a moment in: a dialog its start stopped at says so at once.
	time.Sleep(20 * time.Second)

	if capturePane(t, shRun, "20s", nonce) {
		t.Fatal("the scheduled agent stopped at Claude Code's bypassPermissions dialog")
	}

	// finish records the agent's finish, rehearsed; again, if the attempt it was recorded under
	// was replaced before the plane read it.
	finish := func() {}
	finished := time.Now()

	// REHEARSED, THE AGENT'S PART: a commit on the run's branch, as the workspace's account, and
	// its finish, recorded as its Stop hook records it, under the attempt that runs now.
	if rehearse {
		checkout := "/work/" + live.Repository

		out, status := shRun.run(t, "sudo -u runner git -C "+checkout+" switch -q -c "+branch+" && printf '%s\n' "+
			nonce+" | sudo -u runner tee "+checkout+"/"+nonce+".md >/dev/null && sudo -u runner git -C "+checkout+
			" add "+nonce+".md && sudo -u runner git -C "+checkout+" commit -q -m "+strconv.Quote("billet rehearsal "+
			nonce)+" && sudo -u runner git -C "+checkout+" rev-parse HEAD")
		t.Logf("REHEARSAL: committed on %s (%s): %.12s", branch, status, out)

		finish = func() {
			out, status := shRun.run(t, "attempt=$(sudo cat /run/billet/agent-attempt) && printf '{\"session_id\":\"%s\","+
				"\"hook_event_name\":\"Stop\"}' "+started.Conversation+" | sudo -u runner env BILLET_AGENT_ATTEMPT=\"$attempt\" "+
				"BILLET_AGENT_CONVERSATION="+started.Conversation+" /usr/libexec/billet/billet guest agent report finished "+
				"&& echo recorded")
			t.Logf("REHEARSAL: the agent's finish (%s): %s", status, out)
		}

		finish()
	}

	var ended schedule.Run

	// ITS PANE KEPT EVERY HALF MINUTE WHILE IT RUNS, AND ONCE AS IT ENDS, so a stuck agent, or
	// one that finished without doing what it was asked, always says why.
	captured, last := time.Now(), false

	waitUntilWithin(t, 25*time.Minute, "the scheduled run to end", func() bool {
		got, err := s.alloc.ScheduleRun(t.Context(), run.ID)
		if err != nil {
			t.Fatalf("read the run: %v", err)
		}

		ended = got

		if got.State != schedule.RunRunning && !got.StartedAt.IsZero() && !last {
			last = true
			capturePane(t, shRun, "end", nonce)
		}

		if rehearse && got.State == schedule.RunRunning && time.Since(finished) >= 45*time.Second {
			finished = time.Now()
			finish()
		}

		if got.State == schedule.RunRunning && time.Since(captured) >= 30*time.Second {
			captured = time.Now()

			if capturePane(t, shRun, "t"+strconv.Itoa(int(time.Since(enteredAt).Seconds()))+"s", nonce) {
				t.Fatal("the scheduled agent stopped at Claude Code's bypassPermissions dialog")
			}
		}

		return got.State == schedule.RunEnded
	})

	opened = ended.PRNumber
	t.Logf("MEASURED: the run ended %s/%s, agent %q (%s), branch %q %s, published %q (%q) by %q, pull request %d "+
		"%s, removal %q", ended.Outcome, ended.Reason, ended.AgentState, ended.AgentEvent, ended.Branch,
		ended.BranchPushed, ended.Publish, ended.PublishDetail, ended.PRBy, ended.PRNumber, ended.PRURL, ended.Removal)

	if ended.Outcome != schedule.OutcomeFinished || ended.Branch != branch || ended.BranchPushed != schedule.Pushed ||
		ended.Publish != schedule.PublishOpened || ended.PRBy != schedule.PRByBillet || ended.PRNumber == 0 {
		t.Errorf("the run ended %+v; want finished on its agent's word, its branch %s pushed and its pull request "+
			"opened by billet", ended, branch)
	}

	confirmOpened(t, live, ended, branch)

	if ended.Removal != schedule.RemovalRequested && ended.Removal != schedule.RemovalRemoved &&
		ended.Removal != schedule.RemovalRefused {
		t.Errorf("the run's workspace's removal is %q, want its guarded removal asked", ended.Removal)
	}
}

// realScheduleSlots is #1749's part of realScheduledRun: three schedules sharing a rule at the next
// half hour at least five minutes away, fired by the schedule controller, never RunNow but for the
// one held open over the slot, fired four minutes before it. Every workspace any of their runs made
// is added to computes and volumes, which the caller's cleanup settles, as soon as it is seen and
// again by a sweep on the way out, however the test ends.
func realScheduleSlots(t *testing.T, s *stack, live mintedTokens, owner alloc.ProvedOwner, prompt, nonce string,
	computes, volumes *[]string, given map[string]agentauth.Owner, homeOwner agentauth.Owner,
) {
	t.Helper()

	ctx := t.Context()
	quotas := schedule.Quotas{Schedules: 10, ConcurrentRuns: 3, RunsPerDay: 24}

	// THE NEXT HALF HOUR AT LEAST FIVE MINUTES AWAY, as a rule names it in the deployment's timezone.
	slot := time.Now().UTC().Truncate(30 * time.Minute).Add(30 * time.Minute)
	if time.Until(slot) < 5*time.Minute {
		slot = slot.Add(30 * time.Minute)
	}

	rule := schedule.Rule{Interval: 1, Unit: schedule.UnitDay, Days: schedule.AllDays,
		At: slot.Hour()*60 + slot.Minute()}

	var made []schedule.Schedule

	// EVERY WORKSPACE A RUN MADE IS SETTLED, kept once, as soon as it is seen and by the sweep below.
	kept := map[string]bool{}
	keep := func(workspaceID string) {
		t.Helper()

		if workspaceID == "" || kept[workspaceID] {
			return
		}

		ws := workspaceIn(t, s, workspaceID)
		if ws.CurrentCompute == "" {
			return
		}

		kept[workspaceID] = true
		*computes = append(*computes, ws.CurrentCompute)
		*volumes = append(*volumes, ws.Volume)
		given[ws.CurrentCompute] = homeOwner
	}

	defer func() {
		for i := range made {
			runs, err := s.alloc.ScheduleRuns(context.WithoutCancel(ctx), made[i].ID, 20)
			if err != nil {
				t.Errorf("cleanup: read schedule %s's runs: %v", made[i].Name, err)

				continue
			}

			for j := range runs {
				keep(runs[j].WorkspaceID)
			}
		}
	}()

	create := func(name string, paused bool) schedule.Schedule {
		t.Helper()

		sc, err := s.alloc.CreateSchedule(ctx, alloc.ScheduleRequest{
			Owner: live.Writer, Organisation: live.Organisation, OwnerID: owner.User,
			OrganisationID: owner.Organisation, Repository: live.Repository, RepositoryID: owner.Repository,
			Name: name, Prompt: prompt, Agent: schedule.AgentClaudeCode, PermissionMode: schedule.PermissionAuto,
			TimeLimit: 20 * time.Minute, End: schedule.EndDestroy, Rule: rule, Timezone: "UTC", Paused: paused,
			CreatedBy: live.Writer, By: cliHand,
		}, quotas)
		if err != nil {
			t.Fatalf("CreateSchedule %s: %v", name, err)
		}

		made = append(made, sc)

		if !sc.NextSlot.Equal(slot) {
			t.Fatalf("schedule %s's next slot is %s, want the planned %s", name, sc.NextSlot, slot)
		}

		return sc
	}

	planned := create("planned", false)
	paused := create("paused", true)
	overlapped := create("overlapped", false)

	t.Logf("MEASURED: three schedules made at %s for the slot %s (%s away), nonce %s",
		time.Now().UTC().Format(time.RFC3339), slot.Format(time.RFC3339), time.Until(slot).Round(time.Second), nonce)

	// HELD OPEN OVER THE SLOT: the third schedule's run, asked by its owner's hand four minutes before
	// it, so it is open when the slot falls (a run is open from the moment it is recorded), well inside
	// the window its agent has to take its prompt, which with nobody signed in it never does.
	if wait := time.Until(slot.Add(-4 * time.Minute)); wait > 0 {
		t.Logf("waiting %s to fire the held run four minutes before the slot", wait.Round(time.Second))

		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(wait):
		}
	}

	held, err := s.alloc.RunNow(ctx, overlapped.ID, alloc.Firing{Grace: 15 * time.Minute, Homes: true, Quotas: quotas})
	if err != nil || held.State != schedule.RunFiring || !held.Manual {
		t.Fatalf("fire the held run: %+v, %v", held, err)
	}

	t.Logf("MEASURED: the held run fired by hand at %s, %s before the slot", held.CreatedAt.UTC().Format(time.RFC3339),
		slot.Sub(held.CreatedAt).Round(time.Second))

	runOf := func(id string) schedule.Run {
		t.Helper()

		got, err := s.alloc.ScheduleRun(ctx, id)
		if err != nil {
			t.Fatalf("read run %s: %v", id, err)
		}

		keep(got.WorkspaceID)

		return got
	}

	// THE SLOT FIRES: THE PLANNED SCHEDULE'S RUN, AND THE OVERLAPPED SCHEDULE'S SKIPPED, in one pass.
	var fired, skipped schedule.Run

	waitUntilWithin(t, time.Until(slot)+10*time.Minute, "the slot to fire both due schedules", func() bool {
		runs, err := s.alloc.ScheduleRuns(ctx, planned.ID, 10)
		if err != nil {
			t.Fatalf("read the planned schedule's runs: %v", err)
		}

		over, err := s.alloc.ScheduleRuns(ctx, overlapped.ID, 10)
		if err != nil {
			t.Fatalf("read the overlapped schedule's runs: %v", err)
		}

		for i := range over {
			keep(over[i].WorkspaceID)

			if !over[i].Manual {
				skipped = over[i]
			}
		}

		if len(runs) > 0 {
			fired = runs[0]
		}

		return fired.ID != "" && skipped.ID != ""
	})

	t.Logf("MEASURED: the slot %s fired the planned run at %s and recorded the overlapped one at %s (seen %s "+
		"after the slot)", slot.Format(time.RFC3339), fired.CreatedAt.UTC().Format(time.RFC3339),
		skipped.CreatedAt.UTC().Format(time.RFC3339), time.Since(slot).Round(time.Second))
	t.Logf("MEASURED: the planned run %+v", fired)
	t.Logf("MEASURED: the overlapped slot's run %+v", skipped)

	if !fired.Slot.Equal(slot) || fired.Manual || fired.State == schedule.RunEnded {
		t.Errorf("the planned slot fired %+v; want a run of the slot %s, not asked by hand, admitted", fired, slot)
	}

	if !skipped.Slot.Equal(slot) || skipped.State != schedule.RunEnded || skipped.Outcome != schedule.OutcomeSkipped ||
		skipped.Reason != schedule.ReasonOverlap || skipped.WorkspaceID != "" {
		t.Errorf("the overlapped slot was recorded %+v; want its slot %s skipped for the overlap, with no workspace",
			skipped, slot)
	}

	// THE HELD RUN WAS OPEN WHEN THE SKIP WAS RECORDED, and is the overlapped schedule's only workspace.
	if h := runOf(held.ID); !h.EndedAt.IsZero() && h.EndedAt.Before(skipped.CreatedAt) {
		t.Errorf("the held run ended at %s, before the overlapped slot was recorded at %s", h.EndedAt, skipped.CreatedAt)
	}

	over, err := s.alloc.ScheduleRuns(ctx, overlapped.ID, 10)
	if err != nil {
		t.Fatal(err)
	}

	for i := range over {
		if over[i].ID != held.ID && over[i].WorkspaceID != "" {
			t.Errorf("the overlapped schedule has another run with a workspace: %+v", over[i])
		}
	}

	// THE PAUSED SCHEDULE FIRED NOTHING.
	if pausedRuns, err := s.alloc.ScheduleRuns(ctx, paused.ID, 10); err != nil || len(pausedRuns) != 0 {
		t.Errorf("the paused schedule has %d runs (%v), want none: %+v", len(pausedRuns), err, pausedRuns)
	}

	// THE PLANNED RUN'S WORKSPACE RUNS, CREATED WITH ITS PROMPT, as the ledger records the task it was
	// made with; and its agent's command line, read while it lives, says so too.
	waitUntilWithin(t, 10*time.Minute, "the planned run's workspace to run", func() bool {
		got := runOf(fired.ID)
		if got.State == schedule.RunEnded {
			t.Fatalf("the planned run ended before its workspace ran: %s/%s", got.Outcome, got.Reason)
		}

		fired = got

		return got.State == schedule.RunRunning
	})

	task, mode, found, err := s.alloc.WorkspaceTask(ctx, fired.WorkspaceID)
	if err != nil || !found || task != prompt || mode != schedule.PermissionAuto {
		t.Errorf("the planned run's workspace was made with the task %q in %q (found %t, %v), want its prompt in auto",
			task, mode, found, err)
	}

	sh := openHomeShell(t, s.provider, provider.InstanceName(fired.ComputeID))

	argv, status := sh.run(t, agentTmux+"list-panes -t "+agentPane+" -F '#{pane_pid}' | head -n 1 | "+
		"{ read -r pid && child=$(pgrep -o -P \"$pid\") && tr '\\0' '\\n' </proc/$child/cmdline >/tmp/argv && "+
		"printf 'prompt-last=%s permission-mode=%s\\n' "+
		"\"$(tail -n 1 /tmp/argv | grep -qF -- "+strconv.Quote(nonce)+" && echo yes || echo no)\" "+
		"\"$(grep -A1 -x -- --permission-mode /tmp/argv | tail -n 1)\" && rm -f /tmp/argv || echo child=absent; }")
	t.Logf("MEASURED: the planned run's agent's command line (%s): %s", status, argv)

	if !strings.Contains(argv, "prompt-last=yes") && !strings.Contains(argv, "child=absent") {
		t.Errorf("the planned run's agent's command line reads %q, want its prompt last, or no agent left to read", argv)
	}
}
