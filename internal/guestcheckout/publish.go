package guestcheckout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/guestclone"
)

// The publish requests (#1321), each one line, each answered a Publish and never a Report, so
// no reader of a report meets them: "head <branch>", the commit a branch of the checkout points
// at; and "push <branch> <owner/name>", that branch pushed to the repository the node names, as
// itself and never forced.
const (
	RequestHead = "head"
	RequestPush = "push"
)

// What a publish request is answered: the branch's commit, the branch pushed at a commit, or
// refused for a closed reason.
const (
	PublishHead    = "head"
	PublishPushed  = "pushed"
	PublishRefused = "refused"
)

// Why a publish is refused: a closed set, so an asker names one without quoting the guest.
const (
	// PublishNotBranch is a branch that is not one git takes, or not the one the checkout is
	// on, which is the only one a run's agent left.
	PublishNotBranch = "not_branch"
	// PublishRejected is a push the remote refused because the branch it holds is not an
	// ancestor of this one, which billet never overwrites.
	PublishRejected = "rejected"
	// PublishRemoteRefused is a push the remote refused for a rule of its own: a ruleset, push
	// protection, or a token that may not change the repository's workflows.
	PublishRemoteRefused = "remote_refused"
	// PublishLayout is a checkout whose repository could send the push elsewhere or hand its
	// credential to another (a URL rewritten, a credential helper, an http setting or an
	// include in its own configuration), shares another's, or holds submodules.
	PublishLayout = "layout"
	// PublishNetwork is a remote that could not be reached, or a push that did not end within
	// PushBound, which may have landed: could-not-tell.
	PublishNetwork = "network"
	// PublishAuth is a remote that refused the credential, or a guest that held none.
	PublishAuth = "auth"
	// PublishBusy is a push asked while another runs.
	PublishBusy = "busy"
	// PublishGit is git failing otherwise: a configuration it could not read, a branch's commit
	// it could not name, or a push failing in words billet does not know, which may have landed,
	// so its asker holds it could-not-tell.
	PublishGit = "git"
	// PublishNoCheckout is a guest with no checkout mounted where it is served, or one
	// whose owner git cannot be run as.
	PublishNoCheckout = "no_checkout"
	// PublishRequest is a request the guest does not take.
	PublishRequest = "request"
)

var publishWhys = map[string]bool{
	PublishNotBranch: true, PublishRejected: true, PublishRemoteRefused: true, PublishLayout: true,
	PublishNetwork: true, PublishAuth: true, PublishBusy: true, PublishGit: true, PublishNoCheckout: true,
	PublishRequest: true,
}

// The publish's bounds: PushBound is how long a push may take, all of it; PublishAnswerBound
// how long its asker waits for the answer.
const (
	PushBound          = 2 * time.Minute
	PublishAnswerBound = PushBound + 5*time.Second
	// maxPublishRequest bounds a publish request's line: the request, a ref at its longest
	// and a repository's name.
	maxPublishRequest = 512
	// maxPublishAnswer bounds a publish answer's line.
	maxPublishAnswer = 256
	// maxPushSaid is how much of git's standard error a push keeps, to classify its refusal
	// by and never quote.
	maxPushSaid = 16 << 10
)

// Publish is a publish request's answer, the guest's word.
type Publish struct {
	State string `json:"state"`
	// Head is the branch's commit: what "head" found, or what "push" pushed.
	Head string `json:"head,omitempty"`
	// Why is a refusal's reason, from the closed set.
	Why string `json:"why,omitempty"`
}

// ErrMalformedPublish is an answer that is not one publish answer.
var ErrMalformedPublish = errors.New("guestcheckout: the guest's answer is not a publish answer")

// Check refuses an answer outside the closed sets.
func (p Publish) Check() error {
	switch p.State {
	case PublishHead, PublishPushed:
		if p.Why != "" || !guestclone.IsCanonicalCommit(p.Head) {
			return ErrMalformedPublish
		}
	case PublishRefused:
		if p.Head != "" || !publishWhys[p.Why] {
			return ErrMalformedPublish
		}
	default:
		return ErrMalformedPublish
	}

	return nil
}

func refusedPublish(why string) Publish { return Publish{State: PublishRefused, Why: why} }

// EncodePublish is p as its one line.
func EncodePublish(p Publish) ([]byte, error) {
	if err := p.Check(); err != nil {
		return nil, err
	}

	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}

	return append(raw, '\n'), nil
}

// ReadPublish reads one publish answer from r, strictly: one line, bounded, exactly the
// members it has, held to the closed sets.
func ReadPublish(r io.Reader) (Publish, error) {
	line, err := readLine(unbuffered{r}, maxPublishAnswer)
	if err != nil {
		return Publish{}, err
	}

	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()

	var p Publish
	if err := dec.Decode(&p); err != nil || dec.More() || !exactMembers(line, publishMembers) {
		return Publish{}, ErrMalformedPublish
	}

	if err := p.Check(); err != nil {
		return Publish{}, err
	}

	return p, nil
}

// publishMembers are a publish answer's members, as its JSON names them.
var publishMembers = map[string]bool{"state": true, "head": true, "why": true}

// AskPublish writes request on stream and reads the publish answer.
func AskPublish(stream io.ReadWriter, request string) (Publish, error) {
	if _, err := io.WriteString(stream, request+"\n"); err != nil {
		return Publish{}, fmt.Errorf("guestcheckout: ask %s: %w", strings.Fields(request)[0], err)
	}

	return ReadPublish(stream)
}

// HeadRequest and PushRequest are the lines a node writes, or an error for a branch or a
// repository no request carries.
func HeadRequest(branch string) (string, error) {
	if !publishable(branch) {
		return "", errors.New("guestcheckout: a head is asked of a branch git takes")
	}

	return RequestHead + " " + branch, nil
}

// PushRequest is a push of branch to repository, owner/name.
func PushRequest(branch, repository string) (string, error) {
	if !publishable(branch) || guestclone.CheckRepository(repository) != nil {
		return "", errors.New("guestcheckout: a push names a branch git takes and a repository as owner/name")
	}

	return RequestPush + " " + branch + " " + repository, nil
}

// publishable says branch is one a publish names: git's grammar, no commit's name, and
// nothing a line or a field could split.
func publishable(branch string) bool {
	return branch != "" && guestclone.CheckRef(branch) == nil && !guestclone.IsCommit(branch)
}

// Publisher is what a publish acts on: the guest's checkout through git, or a test's.
type Publisher interface {
	// Head is the commit branch points at, if it is the branch the checkout is on.
	Head(ctx context.Context, branch string) Publish
	// Push pushes branch to repository, as itself, never forced, within ctx.
	Push(ctx context.Context, branch, repository string) Publish
}

// publishLine says line asks a publish, well formed or not: it is answered a Publish.
func publishLine(line string) bool {
	return strings.HasPrefix(line, RequestHead+" ") || strings.HasPrefix(line, RequestPush+" ")
}

// publishAsk is a publish request's line, split.
type publishAsk struct {
	op, branch, repository string
}

// parsePublish is a publish request's line split, or false for a line that is none.
func parsePublish(line string) (publishAsk, bool) {
	fields := strings.Split(line, " ")

	switch {
	case len(fields) == 2 && fields[0] == RequestHead && publishable(fields[1]):
		return publishAsk{op: RequestHead, branch: fields[1]}, true
	case len(fields) == 3 && fields[0] == RequestPush && publishable(fields[1]) &&
		guestclone.CheckRepository(fields[2]) == nil:
		return publishAsk{op: RequestPush, branch: fields[1], repository: fields[2]}, true
	}

	return publishAsk{}, false
}

// publish answers one publish request, one push at a time.
func (s *Server) publish(ctx context.Context, stream io.Writer, d deadliner, line string) error {
	ask, ok := parsePublish(line)

	var p Publish

	switch {
	case !ok || s.Publisher == nil:
		p = refusedPublish(PublishRequest)
	case ask.op == RequestHead:
		head, cancel := context.WithTimeout(ctx, s.gitBound())
		defer cancel()

		p = s.Publisher.Head(head, ask.branch)
	case !s.pushing.TryLock():
		p = refusedPublish(PublishBusy)
	default:
		defer s.pushing.Unlock()

		push, cancel := context.WithTimeout(ctx, PushBound)
		defer cancel()

		p = s.Publisher.Push(push, ask.branch, ask.repository)
	}

	raw, err := EncodePublish(p)
	if err != nil {
		raw, _ = EncodePublish(refusedPublish(PublishGit)) //nolint:errcheck // a closed answer of its own encodes.
	}

	if d != nil {
		if err := d.SetWriteDeadline(time.Now().Add(requestBound)); err != nil {
			return fmt.Errorf("guestcheckout: bound the answer: %w", err)
		}
	}

	if _, err := stream.Write(raw); err != nil {
		return fmt.Errorf("guestcheckout: answer: %w", err)
	}

	return nil
}

// Head is the commit branch points at, read as the checkout's owner, if it is the branch the
// checkout is on.
func (g *Git) Head(ctx context.Context, branch string) Publish {
	r, why := g.publishRun()
	if why != "" {
		return refusedPublish(why)
	}

	if why := r.onBranch(ctx, branch); why != "" {
		return refusedPublish(why)
	}

	head, err := r.commitOf(ctx, branch)
	if err != nil {
		return refusedPublish(PublishGit)
	}

	return Publish{State: PublishHead, Head: head}
}

// Push pushes branch to https://github.com/<repository>.git as the checkout's owner, through
// git's credential helper alone, as branch and never forced, and answers the commit it pushed:
// only the branch the checkout is on, only from a repository of its own whose configuration
// can neither send the push elsewhere nor hand its credential to another.
func (g *Git) Push(ctx context.Context, branch, repository string) Publish {
	r, why := g.publishRun()
	if why != "" {
		return refusedPublish(why)
	}

	if why := r.onBranch(ctx, branch); why != "" {
		return refusedPublish(why)
	}

	if why := r.pushable(ctx); why != "" {
		return refusedPublish(why)
	}

	head, err := r.commitOf(ctx, branch)
	if err != nil {
		return refusedPublish(PublishGit)
	}

	url, helper := g.pushTarget(repository)

	// AS ITSELF: no "+", no --force, the one ref, under its own name, AT THE COMMIT READ, so
	// what is answered pushed is exactly what was, whatever the branch did meanwhile.
	refspec := head + ":refs/heads/" + branch

	if why := r.push(ctx, url, helper, refspec, branch); why != "" {
		return refusedPublish(why)
	}

	// THE CHECKOUT KNOWS WHAT IT PUSHED: a push by URL moves no remote-tracking ref, so the
	// removal guard would count the pushed commits as on no remote and keep the workspace.
	r.track(ctx, url, branch, head)

	return Publish{State: PublishPushed, Head: head}
}

// pushTarget is the URL a push of repository goes to and the credential helper it is given:
// GitHub's, and billet's own, unless a test names others.
func (g *Git) pushTarget(repository string) (url, helper string) {
	url, helper = guestclone.GitHubURL(repository), guestclone.DefaultHelper
	if g.PushURL != nil {
		url = g.PushURL(repository)
	}

	if g.Helper != "" {
		helper = g.Helper
	}

	return url, helper
}

// track points refs/remotes/<name>/<branch> at head for every remote of the repository whose
// URL is exactly url, as a push to that remote by its name would: what the removal guard reads
// as on the remote. One it cannot move is left as it was, which only keeps the workspace.
func (r *gitRun) track(ctx context.Context, url, branch, head string) {
	var names []string

	// ONE RECORD A REMOTE'S URL, its key and its value split by a newline.
	_ = r.records(ctx, true, func(rec []byte) { //nolint:errcheck // a remote that cannot be read is moved nowhere.
		key, value, ok := bytes.Cut(rec, []byte("\n"))
		if ok && string(value) == url {
			names = append(names, strings.TrimSuffix(strings.TrimPrefix(string(key), "remote."), ".url"))
		}
	}, "config", "--file", filepath.Join(r.dir, ".git", "config"), "-z", "--get-regexp", `^remote\..*\.url$`)

	for _, name := range names {
		ref := name + "/" + branch
		if name == "" || strings.Contains(name, "/") || guestclone.CheckRef(ref) != nil {
			continue
		}

		_ = r.records(ctx, false, func([]byte) {}, //nolint:errcheck // an untracked push only keeps the workspace.
			"update-ref", "--no-deref", "refs/remotes/"+ref, head)
	}
}

// publishRun is the git run a publish reads the checkout with, or why there is none: a
// repository of the checkout's own at its root, as its owner.
func (g *Git) publishRun() (*gitRun, string) {
	abs, err := filepath.Abs(g.Dir)
	if err != nil {
		return nil, PublishNoCheckout
	}

	dir, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, PublishNoCheckout
	}

	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return nil, PublishNoCheckout
	}

	owner, ok := ownerOf(info)
	if !ok {
		return nil, PublishNoCheckout
	}

	repo, err := os.Lstat(filepath.Join(dir, ".git"))
	if err != nil || !repo.IsDir() {
		return nil, PublishLayout
	}

	// A REPOSITORY THAT SHARES ANOTHER'S keeps its refs where this one cannot vouch for them.
	if _, err := os.Lstat(filepath.Join(dir, ".git", "commondir")); !errors.Is(err, os.ErrNotExist) {
		return nil, PublishLayout
	}

	if info, err := os.Lstat(filepath.Join(dir, ".git", "config")); err != nil || !info.Mode().IsRegular() {
		return nil, PublishLayout
	}

	binary := g.Binary
	if binary == "" {
		binary = "/usr/bin/git"
	}

	return &gitRun{binary: binary, dir: dir, owner: owner, root: true}, ""
}

// onBranch says why branch is not one a publish takes: not the branch the checkout is on.
func (r *gitRun) onBranch(ctx context.Context, branch string) string {
	if !publishable(branch) || r.branch(ctx) != branch {
		return PublishNotBranch
	}

	return ""
}

// commitOf is the commit branch points at.
func (r *gitRun) commitOf(ctx context.Context, branch string) (string, error) {
	var out []byte

	if err := r.records(ctx, false, func(rec []byte) {
		out = append(out, rec...)
	}, "rev-parse", "--verify", "--end-of-options", "refs/heads/"+branch+"^{commit}"); err != nil {
		return "", err
	}

	head := strings.TrimSuffix(string(out), "\n")
	if !guestclone.IsCanonicalCommit(head) {
		return "", errors.New("the branch's commit is not an object name")
	}

	return head, nil
}

// pushDenied are the configuration sections the repository's configuration may not name for a
// push: each could send it elsewhere (url.*.insteadOf, url.*.pushInsteadOf), hand its
// credential to another (credential.*), carry it through a proxy or with TLS unverified
// (http.*), or read configuration from another file (include, includeIf), whose names this read
// sees but whose file could change after it.
var pushDenied = []string{"url.", "credential.", "http.", "include.", "includeif."}

// pushable says why the repository's configuration, read as the push reads it (its own file,
// its worktree's and whatever they include; never the system's or the owner's), or its index,
// could make the push other than it is: one of pushDenied, a remote named by a URL, which git
// applies to a push by that URL (its pushurl, its proxy), or a submodule, which a push could
// recurse into.
//
// IT GUARDS AGAINST A REPOSITORY'S CONFIGURATION, NOT ITS OWNER: the workspace's account, which
// may change the configuration between this read and the push, can already read the token its
// helper hands git (ADR-043), so nothing it could reach this way is new to it.
func (r *gitRun) pushable(ctx context.Context) string {
	denied := false

	if err := r.records(ctx, true, func(rec []byte) {
		name := strings.ToLower(string(rec))
		for _, prefix := range pushDenied {
			denied = denied || strings.HasPrefix(name, prefix)
		}

		if section, rest, ok := strings.Cut(name, "."); ok && section == "remote" && strings.Contains(rest, ":") {
			denied = true
		}
	}, "config", "--list", "--name-only", "-z"); err != nil {
		// A CONFIGURATION GIT COULD NOT LIST NOW is could-not-tell, never a layout it refuses.
		return PublishGit
	}

	if denied {
		return PublishLayout
	}

	submodules := false

	if err := r.records(ctx, true, func(rec []byte) {
		submodules = submodules || bytes.HasPrefix(rec, []byte("160000 "))
	}, "ls-files", "--stage", "-z"); err != nil {
		return PublishGit
	}

	if submodules {
		return PublishLayout
	}

	return ""
}

// push runs one push of refspec, which pushes branch, to url as the owner, through helper
// alone, and says why it failed, or nothing.
func (r *gitRun) push(ctx context.Context, url, helper, refspec, branch string) string {
	scheme, rest, _ := strings.Cut(url, "://")
	host, _, _ := strings.Cut(rest, "/")
	base := scheme + "://" + host

	args := append(r.flags(),
		// ONLY THE URL'S OWN PROTOCOL, AND ONE CREDENTIAL HELPER, for its host and path: the
		// helper list is emptied first, so no helper the repository could name hears of it.
		"-c", "protocol."+scheme+".allow=always", "-c", "credential.helper=",
		"-c", "credential."+base+".helper="+helper, "-c", "credential."+base+".useHttpPath=true",
		"-c", "push.recurseSubmodules=no", "-c", "push.gpgSign=false", "-c", "core.sshCommand=",
		// NO TAG BESIDE IT, whatever the repository's push.followTags says, and no program of
		// its own asked for a password.
		"-c", "push.followTags=false", "-c", "core.askPass=",
		"push", "--porcelain", "--no-verify", "--no-follow-tags", "--", url, refspec)

	said := &boundedSaid{limit: maxPushSaid}

	cmd := exec.CommandContext(ctx, r.binary, args...) //nolint:gosec // G204: git by the service's absolute path, and arguments this file composes from a checked request.
	cmd.Dir = r.dir
	cmd.Env = append(r.env(), "GIT_ALLOW_PROTOCOL="+scheme, "GIT_LFS_SKIP_PUSH=1")
	cmd.Stdin = nil
	// BOTH STREAMS: a push's porcelain status (a rejection's among it) is on standard output,
	// its diagnostics on standard error.
	cmd.Stdout = said
	cmd.Stderr = said
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Credential: r.owner}
	// THE WHOLE GROUP: git's transport helpers are processes of their own.
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}

		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = time.Second

	if err := cmd.Run(); err == nil {
		return ""
	}

	return classifyPush(ctx, said.String(), branch)
}

// classifyPush is why a push of branch failed, read from what git said (git 2.43's words,
// measured on 2026-12-05 against git's own http-backend), which is never quoted. A push that
// did not end within its bound may have landed, so it is could-not-tell, and so is one that
// failed in words this does not know. The URLs git names and the branch's ref are taken out
// first, so a repository's, an owner's or a branch's name decides nothing.
func classifyPush(ctx context.Context, said, branch string) string {
	said = urlsIn.ReplaceAllString(said, "<url>")
	if branch != "" {
		said = strings.ReplaceAll(said, "refs/heads/"+branch, "<ref>")
	}

	lower := strings.ToLower(said)

	switch {
	case ctx.Err() != nil:
		return PublishNetwork
	case strings.Contains(lower, "[remote rejected]"):
		return PublishRemoteRefused
	case strings.Contains(lower, "[rejected]"), strings.Contains(lower, "non-fast-forward"),
		strings.Contains(lower, "fetch first"):
		return PublishRejected
	case strings.Contains(lower, "authentication failed"), strings.Contains(lower, "could not read username"),
		strings.Contains(lower, "told us to quit"),
		strings.Contains(lower, "could not read password"), strings.Contains(lower, "terminal prompts disabled"),
		strings.Contains(lower, "returned error: 403"), strings.Contains(lower, "returned error: 401"):
		return PublishAuth
	case strings.Contains(lower, "could not resolve host"), strings.Contains(lower, "failed to connect"),
		strings.Contains(lower, "connection refused"), strings.Contains(lower, "timed out"),
		strings.Contains(lower, "unable to access"):
		return PublishNetwork
	}

	return PublishGit
}

// urlsIn is every URL git may name in what it said.
var urlsIn = regexp.MustCompile(`[a-z][a-z0-9+.-]*://[^\s'"]*`)

// boundedSaid keeps at most limit bytes of what git said, taking the rest unkept.
type boundedSaid struct {
	kept  bytes.Buffer
	limit int
}

func (b *boundedSaid) Write(p []byte) (int, error) {
	if room := b.limit - b.kept.Len(); room > 0 {
		b.kept.Write(p[:min(len(p), room)])
	}

	return len(p), nil
}

func (b *boundedSaid) String() string { return b.kept.String() }
