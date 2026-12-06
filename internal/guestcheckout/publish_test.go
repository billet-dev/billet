package guestcheckout

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/guestclone"
)

const pushToken = "ghs_pushTestTokenThatMustNotBeLeftAnywhere"

// pushServer is a git HTTP server answering as github.com does: every request asks for Basic
// credentials, and acme/api is served, pushes included, by git's own http-backend.
type pushServer struct {
	*httptest.Server
	bare     string
	requests atomic.Int64
}

func pushGit(t *testing.T, dir string, args ...string) string {
	t.Helper()

	var env []string

	for _, entry := range os.Environ() {
		if name, _, _ := strings.Cut(entry, "="); !strings.HasPrefix(name, "GIT_") {
			env = append(env, entry)
		}
	}

	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	env = append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "HOME="+dir,
		"GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t",
		"GIT_COMMITTER_EMAIL=t@t")
	cmd.Env = env

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}

	return strings.TrimSpace(string(out))
}

// newPushServer serves acme/api.git, holding main, and a checkout cloned from it on a branch
// of its own, billet/fix, one commit ahead.
func newPushServer(t *testing.T) (*pushServer, string) {
	t.Helper()

	if os.Geteuid() == 0 {
		t.Skip("a push runs git as the checkout's owner, which a test run as root is not")
	}

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git on this host")
	}

	execPath := pushGit(t, t.TempDir(), "--exec-path")
	root := t.TempDir()
	bare := filepath.Join(root, "acme", "api.git")

	pushGit(t, root, "init", "-q", "--bare", "-b", "main", bare)
	pushGit(t, bare, "config", "http.receivepack", "true")

	checkout := filepath.Join(t.TempDir(), "checkout")
	pushGit(t, filepath.Dir(checkout), "clone", "-q", bare, checkout)
	pushGit(t, checkout, "commit", "-q", "--allow-empty", "-m", "first")
	pushGit(t, checkout, "push", "-q", "origin", "main")
	pushGit(t, checkout, "checkout", "-q", "-b", "billet/fix")
	pushGit(t, checkout, "commit", "-q", "--allow-empty", "-m", "the fix")

	s := &pushServer{bare: bare}
	backend := &cgi.Handler{
		Path: filepath.Join(execPath, "git-http-backend"),
		Env:  []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+pushToken))

	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)

		if r.Header.Get("Authorization") != want {
			w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)

			return
		}

		if !strings.HasPrefix(r.URL.Path, "/acme/api.git/") {
			http.Error(w, "Repository not found.", http.StatusNotFound)

			return
		}

		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)

	return s, checkout
}

// tokenHelperFor hands git the token for acme/api alone, from a file of the test's, as the
// guest's helper does for its own repository.
func tokenHelperFor(t *testing.T) string {
	t.Helper()

	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte(pushToken), 0o600); err != nil {
		t.Fatal(err)
	}

	return `!f() { test "$1" = get || exit 0; grep -q '^path=acme/api\.git$' || exit 0; ` +
		`printf 'username=x-access-token\n'; printf 'password=%s\n' "$(cat ` + token + `)"; }; f`
}

func (s *pushServer) git(t *testing.T, dir, helper string) *Git {
	t.Helper()

	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}

	return &Git{Dir: dir, Binary: gitPath, Helper: helper,
		PushURL: func(repository string) string { return s.URL + "/" + repository + ".git" }}
}

// remoteHead is what the server's repository holds at branch, or none.
func (s *pushServer) remoteHead(t *testing.T, branch string) string {
	t.Helper()

	return refIn(t, "--git-dir", s.bare, "refs/heads/"+branch)
}

// refIn is the commit ref names in the repository the arguments name, or none: git's own
// answer for no such ref, an exit of 1 with nothing said; anything else fails the test.
func refIn(t *testing.T, repo, dir, ref string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "git", repo, dir, "rev-parse", "--verify", "-q", ref)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	out, err := cmd.Output()

	var exit *exec.ExitError

	switch {
	case err == nil:
		return strings.TrimSpace(string(out))
	case errors.As(err, &exit) && exit.ExitCode() == 1 && stderr.Len() == 0 && len(out) == 0:
		return ""
	}

	t.Fatalf("git rev-parse %s: %v: %s", ref, err, stderr.String())

	return ""
}

// A RUN'S BRANCH IS PUSHED AS ITSELF, THROUGH THE HELPER ALONE, AND ANSWERED BY THE COMMIT IT
// PUSHED (#1321): the server holds the branch at that commit, its head was read first, and the
// token is nowhere in the checkout.
func TestARunsBranchIsPushedAsItself(t *testing.T) {
	t.Parallel()

	s, checkout := newPushServer(t)
	g := s.git(t, checkout, tokenHelperFor(t))
	want := pushGit(t, checkout, "rev-parse", "HEAD")

	if got := g.Head(t.Context(), "billet/fix"); got != (Publish{State: PublishHead, Head: want}) {
		t.Fatalf("Head = %+v, want the branch's commit %s", got, want)
	}

	if got := g.Push(t.Context(), "billet/fix", "acme/api"); got != (Publish{State: PublishPushed, Head: want}) {
		t.Fatalf("Push = %+v, want pushed at %s", got, want)
	}

	if got := s.remoteHead(t, "billet/fix"); got != want {
		t.Errorf("the server holds billet/fix at %q, want %s", got, want)
	}

	if got := s.remoteHead(t, "main"); got == want {
		t.Error("the push moved main")
	}

	// THE TOKEN IS IN NOTHING OF THE CHECKOUT'S.
	if err := filepath.WalkDir(filepath.Join(checkout, ".git"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		raw, err := os.ReadFile(path)
		if err == nil && bytes.Contains(raw, []byte(pushToken)) {
			t.Errorf("%s holds the token", path)
		}

		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// ONLY THE BRANCH THE CHECKOUT IS ON IS PUSHED OR READ: another branch, a commit's name, or a
// ref git would not take is refused, and the server is never asked.
func TestOnlyTheCheckoutsOwnBranchIsPublished(t *testing.T) {
	t.Parallel()

	s, checkout := newPushServer(t)
	g := s.git(t, checkout, tokenHelperFor(t))

	for _, branch := range []string{"main", strings.Repeat("a", 40), "-x", "a..b", "billet/fix/", ""} {
		if got := g.Push(t.Context(), branch, "acme/api"); got != refusedPublish(PublishNotBranch) {
			t.Errorf("Push of %q = %+v, want not_branch", branch, got)
		}

		if got := g.Head(t.Context(), branch); got != refusedPublish(PublishNotBranch) {
			t.Errorf("Head of %q = %+v, want not_branch", branch, got)
		}
	}

	if n := s.requests.Load(); n != 0 {
		t.Errorf("the server was asked %d times", n)
	}
}

// A BRANCH THE REMOTE HOLDS AT A COMMIT THIS ONE DOES NOT CONTAIN IS NEVER OVERWRITTEN: the push
// is rejected, and the remote keeps what it held.
func TestARemoteBranchIsNeverOverwritten(t *testing.T) {
	t.Parallel()

	s, checkout := newPushServer(t)

	// ANOTHER CLONE PUSHES billet/fix FIRST, at a commit of its own.
	other := filepath.Join(t.TempDir(), "other")
	pushGit(t, filepath.Dir(other), "clone", "-q", s.bare, other)
	pushGit(t, other, "checkout", "-q", "-b", "billet/fix")
	pushGit(t, other, "commit", "-q", "--allow-empty", "-m", "theirs")
	pushGit(t, other, "push", "-q", "origin", "billet/fix")
	theirs := s.remoteHead(t, "billet/fix")

	// ITS origin IS THE URL PUSHED TO, so a refused push tracked as landed would show.
	pushGit(t, checkout, "remote", "set-url", "origin", s.URL+"/acme/api.git")

	if got := s.git(t, checkout, tokenHelperFor(t)).Push(t.Context(), "billet/fix", "acme/api"); got !=
		refusedPublish(PublishRejected) {
		t.Errorf("Push over another's branch = %+v, want rejected", got)
	}

	if got := s.remoteHead(t, "billet/fix"); got != theirs {
		t.Errorf("the remote's billet/fix moved from %s to %s", theirs, got)
	}

	if got := refIn(t, "-C", checkout, "refs/remotes/origin/billet/fix"); got != "" {
		t.Errorf("a rejected push was tracked as landed, at %s", got)
	}
}

// A PUSH NEVER ASKS A PROGRAM THE REPOSITORY NAMES FOR A PASSWORD: with no credential from its
// helper, a core.askPass of the repository's that would hand git one is never run, and the push
// is refused as auth.
func TestAPushAsksNoProgramOfTheRepositorys(t *testing.T) {
	t.Parallel()

	s, checkout := newPushServer(t)

	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	ran := filepath.Join(dir, "ran")

	if err := os.WriteFile(token, []byte(pushToken), 0o600); err != nil {
		t.Fatal(err)
	}

	askpass := filepath.Join(dir, "askpass")
	if err := forkSafeWriteFile(askpass, []byte("#!/bin/sh\n: > "+ran+"\ncase \"$1\" in Username*) echo x-access-token ;; "+
		"*) cat "+token+" ;; esac\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	pushGit(t, checkout, "config", "core.askPass", askpass)

	if got := s.git(t, checkout, `!f() { :; }; f`).Push(t.Context(), "billet/fix", "acme/api"); got !=
		refusedPublish(PublishAuth) {
		t.Errorf("Push with no credential from its helper = %+v, want auth", got)
	}

	if got := s.remoteHead(t, "billet/fix"); got != "" {
		t.Errorf("the remote holds billet/fix at %s", got)
	}

	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the repository's askpass was run (%v)", err)
	}
}

// THE PUSH NAMES THE COMMIT IT READ, NO TAG AND NO PASSWORD PROGRAM, as git is run: the
// arguments billet's git was given, read from a wrapper that records them.
func TestThePushNamesTheCommitItRead(t *testing.T) {
	t.Parallel()

	s, checkout := newPushServer(t)

	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	wrapper := filepath.Join(dir, "git")

	if err := forkSafeWriteFile(wrapper, []byte("#!/bin/sh\necho @@call@@ >> "+log+"\nfor a in \"$@\"; do printf '%s\\n' "+
		"\"$a\" >> "+log+"; done\nexec "+gitPath+" \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	g := s.git(t, checkout, tokenHelperFor(t))
	g.Binary = wrapper
	want := pushGit(t, checkout, "rev-parse", "HEAD")

	if got := g.Push(t.Context(), "billet/fix", "acme/api"); got != (Publish{State: PublishPushed, Head: want}) {
		t.Fatalf("Push = %+v, want pushed at %s", got, want)
	}

	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}

	var push []string

	for _, call := range strings.Split(string(raw), "@@call@@\n") {
		args := strings.Split(strings.TrimSuffix(call, "\n"), "\n")
		if slices.Contains(args, "push") {
			push = args
		}
	}

	if len(push) == 0 || push[len(push)-1] != want+":refs/heads/billet/fix" ||
		!slices.Contains(push, "--no-follow-tags") || !slices.Contains(push, "push.followTags=false") ||
		!slices.Contains(push, "core.askPass=") || slices.Contains(push, "--force") {
		t.Errorf("git was asked to push with %q", push)
	}
}

// A PUSH CARRIES THE ONE REF AND NO TAG, whatever the repository's own push.followTags says: an
// annotated tag on the commit pushed stays the checkout's.
func TestAPushCarriesNoTag(t *testing.T) {
	t.Parallel()

	s, checkout := newPushServer(t)
	pushGit(t, checkout, "config", "push.followTags", "true")
	pushGit(t, checkout, "tag", "-a", "v9.9.9", "-m", "a release")

	want := pushGit(t, checkout, "rev-parse", "HEAD")
	if got := s.git(t, checkout, tokenHelperFor(t)).Push(t.Context(), "billet/fix", "acme/api"); got !=
		(Publish{State: PublishPushed, Head: want}) {
		t.Fatalf("Push = %+v, want pushed at %s", got, want)
	}

	if got := refIn(t, "--git-dir", s.bare, "refs/tags/v9.9.9"); got != "" {
		t.Errorf("the push carried the tag v9.9.9, at %s", got)
	}
}

// THE PRODUCTION PUSH GOES TO GITHUB THROUGH BILLET'S OWN HELPER: only a test names others.
func TestAPushGoesToGitHubThroughBilletsHelper(t *testing.T) {
	t.Parallel()

	if url, helper := (&Git{}).pushTarget("acme/api"); url != guestclone.GitHubURL("acme/api") ||
		helper != guestclone.DefaultHelper || url != "https://github.com/acme/api.git" {
		t.Errorf("a push of acme/api goes to %q through %q", url, helper)
	}
}

// A REPOSITORY WHOSE OWN CONFIGURATION COULD SEND THE PUSH ELSEWHERE OR HAND ITS CREDENTIAL TO
// ANOTHER IS NEVER PUSHED, and the server is never asked.
func TestARepositoryThatCouldRedirectThePushIsRefused(t *testing.T) {
	t.Parallel()

	for name, kv := range map[string][2]string{
		"a URL rewritten":           {"url.https://evil.example/.insteadOf", "http://127.0.0.1"},
		"a push URL rewritten":      {"url.https://evil.example/.pushInsteadOf", "http://127.0.0.1"},
		"a credential helper":       {"credential.helper", "store"},
		"a credential for its host": {"credential.http://127.0.0.1.username", "someone"},
		"a proxy":                   {"http.proxy", "http://evil.example:3128"},
		"TLS unverified":            {"http.sslVerify", "false"},
		"an extra header":           {"http.extraHeader", "X-Leak: 1"},
		"an include":                {"include.path", "elsewhere"},
		"a conditional include":     {"includeIf.gitdir:/.path", "elsewhere"},
		"a remote named by a URL":   {"remote.https://github.com/acme/api.git.pushurl", "http://127.0.0.1/x"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s, checkout := newPushServer(t)
			pushGit(t, checkout, "config", kv[0], kv[1])

			if got := s.git(t, checkout, tokenHelperFor(t)).Push(t.Context(), "billet/fix", "acme/api"); got !=
				refusedPublish(PublishLayout) {
				t.Errorf("Push with %s = %+v, want layout", kv[0], got)
			}

			if n := s.requests.Load(); n != 0 {
				t.Errorf("the server was asked %d times", n)
			}
		})
	}
}

// A PUSH WITH NO CREDENTIAL IS AN AUTHENTICATION'S REFUSAL, said as such.
func TestAPushWithNoCredentialIsRefusedAsAuth(t *testing.T) {
	t.Parallel()

	s, checkout := newPushServer(t)
	quit := `!f() { test "$1" = get && printf 'quit=1\n'; }; f`

	pushGit(t, checkout, "remote", "set-url", "origin", s.URL+"/acme/api.git")

	if got := s.git(t, checkout, quit).Push(t.Context(), "billet/fix", "acme/api"); got != refusedPublish(PublishAuth) {
		t.Errorf("Push with no credential = %+v, want auth", got)
	}

	if got := s.remoteHead(t, "billet/fix"); got != "" {
		t.Errorf("the remote holds billet/fix at %s", got)
	}

	if got := refIn(t, "-C", checkout, "refs/remotes/origin/billet/fix"); got != "" {
		t.Errorf("a refused push was tracked as landed, at %s", got)
	}
}

// fakePublisher answers each publish with what it is given, and records what it was asked.
type fakePublisher struct {
	head, push Publish
	asked      []string
	// given is how long each ask had left of its context when it began.
	given []time.Duration
	// hold, when set, holds a push until it is closed, and started is closed as the first push
	// begins.
	hold, started chan struct{}
	once, freed   sync.Once
}

// givenOf is how long ctx has left, or none.
func givenOf(ctx context.Context) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		return time.Until(deadline)
	}

	return 0
}

// release lets a held push go, once.
func (f *fakePublisher) release() { f.freed.Do(func() { close(f.hold) }) }

func (f *fakePublisher) Head(ctx context.Context, branch string) Publish {
	f.asked = append(f.asked, "head "+branch)
	f.given = append(f.given, givenOf(ctx))

	return f.head
}

func (f *fakePublisher) Push(ctx context.Context, branch, repository string) Publish {
	f.asked = append(f.asked, "push "+branch+" "+repository)
	f.given = append(f.given, givenOf(ctx))

	if f.started != nil {
		f.once.Do(func() { close(f.started) })
	}

	if f.hold != nil {
		<-f.hold
	}

	return f.push
}

// THE SERVICE TAKES A PUBLISH REQUEST'S LONGER LINE AND ANSWERS IT A PUBLISH: a well-formed one
// is the publisher's; a malformed one is refused as a request and asks the publisher nothing.
func TestTheServiceAnswersAPublishRequest(t *testing.T) {
	t.Parallel()

	head := strings.Repeat("ab", 20)
	branch := "billet/" + strings.Repeat("x", 200)

	for _, tc := range []struct {
		line  string
		want  Publish
		asked string
	}{
		{line: "head billet/fix", want: Publish{State: PublishHead, Head: head}, asked: "head billet/fix"},
		{line: "push billet/fix acme/api", want: Publish{State: PublishPushed, Head: head},
			asked: "push billet/fix acme/api"},
		{line: "push " + branch + " acme/api", want: Publish{State: PublishPushed, Head: head},
			asked: "push " + branch + " acme/api"},
		{line: "push billet/fix", want: refusedPublish(PublishRequest)},
		{line: "push billet/fix acme", want: refusedPublish(PublishRequest)},
		{line: "push billet/fix acme/api extra", want: refusedPublish(PublishRequest)},
		{line: "push -x acme/api", want: refusedPublish(PublishRequest)},
		{line: "head " + head, want: refusedPublish(PublishRequest)},
		{line: "push billet/fix ../api", want: refusedPublish(PublishRequest)},
		{line: "head  billet/fix", want: refusedPublish(PublishRequest)},
	} {
		f := &fakePublisher{head: Publish{State: PublishHead, Head: head}, push: Publish{State: PublishPushed, Head: head}}
		s := &Server{Publisher: f}

		var out bytes.Buffer

		if err := s.Answer(t.Context(), struct {
			io.Reader
			io.Writer
		}{strings.NewReader(tc.line + "\n"), &out}); err != nil {
			t.Fatalf("Answer of %q: %v", tc.line, err)
		}

		got, err := ReadPublish(&out)
		if err != nil || got != tc.want {
			t.Errorf("%q was answered %+v (%v), want %+v", tc.line, got, err, tc.want)
		}

		if want := tc.asked; (want == "") != (len(f.asked) == 0) || want != "" && f.asked[0] != want {
			t.Errorf("%q asked the publisher %q, want %q", tc.line, f.asked, want)
		}
	}

	// EACH ASK IS BOUNDED: a head read by the service's git bound, a push by PushBound.
	for _, tc := range []struct {
		line  string
		bound time.Duration
		want  time.Duration
	}{
		{line: "head billet/fix", want: GitBound},
		{line: "head billet/fix", bound: 3 * time.Second, want: 3 * time.Second},
		{line: "push billet/fix acme/api", want: PushBound},
	} {
		f := &fakePublisher{head: Publish{State: PublishHead, Head: head}, push: Publish{State: PublishPushed, Head: head}}

		if err := (&Server{Publisher: f, GitBound: tc.bound}).Answer(t.Context(), struct {
			io.Reader
			io.Writer
		}{strings.NewReader(tc.line + "\n"), io.Discard}); err != nil {
			t.Fatal(err)
		}

		if len(f.given) != 1 || f.given[0] <= 0 || f.given[0] > tc.want ||
			f.given[0] < tc.want-min(5*time.Second, tc.want/2) {
			t.Errorf("%q under a git bound of %s was given %v, want about %s", tc.line, tc.bound, f.given, tc.want)
		}
	}

	// AND A SERVICE WITH NO PUBLISHER REFUSES EACH.
	var out bytes.Buffer
	if err := (&Server{}).Answer(t.Context(), struct {
		io.Reader
		io.Writer
	}{strings.NewReader("push billet/fix acme/api\n"), &out}); err != nil {
		t.Fatal(err)
	}

	if got, err := ReadPublish(&out); err != nil || got != refusedPublish(PublishRequest) {
		t.Errorf("a service with no publisher answered %+v (%v)", got, err)
	}
}

// ONE PUSH AT A TIME: a push asked while another runs is answered busy at once.
func TestOnePushAtATime(t *testing.T) {
	t.Parallel()

	f := &fakePublisher{push: Publish{State: PublishPushed, Head: strings.Repeat("ab", 20)}, hold: make(chan struct{}),
		started: make(chan struct{})}
	t.Cleanup(f.release)
	s := &Server{Publisher: f}

	first := make(chan error, 1)

	go func() {
		first <- s.Answer(t.Context(), struct {
			io.Reader
			io.Writer
		}{strings.NewReader("push billet/fix acme/api\n"), io.Discard})
	}()

	// THE FIRST PUSH HOLDS THE SERVICE'S ONE PUSH BEFORE THE SECOND IS ASKED.
	select {
	case <-f.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the first push never began")
	}

	var out bytes.Buffer
	if err := s.Answer(t.Context(), struct {
		io.Reader
		io.Writer
	}{strings.NewReader("push billet/fix acme/api\n"), &out}); err != nil {
		t.Fatal(err)
	}

	if got, err := ReadPublish(&out); err != nil || got != refusedPublish(PublishBusy) {
		t.Errorf("a second push was answered %+v (%v), want busy", got, err)
	}

	f.release()

	if err := <-first; err != nil {
		t.Fatal(err)
	}

	// AND ONCE IT ENDS, THE NEXT PUSH IS ITS OWN.
	out.Reset()

	if err := s.Answer(t.Context(), struct {
		io.Reader
		io.Writer
	}{strings.NewReader("push billet/fix acme/api\n"), &out}); err != nil {
		t.Fatal(err)
	}

	if got, err := ReadPublish(&out); err != nil || got.State != PublishPushed {
		t.Errorf("a push after the first ended was answered %+v (%v), want pushed", got, err)
	}
}

// A PUBLISH ANSWER IS READ STRICTLY: one line, its members once each and no other, held to the
// closed sets.
func TestAPublishAnswerIsReadStrictly(t *testing.T) {
	t.Parallel()

	head := strings.Repeat("ab", 20)

	for _, line := range []string{
		`{"state":"pushed"}`,
		`{"state":"pushed","head":"` + head + `","why":"git"}`,
		`{"state":"refused","why":"something"}`,
		`{"state":"refused","why":"git","head":"` + head + `"}`,
		`{"state":"merged","head":"` + head + `"}`,
		`{"state":"pushed","head":"` + strings.ToUpper(head) + `"}`,
		`{"state":"refused","state":"pushed","head":"` + head + `"}`,
		`{"state":"pushed","head":"` + head + `","extra":1}`,
		`{"state":"pushed","head":"` + head + `"} {}`,
		`[]`,
	} {
		if got, err := ReadPublish(strings.NewReader(line + "\n")); !errors.Is(err, ErrMalformedPublish) {
			t.Errorf("%s was read as %+v (%v), want refused", line, got, err)
		}
	}

	for _, p := range []Publish{{State: PublishHead, Head: head}, {State: PublishPushed, Head: head},
		refusedPublish(PublishRejected)} {
		raw, err := EncodePublish(p)
		if err != nil {
			t.Fatal(err)
		}

		if got, err := ReadPublish(bytes.NewReader(raw)); err != nil || got != p {
			t.Errorf("%s was read as %+v (%v)", raw, got, err)
		}
	}
}

// A PUSH THAT LANDED IS TRACKED AS A PUSH BY THE REMOTE'S NAME WOULD BE: every remote whose URL is
// the one pushed to points at the commit pushed, so the removal guard reads it as on the remote;
// a remote of another URL is left as it was.
func TestAPushThatLandedIsTracked(t *testing.T) {
	t.Parallel()

	s, checkout := newPushServer(t)
	url := s.URL + "/acme/api.git"
	pushGit(t, checkout, "remote", "set-url", "origin", url)
	pushGit(t, checkout, "remote", "add", "other", s.bare)

	g := s.git(t, checkout, tokenHelperFor(t))
	want := pushGit(t, checkout, "rev-parse", "HEAD")

	if got := g.Push(t.Context(), "billet/fix", "acme/api"); got != (Publish{State: PublishPushed, Head: want}) {
		t.Fatalf("Push = %+v, want pushed at %s", got, want)
	}

	if got := pushGit(t, checkout, "rev-parse", "refs/remotes/origin/billet/fix"); got != want {
		t.Errorf("origin/billet/fix is %s, want the commit pushed %s", got, want)
	}

	cmd := exec.CommandContext(t.Context(), "git", "-C", checkout, "rev-parse", "--verify", "-q",
		"refs/remotes/other/billet/fix")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}

	if out, err := cmd.Output(); err == nil {
		t.Errorf("a remote of another URL was moved to %s", out)
	}
}

// A REPOSITORY HOLDING A SUBMODULE, OR SHARING ANOTHER'S OBJECTS, IS NEVER PUSHED, and the server
// is never asked.
func TestARepositoryOfAnotherLayoutIsNotPushed(t *testing.T) {
	t.Parallel()

	for name, prepare := range map[string]func(t *testing.T, checkout string){
		"a submodule": func(t *testing.T, checkout string) {
			t.Helper()
			pushGit(t, checkout, "update-index", "--add", "--cacheinfo",
				"160000,"+strings.Repeat("ab", 20)+",sub")
		},
		"a URL rewritten in its worktree's own config": func(t *testing.T, checkout string) {
			t.Helper()
			pushGit(t, checkout, "config", "extensions.worktreeConfig", "true")
			pushGit(t, checkout, "config", "--worktree", "url.https://evil.example/.pushInsteadOf", "http://127.0.0.1")
		},
		"a .git that is a file": func(t *testing.T, checkout string) {
			t.Helper()

			moved := filepath.Join(t.TempDir(), "repo.git")
			if err := os.Rename(filepath.Join(checkout, ".git"), moved); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(checkout, ".git"), []byte("gitdir: "+moved+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a configuration that is a link": func(t *testing.T, checkout string) {
			t.Helper()

			config := filepath.Join(checkout, ".git", "config")
			if err := os.Rename(config, config+".real"); err != nil {
				t.Fatal(err)
			}

			if err := os.Symlink("config.real", config); err != nil {
				t.Fatal(err)
			}
		},
		"another's objects": func(t *testing.T, checkout string) {
			t.Helper()

			if err := os.WriteFile(filepath.Join(checkout, ".git", "commondir"), []byte("../elsewhere\n"),
				0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s, checkout := newPushServer(t)
			prepare(t, checkout)

			if got := s.git(t, checkout, tokenHelperFor(t)).Push(t.Context(), "billet/fix", "acme/api"); got !=
				refusedPublish(PublishLayout) {
				t.Errorf("Push of %s = %+v, want layout", name, got)
			}

			if n := s.requests.Load(); n != 0 {
				t.Errorf("the server was asked %d times", n)
			}
		})
	}
}

// A PUSH'S REFUSAL IS READ FROM GIT'S WORDS, never quoted, and a URL in them decides nothing: a
// branch that moved is rejected, GitHub's own rule refused apart, a refused credential auth, an
// unreachable remote network, and a push past its bound could-not-tell, since it may have landed.
func TestAPushsRefusalIsReadFromGitsWords(t *testing.T) {
	t.Parallel()

	expired, cancel := context.WithCancel(t.Context())
	cancel()

	for name, tc := range map[string]struct {
		ctx  context.Context
		said string
		want string
	}{
		"a branch that moved": {said: "To https://github.com/acme/api.git\n!\trefs/heads/b:refs/heads/b\t" +
			"[rejected] (fetch first)\n", want: PublishRejected},
		"GitHub's own rule": {said: "!\trefs/heads/b:refs/heads/b\t[remote rejected] (refusing to allow a " +
			"GitHub App to create or update workflow)\n", want: PublishRemoteRefused},
		"a wrong token": {said: "remote: Invalid username or token.\nfatal: Authentication failed for " +
			"'https://github.com/acme/api.git/'\n", want: PublishAuth},
		"GitHub's 403": {said: "fatal: unable to access 'https://github.com/acme/api.git/': The requested URL " +
			"returned error: 403\n", want: PublishAuth},
		"an unreachable remote whose name holds 403": {said: "fatal: unable to access " +
			"'https://github.com/acme/repo-403.git/': Failed to connect to github.com port 443\n",
			want: PublishNetwork},
		"an unreachable port holding 403": {said: "fatal: unable to access 'https://github.com/acme/api.git/': " +
			"Failed to connect to github.com port 4403\n", want: PublishNetwork},
		"an unreachable remote named like a refusal": {said: "fatal: unable to access " +
			"'https://github.com/acme/non-fast-forward.git/': Failed to connect to github.com port 443\n",
			want: PublishNetwork},
		"a push past its bound": {ctx: expired, said: "", want: PublishNetwork},
		"anything else":         {said: "fatal: something git says\n", want: PublishGit},
		"a fetch first alone":   {said: "hint: Updates were rejected; fetch first\n", want: PublishRejected},
		"a non-fast-forward alone": {said: "error: failed to push: non-fast-forward\n",
			want: PublishRejected},
		"no username":          {said: "fatal: could not read Username for '<url>'\n", want: PublishAuth},
		"no password":          {said: "fatal: could not read Password for '<url>'\n", want: PublishAuth},
		"no prompt":            {said: "fatal: terminal prompts disabled\n", want: PublishAuth},
		"a helper that quit":   {said: "fatal: credential helper 'x' told us to quit\n", want: PublishAuth},
		"GitHub's 401":         {said: "error: The requested URL returned error: 401\n", want: PublishAuth},
		"a name unresolved":    {said: "fatal: Could not resolve host: github.com\n", want: PublishNetwork},
		"a connection refused": {said: "fatal: connect: Connection refused\n", want: PublishNetwork},
		"a time out":           {said: "fatal: Operation timed out after 300000 milliseconds\n", want: PublishNetwork},
		"a host unreachable":   {said: "fatal: unable to access the remote\n", want: PublishNetwork},
		"a branch named like a refusal, failing otherwise": {said: "!\t" + strings.Repeat("ab", 20) +
			":refs/heads/fix/non-fast-forward\trefs/heads/fix/non-fast-forward\t[remote failure] (remote " +
			"failed to report status)\n", want: PublishGit},
	} {
		ctx := tc.ctx
		if ctx == nil {
			ctx = t.Context()
		}

		if got := classifyPush(ctx, tc.said, "fix/non-fast-forward"); got != tc.want {
			t.Errorf("%s was read as %s, want %s", name, got, tc.want)
		}
	}
}
