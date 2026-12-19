//go:build linux

package app

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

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
)

// emptyAttempt is one emptying the plane carried to the node: the access point it named, whether the real emptier
// was reached, the removal tag EFS showed on the access point just before, and what the node's path answered the
// plane, its own words where it failed.
type emptyAttempt struct {
	target  string
	reached bool
	tag     string
	tagged  bool
	// real and realFailed are what the real emptier itself answered, before the node's path checked it.
	real       nodeapi.HomeEmptiedAnswer
	realFailed string
	// mounted and walked are what the real mount and walk under it (homeempty.EmptyNFS) answered, which the real
	// emptier's answer is read from.
	mounted    bool
	walks      int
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
	v.at.target = home.AccessPoint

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
			res, err := installed(walk, hard, dir, port, uid)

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
	var at emptyAttempt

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
	c.mu.Unlock()

	ap, err := c.efsAPI.CreateAccessPoint(ctx, spec, clientToken, tags)

	// AN ID EFS ANSWERED WITH, a create's or the one a 409 names as made before under this token.
	id := ap.ID
	if api, ok := errors.AsType[*awsefs.APIError](err); ok && api.Status == http.StatusConflict &&
		api.Code == awsefs.ErrAlreadyExists.Code {
		id = api.AccessPointID
	}

	c.learn(id)

	return ap, err
}

func (c *createdIDs) AccessPoints(ctx context.Context, fileSystem string) ([]efshome.AccessPoint, error) {
	aps, err := c.efsAPI.AccessPoints(ctx, fileSystem)

	for _, ap := range aps {
		if c.submitted(ap.ClientToken) {
			c.learn(ap.ID)
		}
	}

	return aps, err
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

// A HOME IS REMOVED FROM ITS OPERATOR'S COMMAND, AGAINST A REAL EFS FILE SYSTEM (#2268): the operator's
// RemoveHomeRemoval, as `billet workspaces homes remove` runs it, against a ledger bound to its deployment by that
// deployment's controller claim, tags the owner's access point, asks the control plane over its real operator socket
// to empty the home, which the relay carries to the node's own emptying on this host (the tunnel under the credential
// the homes minted, the home mounted in a namespace of its own and walked empty), deletes the access point only on
// that answer, and records the removal done only on EFS's AccessPointNotFound by id. The test holds the emptying to
// have run for this run's access point and answered emptied, the ledger to record the removal done for it, and EFS
// to say the access point is gone.
//
// THE HOME HOLDS ITS ROOT ALONE: a new home is made for the run, so the walk removes nothing and the proof is of the
// path (the relay, the tunnel, the mount, the walk's read back and the delete on its answer), not of a tree's
// removal, which homeempty's own tests make and walk on real files.
//
// It runs as root, since the emptying mounts the home, against resources its caller made in a development account:
// an encrypted file system with billet's deny-only policy, a mount target this host reaches, and a client role the
// caller may assume that may mount and write through any access point of it. It makes one owner's home, of an owner
// made for this run alone, and removes nothing else: should the run stop before its delete, its cleanup deletes
// that one access point by id and fails the test if it cannot prove it gone. The caller's credential is in the
// environment:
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

	_, a, wire, db, _ := controllerWithAllocator(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, nil, nil)

	if _, err := db.ClaimController(t.Context(), "live-efs-removal", deployment); err != nil {
		t.Fatalf("claim the controller: %v", err)
	}

	efsCfg := config.EFSHomesConfig{Region: region, FileSystemID: fsID, ClientRoleARN: role,
		UIDs: &config.UIDRange{First: 1000000000, Last: 1000000010}}
	cfg.Server.Workspaces = &config.WorkspacesConfig{Homes: &config.HomesConfig{Backend: config.HomesEFS,
		EFS: &efsCfg}}

	owner := liveOwner(t)
	t.Logf("this run is deployment %s, owner %d/%d", deployment, owner.Org, owner.User)

	homes, err := NewEFSHomes(efsCfg, deployment, a)
	if err != nil {
		t.Fatalf("NewEFSHomes: %v", err)
	}

	client := awsefs.New(region, "", awscreds.Default(), nil)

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

	node := newEFSHomes(config.NodeEFSHomesConfig{Region: region, FileSystemID: fsID})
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

	// THE CREATE AND THE REMOVAL END BEFORE THE TEST BINARY'S DEADLINE, whose panic would skip every cleanup, with
	// room left for the emptyings to be joined and the cleanup's minute; and within eight minutes however long the
	// binary allows. A deadline that leaves less than three minutes for them is refused before anything is made.
	runEnd := time.Now().Add(8 * time.Minute)
	if dl, ok := t.Deadline(); ok && dl.Add(-3*time.Minute).Before(runEnd) {
		runEnd = dl.Add(-3 * time.Minute)
	}

	if time.Until(runEnd) < 3*time.Minute {
		t.Fatalf("this test needs -test.timeout of at least 6m: its create and removal end 3m before the binary's "+
			"deadline, so its cleanup always runs, and have %s", time.Until(runEnd).Round(time.Second))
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
		removeLiveAccessPoints(t, client, fsID, made, tokens, created.rejections(), present, proved)
	})

	ap, _, err := homes.Ensure(runCtx, owner)
	if err != nil {
		t.Fatalf("make the owner's home: %v", err)
	}

	// THIS RUN'S OWN CREATE MADE IT, never an access point the homes adopted, which this test never empties.
	if made, tokens := created.ids(); len(tokens) == 0 || !slices.Contains(made, ap.ID) {
		t.Fatalf("the owner's home %s was not made by this run's create (created %v under %v); it is not emptied",
			ap.ID, made, tokens)
	}

	if why, rejected := created.rejections()[ap.ID]; rejected {
		t.Fatalf("the owner's home %s was described as not this run's (%s); it is not emptied", ap.ID, why)
	}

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
	recorded, found, err := a.HomeRemoval(t.Context(), got.ID)
	if err != nil || !found || !recorded.Removed || recorded.Open || recorded.Abandoned ||
		recorded.Org != owner.Org || recorded.User != owner.User || recorded.Target != ap.ID ||
		recorded.Run != got.Run {
		t.Fatalf("the ledger's removal %s: %+v, found %v, %v; want it recorded removed, for owner %+v and access "+
			"point %s, by the run the command returned (%s)", got.ID, recorded, found, err, owner, ap.ID, got.Run)
	}

	// EVERY EMPTYING, not only the last: each reached the real emptier for this run's home once EFS showed its
	// removal's authority on it (the removal's id and the run that claimed it), none removing anything; and the last,
	// the answer the delete followed, emptied.
	authority := recorded.ID + "." + recorded.Run

	for i, at := range attempts {
		if at.target != ap.ID || !at.reached || !at.tagged || at.tag != authority || at.answer.Removed != 0 ||
			at.real.Removed != 0 ||
			(at.mounted && (at.walks != 1 || at.walkFailed != "" ||
				at.walked != (homeempty.Result{Outcome: homeempty.Emptied}))) {
			t.Errorf("emptying %d: %+v; want it for %s, reaching the emptier tagged %s=%s, any walk of it one, emptied, "+
				"read back whole and removing nothing", i, at, ap.ID, efshome.TagRemoval, authority)
		}
	}

	// THE LAST, the answer the delete followed: the real emptier's own emptied, and the node's word the same.
	if len(attempts) == 0 {
		t.Fatal("no emptying was carried to the node")
	}

	if last := attempts[len(attempts)-1]; last.failed != "" || last.realFailed != "" ||
		last.real.Outcome != nodeapi.HomeEmptyDone || last.answer != last.real || !last.mounted ||
		last.walkFailed != "" || last.walked != (homeempty.Result{Outcome: homeempty.Emptied}) ||
		!last.openAtAnswer || last.runAtAnswer != recorded.Run {
		t.Fatalf("the last emptying: %+v; want the home mounted and walked emptied, removing nothing, the real "+
			"emptier's %s answered as it was, while the removal was still open and admitted under run %s", last,
			nodeapi.HomeEmptyDone, recorded.Run)
	}

	// GONE BY EFS'S OWN WORD, by id: a 404 naming AccessPointNotFound, as the removal itself decides it.
	if _, err := created.DescribeAccessPoint(t.Context(), ap.ID); !notFound(err) {
		t.Fatalf("the access point %s after the removal: %v (a contradiction of its ownership: %q); want it not "+
			"found", ap.ID, err, created.rejections()[ap.ID])
	}

	proved = true
}

// removeLiveAccessPoints deletes this run's access points: every one the create path learned (made), and, where it
// learned none though a create was submitted, every access point on fileSystem carrying a client token this run
// submitted (tokens), found again every cycle of the cleanup's minute (one that went on after the test gave up shows
// up late); a run that submitted no create reaches nothing; and fails the test naming every one it
// cannot prove gone, and the create's outcome where it never could be read. Where the removal was proved, one found
// again fails the test before it is deleted. An access point is deleted only once EFS describes it on fileSystem
// with a client token this run submitted, and given up only on EFS's 404 twice, a cycle apart, once it was seen present (by
// the test's own create, present, or by a describe here): a new one can answer 404 before it is visible, so one
// never seen is asked after until the minute ends. A read that could not tell is asked again, and each call has a
// bound of its own, so one slow answer leaves the others their turn.
func removeLiveAccessPoints(t *testing.T, client *awsefs.Client, fileSystem string, made, tokens []string,
	rejectedBefore map[string]string, present string, proved bool,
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

	answered := len(made) > 0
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
