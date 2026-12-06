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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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

	cmd := exec.CommandContext(t.Context(), "git", "--git-dir", s.bare, "rev-parse", "--verify", "-q",
		"refs/heads/"+branch)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}

	out, err := cmd.Output()
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(out))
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

	if got := s.git(t, checkout, tokenHelperFor(t)).Push(t.Context(), "billet/fix", "acme/api"); got !=
		refusedPublish(PublishRejected) {
		t.Errorf("Push over another's branch = %+v, want rejected", got)
	}

	if got := s.remoteHead(t, "billet/fix"); got != theirs {
		t.Errorf("the remote's billet/fix moved from %s to %s", theirs, got)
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

	if got := s.git(t, checkout, quit).Push(t.Context(), "billet/fix", "acme/api"); got != refusedPublish(PublishAuth) {
		t.Errorf("Push with no credential = %+v, want auth", got)
	}

	if got := s.remoteHead(t, "billet/fix"); got != "" {
		t.Errorf("the remote holds billet/fix at %s", got)
	}
}

// fakePublisher answers each publish with what it is given, and records what it was asked.
type fakePublisher struct {
	head, push Publish
	asked      []string
	// hold, when set, holds a push until it is closed, and started is closed as the first push
	// begins.
	hold, started chan struct{}
	once, freed   sync.Once
}

// release lets a held push go, once.
func (f *fakePublisher) release() { f.freed.Do(func() { close(f.hold) }) }

func (f *fakePublisher) Head(_ context.Context, branch string) Publish {
	f.asked = append(f.asked, "head "+branch)

	return f.head
}

func (f *fakePublisher) Push(_ context.Context, branch, repository string) Publish {
	f.asked = append(f.asked, "push "+branch+" "+repository)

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
	} {
		ctx := tc.ctx
		if ctx == nil {
			ctx = t.Context()
		}

		if got := classifyPush(ctx, tc.said); got != tc.want {
			t.Errorf("%s was read as %s, want %s", name, got, tc.want)
		}
	}
}
