//go:build linux

package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awsefs"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/efshome"
	"github.com/billet-dev/billet/internal/homeempty"
	noderuntime "github.com/billet-dev/billet/internal/node"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// emptyAttempt is one emptying the plane carried to the node: the access point it named, whether the real emptier
// was reached, the removal tag EFS showed on the access point just before, and what the node's path answered the
// plane, its own words where it failed.
type emptyAttempt struct {
	target string
	// called is the emptier asked at all, and received the access point it was asked for.
	called   bool
	received string
	reached  bool
	tag      string
	tagged   bool
	// real and realFailed are what the real emptier itself answered, before the node's path checked it.
	real       nodeapi.HomeEmptiedAnswer
	realFailed string
	// mounted and walked are what the real mount and walk under it (homeempty.EmptyNFS) answered, which the real
	// emptier's answer is read from.
	mounted bool
	walks   int
	// walkerRan is the walk itself begun, its mount made and its root proved the owner's; an attempt that failed
	// before it removed nothing.
	walkerRan  bool
	walked     homeempty.Result
	walkFailed string
	answer     nodeapi.HomeEmptiedAnswer
	failed     string
	// openAtAnswer is the removal read at this answer, still open, admitted and held by runAtAnswer.
	openAtAnswer bool
	runAtAnswer  string
}

// observedEmptier is a node's own efsHomes as the live test's emptier, refusing any access point but the one the run
// made, and keeping every emptying the plane carried, each recorded whole by its own invocation: the proof that the
// removal went through the real emptying, not around it, and only once the access point carried its removal's tag.
type observedEmptier struct {
	real *efsHomes
	// created is what an access point is described and judged this run's through.
	created *createdIDs
	// one holds one emptying through the real emptier at a time, its mount observed alone.
	one sync.Mutex

	mu       sync.Mutex
	allow    string
	attempts []emptyAttempt
}

// emptyNFS is the shape of efsHomes' mount and walk.
type emptyNFS = func(walk, hard context.Context, dir string, port int, uid int64) (homeempty.Result, error)

// emptyThrough is the real emptier's Empty with the mount and walk its constructor installed wrapped by wrap, one
// emptying at a time, so each observes its own; what was installed is put back after.
func (o *observedEmptier) emptyThrough(ctx context.Context, wrap func(emptyNFS) emptyNFS, home agentauth.EFSHome,
	notAfter time.Time,
) (nodeapi.HomeEmptiedAnswer, error) {
	o.one.Lock()
	defer o.one.Unlock()

	installed := o.real.emptyNFS
	o.real.emptyNFS = wrap(installed)

	defer func() { o.real.emptyNFS = installed }()

	return o.real.Empty(ctx, home, notAfter)
}

// permit names the one access point this run may empty.
func (o *observedEmptier) permit(accessPoint string) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.allow = accessPoint
}

// record keeps one attempt.
func (o *observedEmptier) record(at emptyAttempt) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.attempts = append(o.attempts, at)
}

// seen is every attempt so far.
func (o *observedEmptier) seen() []emptyAttempt {
	o.mu.Lock()
	defer o.mu.Unlock()

	return append([]emptyAttempt(nil), o.attempts...)
}

// invocation is the emptier one emptying is carried through, which fills that emptying's record alone.
type invocation struct {
	o  *observedEmptier
	at *emptyAttempt
}

func (v invocation) Empty(ctx context.Context, home agentauth.EFSHome, notAfter time.Time,
) (nodeapi.HomeEmptiedAnswer, error) {
	// THE EMPTIER IS ASKED FOR THE ACCESS POINT DISPATCHED, nothing else: what it received is kept, so a mismatch
	// the removal then asks again past is still seen.
	v.at.called, v.at.received = true, home.AccessPoint

	if home.AccessPoint != v.at.target {
		return nodeapi.HomeEmptiedAnswer{}, fmt.Errorf("the emptier was asked for %s and the plane dispatched %q",
			home.AccessPoint, v.at.target)
	}

	v.o.mu.Lock()
	allow := v.o.allow
	v.o.mu.Unlock()

	// ONLY THIS RUN'S OWN HOME is ever emptied, whatever the plane names, and none before it is made.
	if allow == "" || home.AccessPoint != allow {
		return nodeapi.HomeEmptiedAnswer{}, fmt.Errorf("the live test empties %q alone, and was asked %s", allow,
			home.AccessPoint)
	}

	// THE TAG BY EFS'S OWN WORD, read independently of the removal that wrote it, through the record of every
	// contradiction of this run's ownership.
	ap, err := v.o.created.DescribeAccessPoint(ctx, home.AccessPoint)
	if err != nil {
		return nodeapi.HomeEmptiedAnswer{}, fmt.Errorf("describe %s before its emptying: %w", home.AccessPoint, err)
	}

	// ONLY THIS RUN'S: one any description ever contradicted, this one included, is never emptied.
	if why, rejected := v.o.created.rejections()[home.AccessPoint]; rejected {
		return nodeapi.HomeEmptiedAnswer{}, fmt.Errorf("%s was described as not this run's: %s", home.AccessPoint, why)
	}

	v.at.tag, v.at.tagged = ap.Tags[efshome.TagRemoval]
	v.at.reached = true

	// THE MOUNT AND THE WALK, observed beneath the real emptier: none of it replaced.
	answer, err := v.o.emptyThrough(ctx, func(installed emptyNFS) emptyNFS {
		return func(walk, hard context.Context, dir string, port int, uid int64) (homeempty.Result, error) {
			// THE INSTALLED MOUNT AND WALK, which the test holds to be homeempty.EmptyNFS, InNFS with Empty: asked
			// as that, with Empty observed beginning.
			if reflect.ValueOf(installed).Pointer() != reflect.ValueOf(homeempty.EmptyNFS).Pointer() {
				return homeempty.Result{}, errors.New("the node's mount and walk is not homeempty.EmptyNFS")
			}

			res, err := homeempty.InNFS(walk, hard, dir, port, uid, func(c context.Context, root int) (homeempty.Result,
				error,
			) {
				v.at.walkerRan = true

				return homeempty.Empty(c, root)
			})

			v.at.walks++
			v.at.mounted, v.at.walked = true, res
			if err != nil {
				v.at.walkFailed = err.Error()
			}

			return res, err
		}
	}, home, notAfter)

	v.at.real = answer
	if err != nil {
		v.at.realFailed = err.Error()
	}

	return answer, err
}

// liveEmptyPlane is the scripted wire as the operator socket's plane, its emptying carried out by the node's own path
// on this host (node.EmptyHome, through the observed emptier). Every other command is the scripted wire's.
type liveEmptyPlane struct {
	socketPlane
	emptier *observedEmptier
	// ledger and owner are whose removal the emptying is for, read at its answer.
	ledger *alloc.Allocator
	owner  agentauth.Owner
	// gate admits the emptyings the test joins before it reads them: the socket's server does not wait for its
	// handlers, and an emptying waits for its walk past its own deadline.
	gate *emptyGate
}

// emptyGate admits emptyings until it is closed, and is drained of those it admitted.
type emptyGate struct {
	mu      sync.Mutex
	closed  bool
	active  int
	running sync.WaitGroup
}

// enter admits one emptying, false once the gate is closed.
func (g *emptyGate) enter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.closed {
		return false
	}

	g.active++
	g.running.Add(1)

	return true
}

// leave ends one emptying enter admitted.
func (g *emptyGate) leave() {
	g.mu.Lock()
	g.active--
	g.mu.Unlock()

	g.running.Done()
}

// close stops admitting emptyings and says how many were still running.
func (g *emptyGate) close() int {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.closed = true

	return g.active
}

// drain waits up to within for every emptying the gate admitted, false for one still running.
func (g *emptyGate) drain(within time.Duration) bool {
	done := make(chan struct{})

	go func() {
		g.running.Wait()
		close(done)
	}()

	select {
	case <-done:
		return true
	case <-time.After(within):
		return false
	}
}

func (p liveEmptyPlane) WorkspaceCommand(ctx context.Context, node string, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand, dispatch nodeplane.WorkspaceDispatch,
) (nodeapi.CommandResult, string, error) {
	if kind != nodeapi.CommandHomeEmpty {
		return p.socketPlane.WorkspaceCommand(ctx, node, kind, body, dispatch)
	}

	if !p.gate.enter() {
		return nodeapi.CommandResult{Error: "the live test admits no emptying after its removal returned"},
			dispatch.Incarnation, nil
	}
	defer p.gate.leave()

	// THIS EMPTYING'S OWN RECORD, finished with what the node's path answered the plane, its refusals and its
	// check of the answer included.
	// THE ACCESS POINT THE PLANE DISPATCHED, recorded before the node's path can refuse the emptying unstarted (a
	// window ended as it arrived), which the removal asks again.
	var at emptyAttempt
	if body.HomeEmpty != nil && body.HomeEmpty.EFS != nil {
		at.target = body.HomeEmpty.EFS.AccessPoint
	}

	answer, err := noderuntime.EmptyHome(ctx, invocation{o: p.emptier, at: &at}, body)

	// THE REMOVAL AS THE NODE ANSWERS: still open, admitted and held by a run, so its delete, which moves it on,
	// cannot have begun before this answer.
	if open, found, rerr := p.ledger.OpenHomeRemoval(ctx, p.owner.Org, p.owner.User); rerr == nil && found {
		at.openAtAnswer = open.Open && open.Phase == alloc.HomeRemovalAdmitted && open.Run != ""
		at.runAtAnswer = open.Run
	}

	// A NODE'S FAILURE IS ITS RESULT'S, as a real node answers one, never the dispatch's.
	res := nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{HomeEmptied: &answer}}
	if err != nil {
		res = nodeapi.CommandResult{Error: err.Error()}
		at.failed = err.Error()
	} else {
		at.answer = answer
	}

	p.emptier.record(at)

	return res, dispatch.Incarnation, nil
}

// contradiction is the field of ap's description that says it is not this run's (on fileSystem, with one of tokens),
// "" for none; a field the description leaves out contradicts nothing.
func contradiction(ap efshome.AccessPoint, fileSystem string, tokens []string) string {
	switch {
	case ap.FileSystemID != "" && ap.FileSystemID != fileSystem:
		return fmt.Sprintf("its file system %q", ap.FileSystemID)
	case ap.ClientToken != "" && !slices.Contains(tokens, ap.ClientToken):
		return "its client token, not one this run submitted"
	default:
		return ""
	}
}

// createdIDs is the homes' EFS with every client token a create submitted, and every access point the create path
// learned under one (a create's answer, the one a 409 names, or one a listing finds by that token), caught as it was
// learned, so a create the homes then failed on is still known by its id; and cleanup reaches only those tokens.
type createdIDs struct {
	efsAPI

	fileSystem string

	mu       sync.Mutex
	tokens   []string
	made     []string
	rejected map[string]string
	// attempts is every create asked, by its token, and the id that answered it, "" while none did.
	attempts []createAttempt
}

// createAttempt is one create asked under token, and the access point id that answered it, "" while none did;
// before is every id known when it began, none of which ever answers it.
type createAttempt struct {
	token, id string
	before    []string
}

func (c *createdIDs) DescribeAccessPoint(ctx context.Context, id string) (efshome.AccessPoint, error) {
	ap, err := c.efsAPI.DescribeAccessPoint(ctx, id)
	if err == nil {
		c.mu.Lock()
		tokens := append([]string(nil), c.tokens...)
		c.mu.Unlock()

		if why := contradiction(ap, c.fileSystem, tokens); why != "" {
			c.reject(id, why)
		}
	}

	return ap, err
}

// reject keeps id as an access point a description contradicted, for good.
func (c *createdIDs) reject(id, why string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.rejected == nil {
		c.rejected = map[string]string{}
	}

	if _, known := c.rejected[id]; !known {
		c.rejected[id] = why
	}
}

// rejections is every access point a description contradicted, and why.
func (c *createdIDs) rejections() map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()

	out := make(map[string]string, len(c.rejected))
	for id, why := range c.rejected {
		out[id] = why
	}

	return out
}

func (c *createdIDs) CreateAccessPoint(ctx context.Context, spec efshome.Spec, clientToken string,
	tags map[string]string,
) (efshome.AccessPoint, error) {
	c.mu.Lock()
	if !slices.Contains(c.tokens, clientToken) {
		c.tokens = append(c.tokens, clientToken)
	}

	attempt := len(c.attempts)
	c.attempts = append(c.attempts, createAttempt{token: clientToken, before: slices.Clone(c.made)})
	c.mu.Unlock()

	ap, err := c.efsAPI.CreateAccessPoint(ctx, spec, clientToken, tags)

	// AN ID EFS ANSWERED WITH, a create's or the one a 409 names as made before under this token.
	id := ap.ID
	if api, ok := errors.AsType[*awsefs.APIError](err); ok && api.Status == http.StatusConflict &&
		api.Code == awsefs.ErrAlreadyExists.Code {
		id = api.AccessPointID
	}

	c.learn(id)

	if id != "" {
		c.mu.Lock()
		c.attempts[attempt].id = id
		c.mu.Unlock()

		// AND EVERY EARLIER CREATE UNDER THE TOKEN nothing answered, unless the id was known when it began.
		c.resolve(clientToken, id)
	}

	return ap, err
}

func (c *createdIDs) AccessPoints(ctx context.Context, fileSystem string) ([]efshome.AccessPoint, error) {
	aps, err := c.efsAPI.AccessPoints(ctx, fileSystem)

	for _, ap := range aps {
		if c.submitted(ap.ClientToken) {
			c.learn(ap.ID)
			c.resolve(ap.ClientToken, ap.ID)
		}
	}

	return aps, err
}

// resolve answers every create under token that nothing answered yet with id, which a listing found carrying it,
// unless id was known when that create began: a listing lags a deletion, so an earlier access point under the same
// token never answers a later create.
func (c *createdIDs) resolve(token, id string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for i := range c.attempts {
		if c.attempts[i].token == token && c.attempts[i].id == "" && !slices.Contains(c.attempts[i].before, id) {
			c.attempts[i].id = id
		}
	}
}

// unresolved is the token of every create nothing answered with an id: one whose access point may exist unknown.
func (c *createdIDs) unresolved() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	var out []string

	for _, at := range c.attempts {
		if at.id == "" && !slices.Contains(out, at.token) {
			out = append(out, at.token)
		}
	}

	return out
}

// learn keeps id, once.
func (c *createdIDs) learn(id string) {
	if id == "" {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if !slices.Contains(c.made, id) {
		c.made = append(c.made, id)
	}
}

// submitted reports whether a create submitted token.
func (c *createdIDs) submitted(token string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return token != "" && slices.Contains(c.tokens, token)
}

// ids is every access point the create path learned, and tokens every client token a create submitted.
func (c *createdIDs) ids() ([]string, []string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]string(nil), c.made...), append([]string(nil), c.tokens...)
}

// liveCleanupReserve is what a live test's run leaves of its binary's deadline for its endings.
const liveCleanupReserve = 5 * time.Minute

// liveContent is what each file of liveTree holds.
const liveContent = "billet live test\n"

// manifestLine is one entry of a listed home: its path, its type (d, f or l), its permission bits, and a file's
// contents' digest or a link's target.
func manifestLine(p, kind string, perm uint32, extra string) string {
	return fmt.Sprintf("%s %s %04o %q", p, kind, perm, extra)
}

// manifestLink is a link's entry: its target's SHA-256, so a target is compared exactly and never printed.
func manifestLink(p string, perm uint32, target string) string {
	sum := sha256.Sum256([]byte(target))

	return manifestLine(p, "l", perm, fmt.Sprintf("sha256:%x", sum))
}

// manifestFile is a file's entry: its length and its contents' SHA-256, so what a home holds is compared exactly
// and never printed, since a home a test did not fill may hold an owner's credential.
func manifestFile(p string, perm uint32, body []byte) string {
	sum := sha256.Sum256(body)

	return manifestLine(p, "f", perm, fmt.Sprintf("%d bytes sha256:%x", len(body), sum))
}

// liveTree is the manifest of what the live tests fill an owner's home with, sorted: directories, files, a link
// (never followed, its target the host's) and a directory its owner may not write, which an emptying must make
// writable to empty. A home listed intact holds exactly it, every type, mode, content and target; an emptying counts
// every entry of it.
var liveTree = []string{
	manifestLine(".claude", "d", 0o700, ""),
	manifestLine(".claude/projects", "d", 0o700, ""),
	manifestFile(".claude/projects/session.jsonl", 0o600, []byte(liveContent)),
	manifestFile(".claude/settings.json", 0o600, []byte(liveContent)),
	manifestLink("link", 0o777, "/etc/passwd"),
	manifestLine("locked", "d", 0o500, ""),
	manifestFile("locked/secret", 0o600, []byte(liveContent)),
	manifestFile("notes.txt", 0o600, []byte(liveContent)),
}

// fillLiveHome makes liveTree under the home's root, a descriptor, one component at a time by descriptor,
// following no link.
func fillLiveHome(_ context.Context, root int) error {
	mkdir := func(dir int, name string) (int, error) {
		if err := unix.Mkdirat(dir, name, 0o700); err != nil {
			return -1, fmt.Errorf("make %s: %w", name, err)
		}

		fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return -1, fmt.Errorf("open %s: %w", name, err)
		}

		return fd, nil
	}

	write := func(dir int, name string) error {
		fd, err := unix.Openat(dir, name, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if err != nil {
			return fmt.Errorf("make %s: %w", name, err)
		}

		n, werr := unix.Write(fd, []byte(liveContent))
		if werr == nil && n != len(liveContent) {
			werr = fmt.Errorf("wrote %d of %d bytes", n, len(liveContent))
		}

		if err := errors.Join(werr, unix.Close(fd)); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}

		return nil
	}

	claude, err := mkdir(root, ".claude")
	if err != nil {
		return err
	}
	defer unix.Close(claude)

	projects, err := mkdir(claude, "projects")
	if err != nil {
		return err
	}
	defer unix.Close(projects)

	locked, err := mkdir(root, "locked")
	if err != nil {
		return err
	}
	defer unix.Close(locked)

	for _, f := range []struct {
		dir  int
		name string
	}{{projects, "session.jsonl"}, {claude, "settings.json"}, {locked, "secret"}, {root, "notes.txt"}} {
		if err := write(f.dir, f.name); err != nil {
			return err
		}
	}

	if err := unix.Symlinkat("/etc/passwd", root, "link"); err != nil {
		return fmt.Errorf("make link: %w", err)
	}

	// A DIRECTORY ITS OWNER MAY NOT WRITE, made so last, once what it holds is in it, through its own descriptor.
	if err := unix.Fchmod(locked, 0o500); err != nil {
		return fmt.Errorf("lock locked: %w", err)
	}

	return nil
}

// liveListing is a home as a listing found it: its root's own line (its type and every permission bit), and the
// manifest of everything under it, sorted.
type liveListing struct {
	root    string
	entries []string
}

// liveFileMax bounds what a listing reads of one file.
const liveFileMax = 64 << 10

// listLiveHome lists the home's root, a descriptor, following no link: the root's own line, and the manifest of
// everything under it.
func listLiveHome(root int) (liveListing, error) {
	var self unix.Stat_t
	if err := unix.Fstat(root, &self); err != nil {
		return liveListing{}, err
	}

	if self.Mode&unix.S_IFMT != unix.S_IFDIR {
		return liveListing{}, errors.New("the home's root is not a directory")
	}

	var out []string

	var walk func(dir int, prefix string) error

	walk = func(dir int, prefix string) error {
		dup, err := unix.Openat(dir, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}

		f := os.NewFile(uintptr(dup), "home-dir")
		names, err := f.Readdirnames(-1)
		_ = f.Close()

		if err != nil {
			return err
		}

		for _, n := range names {
			p := path.Join(prefix, n)

			var st unix.Stat_t
			if err := unix.Fstatat(dir, n, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return err
			}

			perm := st.Mode & 0o7777

			switch st.Mode & unix.S_IFMT {
			case unix.S_IFLNK:
				buf := make([]byte, 4096)

				k, err := unix.Readlinkat(dir, n, buf)
				if err != nil {
					return err
				}

				out = append(out, manifestLink(p, perm, string(buf[:k])))

				continue
			case unix.S_IFREG:
				fd, err := unix.Openat(dir, n, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
				if err != nil {
					return err
				}

				f := os.NewFile(uintptr(fd), "home-file")
				body, err := io.ReadAll(io.LimitReader(f, liveFileMax+1))
				_ = f.Close()

				switch {
				case err != nil:
					return err
				case len(body) > liveFileMax:
					return fmt.Errorf("%s holds more than %d bytes", p, liveFileMax)
				}

				out = append(out, manifestFile(p, perm, body))

				continue
			case unix.S_IFDIR:
				out = append(out, manifestLine(p, "d", perm, ""))
			default:
				out = append(out, manifestLine(p, "?", perm, ""))

				continue
			}

			sub, err := unix.Openat(dir, n, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				return err
			}

			err = walk(sub, p)
			_ = unix.Close(sub)

			if err != nil {
				return err
			}
		}

		return nil
	}

	if err := walk(root, ""); err != nil {
		return liveListing{}, err
	}

	slices.Sort(out)

	return liveListing{root: manifestLine(".", "d", self.Mode&0o7777, ""), entries: out}, nil
}

// throughLiveHome runs do on owner's home at ap through the node's own path to it, as an emptying reaches it: a
// credential the homes mint for that access point alone (session, a hex id, names it), the tunnel, and the home
// mounted in a namespace of its own with its root proved uid's; do in Empty's place.
func throughLiveHome(ctx context.Context, homes *EFSHomes, nodeCfg config.NodeEFSHomesConfig, dir string,
	owner agentauth.Owner, ap alloc.EFSHomeAccessPoint, uid int64, session string,
	do func(ctx context.Context, root int) error,
) error {
	name, err := efshome.SessionName(owner, session)
	if err != nil {
		return err
	}

	delivery, err := homes.deliver(ctx, owner, ap, uid, name)
	if err != nil {
		return fmt.Errorf("mint the home's credential: %w", err)
	}

	node := newEFSHomes(nodeCfg)
	node.emptyDir = dir

	ran := 0

	node.emptyNFS = func(walk, hard context.Context, d string, port int, u int64) (homeempty.Result, error) {
		return homeempty.InNFS(walk, hard, d, port, u, func(c context.Context, root int) (homeempty.Result, error) {
			ran++

			if err := do(c, root); err != nil {
				return homeempty.Result{}, err
			}

			return homeempty.Result{Outcome: homeempty.Emptied}, nil
		})
	}

	answer, err := noderuntime.EmptyHome(ctx, node, nodeapi.WorkspaceCommand{HomeEmpty: &nodeapi.HomeEmpty{
		EFS: delivery.EFS, NotAfter: time.Now().Add(2 * time.Minute)}})

	switch {
	case err != nil:
		return err
	case ran != 1 || answer.Outcome != nodeapi.HomeEmptyDone:
		return fmt.Errorf("the node's path ran the work %d time(s) and answered %+v; want it run once and done", ran,
			answer)
	}

	return nil
}

// emptyLiveTree empties the home's root as an emptying does, requiring it emptied of liveTree whole.
func emptyLiveTree(ctx context.Context, root int) error {
	res, err := homeempty.Empty(ctx, root)

	switch {
	case err != nil:
		return err
	case res != (homeempty.Result{Outcome: homeempty.Emptied, Removed: int64(len(liveTree))}):
		return fmt.Errorf("emptied as %+v; want %d entries removed and the root read back empty", res, len(liveTree))
	}

	return nil
}

// holdLiveHome gives owner a workspace that is not destroyed, which holds their home: a golden built and published
// through the controller, as runningWorkspace makes one, and a workspace created from it for owner's ids.
func holdLiveHome(t *testing.T, ctl *workspacectl.Controller, a *alloc.Allocator, owner agentauth.Owner) {
	t.Helper()

	ctx := t.Context()

	g, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: "acme/web", RepositoryID: 7777, Image: "img@g1", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "live",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, "inc-1")
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if epoch, err = a.MarkComputeRunning(ctx, b.ID, epoch); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}

	if err := a.RecordGoldenEvidence(ctx, b.ID, epoch, "inc-1", ctlDeployment, workspace.GoldenEvidence{
		Deployment: ctlDeployment, Builder: b.ID, Scope: g.Scope, Disk: "golden-" + b.ID + "@g1",
		Fingerprint: "sha256:fp", Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
	}); err != nil {
		t.Fatalf("RecordGoldenEvidence: %v", err)
	}

	for range 3 {
		if err := ctl.Pass(ctx); err != nil {
			t.Logf("a pass reported: %v", err)
		}
	}

	if _, _, err := a.CreateWorkspace(ctx, alloc.CreateRequest{Owner: "held", Organisation: "acme",
		OwnerID: owner.User, OrganisationID: owner.Org, RepositoryID: 7777, Repository: "acme/web", Name: "held",
		GoldenID: g.ID, CreatedBy: "live"}); err != nil {
		t.Fatalf("CreateWorkspace for the held owner: %v", err)
	}
}

// ensureLive is homes.Ensure asked again for up to a minute within ctx: a new access point can answer not found for a
// moment after its create, and the owner's token AlreadyExists for a few seconds after a delete (measured 2026-12-13),
// both of which the homes answer as errors to be asked again.
func ensureLive(ctx context.Context, homes *EFSHomes, owner agentauth.Owner) (alloc.EFSHomeAccessPoint, int64,
	error,
) {
	c, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	for {
		ap, uid, err := homes.Ensure(c, owner)
		if err == nil || c.Err() != nil || errors.Is(err, workspacectl.ErrHomeRefused) {
			return ap, uid, err
		}

		select {
		case <-c.Done():
			return ap, uid, err
		case <-time.After(5 * time.Second):
		}
	}
}

// ownedLive is nil for an access point no description this run read contradicted, and says why otherwise; nothing
// under one contradicted is ever emptied.
func ownedLive(created *createdIDs, id string) error {
	if why, rejected := created.rejections()[id]; rejected {
		return fmt.Errorf("home %s was described as not this run's (%s); nothing under it is emptied", id, why)
	}

	return nil
}

// liveOwner is an owner of this run's own: the test's organisation and a random user, so that no other run's home,
// whose directory is /homes/<org>/<user>, is ever this run's.
func liveOwner(t *testing.T) agentauth.Owner {
	t.Helper()

	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}

	return agentauth.Owner{Org: 2268, User: int64(binary.BigEndian.Uint64(b[:])>>2) + 1}
}

// A HOME IS REMOVED FROM ITS OPERATOR'S COMMAND, AGAINST A REAL EFS FILE SYSTEM (#2268, #1465): the operator's
// RemoveHomeRemoval, as `billet workspaces homes remove` runs it, against a ledger bound to its deployment by that
// deployment's controller claim, tags the owner's access point, asks the control plane over its real operator socket
// to empty the home, which the relay carries to the node's own emptying on this host (the tunnel under the credential
// the homes minted, the home mounted in a namespace of its own and walked empty), deletes the access point only on
// that answer, and records the removal done only on EFS's AccessPointNotFound by id.
//
// #1465's done-when, on EFS: two owners of the run's own, each home filled with liveTree through its owner's access
// point. The one a workspace holds is refused before anything is tagged or emptied, and its home is listed intact.
// The other's is removed: its emptyings removed the tree whole, the last answered emptied while the removal was still
// open, the ledger records it done, EFS says its access point is gone, and the home, listed through a fresh access
// point the homes make again at the same path and uid, holds nothing. Every fill and listing runs through the node's
// own path to the home, under a credential minted for that access point alone.
//
// It runs as root, since the emptying mounts the home, which loads the kernel's NFS client where it is not loaded
// already (nfs, nfsv4 and sunrpc, measured 2026-12-13), so on a host of its own that the run makes and removes, never
// a shared one; against resources its caller made in a development account:
// an encrypted file system with billet's deny-only policy, a mount target this host reaches, and a client role the
// caller may assume that may mount and write through any access point of it. It makes the homes of two owners made
// for this run alone, and removes nothing else: its cleanup deletes every access point its creates made, by id, and
// fails the test naming any it cannot prove gone. The caller's credential is in the environment:
//
//	BILLET_LIVE_EFS_REMOVAL=1 BILLET_LIVE_EFS_REGION=us-west-2 \
//	BILLET_LIVE_EFS_FS=fs-... BILLET_LIVE_EFS_ROLE=arn:aws:iam::...:role/... \
//	go test -count=1 -run '^TestLiveAHomeIsRemovedFromItsOperatorsCommand$' -v ./internal/app
func TestLiveAHomeIsRemovedFromItsOperatorsCommand(t *testing.T) {
	if os.Getenv("BILLET_LIVE_EFS_REMOVAL") != "1" {
		t.Skip("BILLET_LIVE_EFS_REMOVAL is not 1; this test removes a home from a real EFS file system and is opt-in")
	}

	if os.Geteuid() != 0 {
		t.Skip("the emptying mounts the home, which only root may do")
	}

	required := func(name string) string {
		t.Helper()

		v := os.Getenv(name)
		if v == "" {
			t.Fatalf("%s is required", name)
		}

		return v
	}

	region, fsID, role := required("BILLET_LIVE_EFS_REGION"), required("BILLET_LIVE_EFS_FS"),
		required("BILLET_LIVE_EFS_ROLE")

	// THE OPERATOR SOCKET'S SHORT DIRECTORY, which a socket's path needs, is the identity directory too.
	cfg := socketConfig(t)

	// THE DEPLOYMENT'S IDENTITY, AND ITS LEDGER BOUND TO IT by the controller's claim, as a running control plane's
	// is: the removal refuses a ledger proved no deployment's or another's.
	deployment, err := state.DeploymentID(cfg.Server.IdentityDir)
	if err != nil {
		t.Fatal(err)
	}

	ctl, a, wire, db, _ := controllerWithAllocator(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, nil, nil)

	// TWO OWNERS OF THIS RUN'S OWN: one whose home is removed, and one a workspace holds, whose removal is refused.
	owner, held := liveOwner(t), liveOwner(t)
	holdLiveHome(t, ctl, a, held)

	if _, err := db.ClaimController(t.Context(), "live-efs-removal", deployment); err != nil {
		t.Fatalf("claim the controller: %v", err)
	}

	efsCfg := config.EFSHomesConfig{Region: region, FileSystemID: fsID, ClientRoleARN: role,
		UIDs: &config.UIDRange{First: 1000000000, Last: 1000000010}}
	cfg.Server.Workspaces = &config.WorkspacesConfig{Homes: &config.HomesConfig{Backend: config.HomesEFS,
		EFS: &efsCfg}}

	t.Logf("this run is deployment %s, owner %d/%d, held owner %d/%d", deployment, owner.Org, owner.User, held.Org,
		held.User)

	nodeCfg := config.NodeEFSHomesConfig{Region: region, FileSystemID: fsID}

	homes, err := NewEFSHomes(efsCfg, deployment, a)
	if err != nil {
		t.Fatalf("NewEFSHomes: %v", err)
	}

	client := awsefs.New(region, "", awscreds.Default(), nil)
	claimLiveFileSystem(t, client, region, fsID, deployment)

	// THE NODE THE RELAY CHOOSES, at the emptying's wire, its probe of this file system recorded reached; the
	// scripted wire's own emptying fails, so only the node's real one can answer. It and the operator socket are
	// made before the create, so once the access point exists only the path under test can fail.
	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{Name: ctlNode,
		Provider: config.ProviderFirecracker, VCPU: 16, Memory: 64 * config.GiB, WireMin: nodeapi.MinVersion,
		WireMax: nodeapi.VersionHomeEmpty, WireVersion: nodeapi.VersionHomeEmpty, RunsWorkspaces: true,
		BuildsGoldens: true, GoldenStore: ctlStore, SuspendsWorkspaces: true, Incarnation: "inc-" + ctlNode,
	}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if err := a.RecordEFSHomeProbe(t.Context(), alloc.EFSHomeProbe{Node: ctlNode, Incarnation: "inc-" + ctlNode,
		FileSystem: fsID, Targets: []alloc.EFSHomeProbeTarget{{Target: netip.MustParseAddr("10.2.1.10"),
			Outcome: nodeapi.ProbeReached}}}); err != nil {
		t.Fatalf("RecordEFSHomeProbe: %v", err)
	}

	wire.mu.Lock()
	wire.incarnation = "inc-" + ctlNode
	wire.wires = map[string]int{ctlNode: nodeapi.VersionHomeEmpty}
	wire.homes = []string{config.HomesEFS}
	wire.emptyFails = true
	wire.mu.Unlock()

	node := newEFSHomes(nodeCfg)
	node.emptyDir = t.TempDir()

	// THE NODE'S CONSTRUCTOR INSTALLS THE REAL MOUNT AND WALK, which the observer wraps and never replaces.
	if reflect.ValueOf(node.emptyNFS).Pointer() != reflect.ValueOf(homeempty.EmptyNFS).Pointer() {
		t.Fatal("newEFSHomes installs a mount and walk other than homeempty.EmptyNFS")
	}

	observed := &observedEmptier{real: node}

	discard := slog.New(slog.DiscardHandler)
	gate := &emptyGate{}

	server := &operatorServer{jobs: unanswering{}, plane: liveEmptyPlane{socketPlane: socketPlane{wire},
		emptier: observed, gate: gate, ledger: a, owner: owner}, log: discard, book: newAttachSessions(unanswering{}, discard), clock: time.Now,
		homes: &operatorHomes{ledger: a, fileSystem: fsID, place: config.EFSHomesPlace(region, fsID)}}

	ln, err := listenOperator(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	ln.log = discard

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		serveOperatorOn(ctx, cfg, ln, server)
	}()
	defer func() {
		cancel()
		<-done
	}()

	// THE RUN ENDS BEFORE THE TEST BINARY'S DEADLINE, whose panic would skip every cleanup, with room left for the
	// worst its endings take (the emptyings' join, a minute; the fixtures' emptying, two; the access points' cleanup,
	// one; and a minute to spare); and within eight minutes however long the binary allows. A deadline that leaves
	// less than three minutes for the run is refused before anything is made.
	runEnd := time.Now().Add(8 * time.Minute)
	if dl, ok := t.Deadline(); ok && dl.Add(-liveCleanupReserve).Before(runEnd) {
		runEnd = dl.Add(-liveCleanupReserve)
	}

	if time.Until(runEnd) < 3*time.Minute {
		t.Fatalf("this test needs -test.timeout of at least 8m: its run ends %s before the binary's deadline, so its "+
			"cleanup always runs, and has %s", liveCleanupReserve, time.Until(runEnd).Round(time.Second))
	}

	runCtx, cancelRun := context.WithDeadline(t.Context(), runEnd)
	defer cancelRun()

	// REGISTERED BEFORE THE CREATE, so a create is always found: by the id EFS answered it with, caught as it
	// answered whatever the homes then made of it, else by its client token, which is this run's alone (a
	// deployment minted for it and a random owner). Once the removal is proved, the access point found again is a
	// failure of the test, never only a leftover.
	created := &createdIDs{efsAPI: homes.efs, fileSystem: fsID}
	homes.efs = created
	observed.created = created

	var (
		proved  bool
		present string
	)

	t.Cleanup(func() {
		made, tokens := created.ids()
		removeLiveAccessPoints(t, client, fsID, made, tokens, created.unresolved(), created.rejections(), present,
			proved)
	})

	ap, uid, err := ensureLive(runCtx, homes, owner)
	if err != nil {
		t.Fatalf("make the owner's home: %v", err)
	}

	heldAP, heldUID, err := ensureLive(runCtx, homes, held)
	if err != nil {
		t.Fatalf("make the held owner's home: %v", err)
	}

	// THIS RUN'S OWN CREATE MADE EACH, never an access point the homes adopted, which this test never touches.
	for _, made := range []alloc.EFSHomeAccessPoint{ap, heldAP} {
		if ids, tokens := created.ids(); len(tokens) == 0 || !slices.Contains(ids, made.ID) {
			t.Fatalf("home %s was not made by this run's create (created %v under %v); nothing is written to it",
				made.ID, ids, tokens)
		}

		if why, rejected := created.rejections()[made.ID]; rejected {
			t.Fatalf("home %s was described as not this run's (%s); nothing is written to it", made.ID, why)
		}
	}

	type filledHome struct {
		owner agentauth.Owner
		ap    alloc.EFSHomeAccessPoint
		uid   int64
	}

	// WHAT A FILL LEFT IS EMPTIED BEFORE ITS ACCESS POINT GOES, unless the test proved it emptied: this cleanup is
	// registered after the access points' own, so it runs first, within two minutes for every home together, asking
	// a partial emptying again. A home is armed here only once listed empty before its fill, so nothing of anyone
	// else's is emptied; one any description contradicted is left; and anything it cannot empty is named.
	leftFilled := map[string]filledHome{}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 2*time.Minute)
		defer cancel()

		// IN ROUNDS, every home asked in each, a minute's bound on each ask and a pause between rounds, so one that
		// keeps failing leaves the others their turns.
		pending := map[string]error{}

		for id := range leftFilled {
			if err := ownedLive(created, id); err != nil {
				t.Errorf("LEFT: %v", err)

				continue
			}

			pending[id] = errors.New("not asked")
		}

		for len(pending) > 0 && ctx.Err() == nil {
			for id := range pending {
				h := leftFilled[id]

				var res homeempty.Result

				attempt, cancelAttempt := context.WithTimeout(ctx, time.Minute)
				err := throughLiveHome(attempt, homes, nodeCfg, t.TempDir(), h.owner, h.ap, h.uid, "c1eac1ea",
					func(c context.Context, root int) error {
						var err error
						res, err = homeempty.Empty(c, root)

						return err
					})

				cancelAttempt()

				switch {
				case err == nil && res.Outcome == homeempty.Emptied:
					delete(pending, id)
				case err == nil:
					pending[id] = fmt.Errorf("emptied as %+v", res)
				default:
					// THE MOUNT TARGETS FOUND AFRESH at the next ask: one cached may be the one that failed.
					homes.dropProof()

					pending[id] = err
				}
			}

			if len(pending) > 0 {
				select {
				case <-ctx.Done():
				case <-time.After(5 * time.Second):
				}
			}
		}

		for id, err := range pending {
			h := leftFilled[id]

			t.Errorf("LEFT: what the test wrote under /homes/%d/%d (access point %s) was not emptied: %v",
				h.owner.Org, h.owner.User, id, err)
		}
	})

	listed := func(o agentauth.Owner, at alloc.EFSHomeAccessPoint, u int64, session string) liveListing {
		t.Helper()

		var got liveListing

		if err := throughLiveHome(runCtx, homes, nodeCfg, t.TempDir(), o, at, u, session,
			func(_ context.Context, root int) error {
				var err error
				got, err = listLiveHome(root)

				return err
			}); err != nil {
			t.Fatalf("list home %s: %v", at.ID, err)
		}

		return got
	}

	// EACH HOME LISTED EMPTY, its root's mode kept, then filled through its owner's own access point, as the node
	// reaches it, and listed holding the tree whole.
	rootOf := map[string]string{}

	for _, h := range []filledHome{{owner, ap, uid}, {held, heldAP, heldUID}} {
		before := listed(h.owner, h.ap, h.uid, "0e110e11")
		if len(before.entries) != 0 {
			t.Fatalf("home %s holds %v before this run wrote anything; nothing is written to it", h.ap.ID,
				before.entries)
		}

		rootOf[h.ap.ID] = before.root
		leftFilled[h.ap.ID] = h

		if err := throughLiveHome(runCtx, homes, nodeCfg, t.TempDir(), h.owner, h.ap, h.uid, "f111f111",
			fillLiveHome); err != nil {
			t.Fatalf("fill home %s: %v", h.ap.ID, err)
		}

		if got := listed(h.owner, h.ap, h.uid, "11571157"); got.root != before.root || !slices.Equal(got.entries,
			liveTree) {
			t.Fatalf("home %s holds %+v once filled; want its root %s and %v", h.ap.ID, got, before.root, liveTree)
		}
	}

	// REFUSED WHILE A WORKSPACE HOLDS THE HOME, before anything is tagged or emptied: no removal is recorded, the
	// access point carries no removal's tag, no emptying was carried to a node, and the home holds what it held.
	if _, err := RemoveHomeRemoval(runCtx, cfg, a, db, held.Org, held.User, "operator live", ""); !errors.Is(err,
		alloc.ErrHomeRemovalRefused) || !strings.Contains(err.Error(), "not destroyed") {
		t.Fatalf("the held owner's removal answered %v; want it refused for their workspace", err)
	}

	if records, err := a.HomeRemovals(runCtx, held.Org, held.User, 1); err != nil || len(records) != 0 {
		t.Fatalf("a refused removal recorded %+v, %v; want no removal recorded at all", records, err)
	}

	if described, err := created.DescribeAccessPoint(runCtx, heldAP.ID); err != nil {
		t.Fatalf("describe the held owner's home after the refusal: %v", err)
	} else if described.Tags == nil {
		t.Fatalf("the held owner's home %s was described with no tag list it could read; whether a refused removal "+
			"tagged it cannot be told", heldAP.ID)
	} else if tag, tagged := described.Tags[efshome.TagRemoval]; tagged {
		t.Fatalf("a refused removal tagged the held owner's home %s=%s", efshome.TagRemoval, tag)
	}

	if err := ownedLive(created, heldAP.ID); err != nil {
		t.Fatal(err)
	}

	if attempts := observed.seen(); len(attempts) != 0 {
		t.Fatalf("a refused removal carried %d emptying(s) to a node: %+v", len(attempts), attempts)
	}

	if got := listed(held, heldAP, heldUID, "11581158"); got.root != rootOf[heldAP.ID] || !slices.Equal(got.entries,
		liveTree) {
		t.Fatalf("the held owner's home holds %+v after the refused removal; want it intact, its root %s and %v", got,
			rootOf[heldAP.ID], liveTree)
	}

	t.Logf("MEASURED: a removal of a home a workspace holds was refused, the home intact (%d entries)", len(liveTree))

	// THE HELD OWNER'S TREE EMPTIED once the refusal is proved, through its own access point, so a run leaves
	// nothing of what it wrote.
	if err := ownedLive(created, heldAP.ID); err != nil {
		t.Fatal(err)
	}

	if err := throughLiveHome(runCtx, homes, nodeCfg, t.TempDir(), held, heldAP, heldUID, "e111e111",
		emptyLiveTree); err != nil {
		t.Fatalf("empty the held owner's home: %v", err)
	}

	if got := listed(held, heldAP, heldUID, "11591159"); len(got.entries) != 0 {
		t.Fatalf("the held owner's home holds %v once emptied; want nothing", got.entries)
	}

	delete(leftFilled, heldAP.ID)

	present = ap.ID
	observed.permit(ap.ID)
	t.Logf("the owner's home is access point %s", ap.ID)

	began := time.Now()

	got, err := RemoveHomeRemoval(runCtx, cfg, a, db, owner.Org, owner.User, "operator live", "")

	// NO EMPTYING ADMITTED AFTER THIS. One still running as the removal returned means the removal went on
	// without its answer; every one admitted is joined before any is read, and one still running a minute on fails
	// the test here, its record never taken for whole.
	outstanding := gate.close()

	if !gate.drain(time.Minute) {
		t.Fatalf("an emptying was still running a minute after the removal returned (%+v, %v)", got, err)
	}

	if outstanding != 0 && err == nil {
		t.Errorf("the removal returned done while %d emptying(s) were still running", outstanding)
	}

	attempts := observed.seen()

	if err != nil || got.ID == "" || got.Run == "" || !got.Removed || got.Open || got.Abandoned ||
		got.Org != owner.Org || got.User != owner.User || got.Target != ap.ID {
		t.Fatalf("RemoveHomeRemoval = %+v, %v; want the removal done, for owner %+v and access point %s (the "+
			"emptyings: %+v)", got, err, owner, ap.ID, attempts)
	}

	t.Logf("MEASURED: the home removed from its operator's command in %s, its emptying asked %d time(s)",
		time.Since(began).Round(time.Millisecond), len(attempts))

	// THE LEDGER'S OWN WORD, read back: done, for this owner, bound to this access point, by the run that did it.
	recorded, found, err := a.HomeRemoval(runCtx, got.ID)
	if err != nil || !found || !recorded.Removed || recorded.Open || recorded.Abandoned ||
		recorded.Org != owner.Org || recorded.User != owner.User || recorded.Target != ap.ID ||
		recorded.Run != got.Run {
		t.Fatalf("the ledger's removal %s: %+v, found %v, %v; want it recorded removed, for owner %+v and access "+
			"point %s, by the run the command returned (%s)", got.ID, recorded, found, err, owner, ap.ID, got.Run)
	}

	// EVERY EMPTYING, not only the last: each reached the real emptier for this run's home once EFS showed its
	// removal's authority on it (the removal's id and the run that claimed it), its one walk read back whole and
	// counted as the node answered it; together they removed the home's tree whole; and the last, the answer the
	// delete followed, emptied.
	authority := recorded.ID + "." + recorded.Run

	var removed int64

	// AN ATTEMPT THAT FAILED BEFORE ITS WALK BEGAN removed nothing, and is one the removal asks again: only its
	// target and, where it reached the emptier, its tag are held.
	for i, at := range attempts {
		if at.target != ap.ID || (at.called && at.received != at.target) ||
			(at.reached && (!at.tagged || at.tag != authority)) ||
			(at.walkerRan && (!at.reached || at.walks != 1 || at.walkFailed != "" ||
				(at.failed == "" && at.answer.Removed != at.real.Removed) || at.walked.Removed != at.real.Removed ||
				at.walked.Outcome != homeempty.Emptied && at.walked.Outcome != homeempty.Partial)) {
			t.Errorf("emptying %d: %+v; want it for %s, any that reached the emptier tagged %s=%s, and any walk "+
				"begun one, read back whole and counted as answered", i, at, ap.ID, efshome.TagRemoval, authority)
		}

		if at.walkerRan {
			removed += at.walked.Removed
		}
	}

	if removed != int64(len(liveTree)) {
		t.Errorf("the emptyings removed %d entries; want the home's %d (%v)", removed, len(liveTree), liveTree)
	}

	// THE LAST, the answer the delete followed: the real emptier's own emptied, and the node's word the same.
	if len(attempts) == 0 {
		t.Fatal("no emptying was carried to the node")
	}

	if last := attempts[len(attempts)-1]; last.failed != "" || last.realFailed != "" ||
		last.real.Outcome != nodeapi.HomeEmptyDone || last.answer != last.real || !last.mounted || !last.walkerRan ||
		last.walkFailed != "" || last.walked.Outcome != homeempty.Emptied ||
		!last.openAtAnswer || last.runAtAnswer != recorded.Run {
		t.Fatalf("the last emptying: %+v; want the home mounted and walked emptied, the real emptier's %s answered "+
			"as it was, while the removal was still open and admitted under run %s", last, nodeapi.HomeEmptyDone,
			recorded.Run)
	}

	// GONE BY EFS'S OWN WORD, by id: a 404 naming AccessPointNotFound, as the removal itself decides it.
	if _, err := created.DescribeAccessPoint(runCtx, ap.ID); !notFound(err) {
		t.Fatalf("the access point %s after the removal: %v (a contradiction of its ownership: %q); want it not "+
			"found", ap.ID, err, created.rejections()[ap.ID])
	}

	proved = true

	delete(leftFilled, ap.ID)

	// LISTED THROUGH A FRESH ACCESS POINT, which the homes make for the owner again at the same path and uid: the home
	// holds nothing. EFS answers the owner's token AlreadyExists for a few seconds after a delete (measured
	// 2026-12-13), so the homes are asked again for up to a minute.
	var (
		fresh    alloc.EFSHomeAccessPoint
		freshUID int64
	)

	fresh, freshUID, err = ensureLive(runCtx, homes, owner)

	if err != nil {
		t.Fatalf("make the owner's home again: %v", err)
	}

	if ids, _ := created.ids(); fresh.ID == ap.ID || freshUID != uid || !slices.Contains(ids, fresh.ID) {
		t.Fatalf("the owner's home made again is %s forcing %d (created %v); want a fresh access point of this run's "+
			"own, not %s, forcing the same uid %d", fresh.ID, freshUID, ids, ap.ID, uid)
	}

	// A CLEANUP ROUTE until its listing proves the home empty.
	leftFilled[fresh.ID] = filledHome{owner, fresh, freshUID}

	if got := listed(owner, fresh, freshUID, "f2e5f2e5"); len(got.entries) != 0 {
		t.Fatalf("the owner's home through a fresh access point %s holds %v after its removal; want nothing", fresh.ID,
			got.entries)
	}

	delete(leftFilled, fresh.ID)

	t.Logf("MEASURED: a filled home (%d entries) removed, listed through a fresh access point %s holding nothing",
		len(liveTree), fresh.ID)
}

// removeLiveAccessPoints deletes this run's access points: every one the create path learned (made), and, while
// any create went unanswered (unresolved), every access point on fileSystem carrying a client token this run
// submitted (tokens), found again every cycle of the cleanup's minute (one that went on after the test gave up shows
// up late); a run that submitted no create reaches nothing; and fails the test naming every one it
// cannot prove gone, and the create's outcome where it never could be read. Where the removal was proved, one found
// again fails the test before it is deleted. An access point is deleted only once EFS describes it on fileSystem
// with a client token this run submitted, and given up only on EFS's 404 twice, a cycle apart, once it was seen present (by
// the test's own create, present, or by a describe here): a new one can answer 404 before it is visible, so one
// never seen is asked after until the minute ends. A read that could not tell is asked again, and each call has a
// bound of its own, so one slow answer leaves the others their turn.
func removeLiveAccessPoints(t *testing.T, client *awsefs.Client, fileSystem string, made, tokens,
	unresolved []string, rejectedBefore map[string]string, present string, proved bool,
) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
	defer cancel()

	call := func(f func(context.Context) error) error {
		c, done := context.WithTimeout(ctx, 10*time.Second)
		defer done()

		return f(c)
	}

	type obligation struct {
		// seen is the access point found present; owned, described as this run's (on fileSystem, with a token
		// it submitted); reported, its reappearance after a proved removal already failed the test.
		seen     bool
		owned    bool
		reported bool
		absent   int
		last     error
	}

	// A RUN THAT SUBMITTED NO CREATE made nothing, and its cleanup reaches nothing.
	if len(tokens) == 0 {
		return
	}

	// REJECTED FOR GOOD: an access point a description contradicted at any time in the test is reported and never
	// deleted, whatever a later description says.
	rejected := map[string]bool{}

	for id, why := range rejectedBefore {
		rejected[id] = true

		t.Errorf("access point %s was described as not this run's (%s); left untouched", id, why)
	}

	pending := map[string]*obligation{}
	for _, id := range made {
		if !rejected[id] {
			pending[id] = &obligation{seen: id == present}
		}
	}

	if present != "" && pending[present] == nil && !rejected[present] {
		pending[present] = &obligation{seen: true}
	}

	// ANSWERED only once every create was: one whose answer was lost may have made an access point this run cannot
	// name, which only a listing by its token finds.
	answered := len(unresolved) == 0
	listed := answered

	var (
		listErr   error
		recovered []string
		done      = map[string]bool{}
	)

	for {
		if !answered {
			var aps []efshome.AccessPoint

			listErr = call(func(c context.Context) error {
				var err error
				aps, err = client.AccessPoints(c, fileSystem)

				return err
			})
			if listErr == nil {
				listed = true

				// A LISTING DISCOVERS, and decides nothing of an id already known: it lags a deletion, so it neither
				// resets an id's run of 404s by id nor brings back one already proved gone.
				for _, ap := range aps {
					if !slices.Contains(tokens, ap.ClientToken) || done[ap.ID] || rejected[ap.ID] {
						continue
					}

					if _, known := pending[ap.ID]; !known {
						pending[ap.ID] = &obligation{}
						recovered = append(recovered, ap.ID)
					}
				}
			}
		}

		for id, ob := range pending {
			var ap efshome.AccessPoint

			err := call(func(c context.Context) error {
				var err error
				ap, err = client.DescribeAccessPoint(c, id)

				return err
			})

			switch {
			case notFound(err):
				ob.absent++
				if ob.seen && ob.absent >= 2 {
					delete(pending, id)
					done[id] = true

					continue
				}
			case err == nil:
				ob.seen, ob.absent = true, 0

				// FOUND AGAIN AFTER ITS REMOVAL WAS PROVED: the test fails on EFS's describe of that id alone, before
				// anything else of the description is read.
				if proved && id == present && !ob.reported {
					ob.reported = true

					t.Errorf("access point %s is there after its removal was proved gone", id)
				}

				// ONLY THIS RUN'S, by EFS's own description of it: one described as another's is reported and left
				// untouched; one whose description leaves out its file system or token is asked again.
				switch why := contradiction(ap, fileSystem, tokens); {
				case why != "":
					t.Errorf("access point %s is described as not this run's (%s); left untouched", id, why)
					delete(pending, id)

					rejected[id] = true

					continue
				case ap.FileSystemID == "" || ap.ClientToken == "":
					ob.last = errors.New("described without its file system or client token")

					continue
				}

				ob.owned = true

				if derr := call(func(c context.Context) error { return client.DeleteAccessPoint(c, id) }); derr != nil &&
					!notFound(derr) {
					err = derr
				}
			default:
				ob.absent = 0
			}

			ob.last = err
		}

		// DONE only once every known one is gone and, where no create answered, the file system was listed; one
		// listing is no proof a late create made nothing, so that case asks until the minute ends.
		if len(pending) == 0 && listed && answered {
			return
		}

		select {
		case <-ctx.Done():
			for id, ob := range pending {
				if ob.owned {
					t.Errorf("LEFT: access point %s, described as this run's, could not be proved gone (last answer: "+
						"%v); delete it by id", id, ob.last)
				} else {
					t.Errorf("LEFT?: access point %s was never described as this run's (seen present: %v, last answer: "+
						"%v); before deleting it, confirm it is on %s with one of this run's client tokens %v", id,
						ob.seen, ob.last, fileSystem, tokens)
				}
			}

			if !answered {
				t.Errorf("the create path learned no access point id for this run's create (client tokens %v); the "+
					"cleanup's listings of %s recovered %v (listed: %v, last listing: %v)", tokens, fileSystem,
					recovered, listed, listErr)
			}

			return
		case <-time.After(5 * time.Second):
		}
	}
}
