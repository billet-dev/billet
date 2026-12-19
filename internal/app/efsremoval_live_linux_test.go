//go:build linux

package app

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awsefs"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/efshome"
	noderuntime "github.com/billet-dev/billet/internal/node"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/state"
)

// emptyAttempt is one emptying the plane carried to the node: the access point it named, the removal tag EFS showed
// on it just before, and what the node's path answered, its own words where it failed.
type emptyAttempt struct {
	target string
	tag    string
	tagged bool
	answer nodeapi.HomeEmptiedAnswer
	failed string
}

// observedEmptier is a node's own efsHomes as the live test's emptier, refusing any access point but the one the run
// made, and recording every attempt whole: the proof that the removal went through the real emptying, not around
// it, and only once the access point carried its removal's tag.
type observedEmptier struct {
	real noderuntime.HomeEmptier
	efs  *awsefs.Client

	mu       sync.Mutex
	allow    string
	attempts []emptyAttempt
}

func (o *observedEmptier) Empty(ctx context.Context, home agentauth.EFSHome, notAfter time.Time,
) (nodeapi.HomeEmptiedAnswer, error) {
	at := emptyAttempt{target: home.AccessPoint}

	o.mu.Lock()
	allow := o.allow
	o.mu.Unlock()

	answer, err := func() (nodeapi.HomeEmptiedAnswer, error) {
		// ONLY THIS RUN'S OWN HOME is ever emptied, whatever the plane names, and none before it is made.
		if allow == "" || home.AccessPoint != allow {
			return nodeapi.HomeEmptiedAnswer{}, fmt.Errorf("the live test empties %q alone, and was asked %s",
				allow, home.AccessPoint)
		}

		// THE TAG BY EFS'S OWN WORD, read independently of the removal that wrote it.
		ap, err := o.efs.DescribeAccessPoint(ctx, home.AccessPoint)
		if err != nil {
			return nodeapi.HomeEmptiedAnswer{}, fmt.Errorf("describe %s before its emptying: %w", home.AccessPoint,
				err)
		}

		at.tag, at.tagged = ap.Tags[efshome.TagRemoval]

		return o.real.Empty(ctx, home, notAfter)
	}()

	at.answer = answer
	if err != nil {
		// THE NODE'S OWN WORDS, which the relay leaves to a node's log; no credential is in them.
		at.failed = err.Error()
	}

	o.record(at)

	return answer, err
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

// liveEmptyPlane is the scripted wire as the operator socket's plane, its emptying carried out by the node's own path
// on this host (node.EmptyHome, through the observed emptier). Every other command is the scripted wire's.
type liveEmptyPlane struct {
	socketPlane
	emptier *observedEmptier
}

func (p liveEmptyPlane) WorkspaceCommand(ctx context.Context, node string, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand, dispatch nodeplane.WorkspaceDispatch,
) (nodeapi.CommandResult, string, error) {
	if kind != nodeapi.CommandHomeEmpty {
		return p.socketPlane.WorkspaceCommand(ctx, node, kind, body, dispatch)
	}

	// A NODE'S FAILURE IS ITS RESULT'S, as a real node answers one, never the dispatch's.
	before := len(p.emptier.seen())
	answer, err := noderuntime.EmptyHome(ctx, p.emptier, body)

	res := nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{HomeEmptied: &answer}}
	if err != nil {
		res = nodeapi.CommandResult{Error: err.Error()}

		// A REFUSAL THE NODE'S PATH MADE BEFORE ITS EMPTIER WAS ASKED, kept with its words.
		if len(p.emptier.seen()) == before {
			p.emptier.record(emptyAttempt{failed: err.Error()})
		}
	}

	return res, dispatch.Incarnation, nil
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

	observed := &observedEmptier{real: node, efs: client}

	discard := slog.New(slog.DiscardHandler)
	server := &operatorServer{jobs: unanswering{}, plane: liveEmptyPlane{socketPlane: socketPlane{wire},
		emptier: observed}, log: discard, book: newAttachSessions(unanswering{}, discard), clock: time.Now,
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

	// REGISTERED BEFORE THE CREATE, so a create whose answer was lost is still found: by its id where the create
	// answered, else by its client token, which is this run's alone (a deployment minted for it and a random owner).
	var made string

	t.Cleanup(func() { removeLiveAccessPoints(t, client, fsID, deployment, owner, made) })

	ap, _, err := homes.Ensure(t.Context(), owner)
	if err != nil {
		t.Fatalf("make the owner's home: %v", err)
	}

	made = ap.ID
	observed.permit(ap.ID)
	t.Logf("the owner's home is access point %s", ap.ID)

	began := time.Now()

	got, err := RemoveHomeRemoval(t.Context(), cfg, a, db, owner.Org, owner.User, "operator live", "")
	attempts := observed.seen()

	if err != nil || got.ID == "" || !got.Removed || got.Open || got.Abandoned || got.Org != owner.Org ||
		got.User != owner.User || got.Target != ap.ID {
		t.Fatalf("RemoveHomeRemoval = %+v, %v; want the removal done, for owner %+v and access point %s (the "+
			"emptyings: %+v)", got, err, owner, ap.ID, attempts)
	}

	t.Logf("MEASURED: the home removed from its operator's command in %s, its emptying asked %d time(s)",
		time.Since(began).Round(time.Millisecond), len(attempts))

	// THE LEDGER'S OWN WORD, read back: done, for this owner, bound to this access point, by the run that did it.
	recorded, found, err := a.HomeRemoval(t.Context(), got.ID)
	if err != nil || !found || !recorded.Removed || recorded.Open || recorded.Abandoned ||
		recorded.Org != owner.Org || recorded.User != owner.User || recorded.Target != ap.ID || recorded.Run == "" {
		t.Fatalf("the ledger's removal %s: %+v, found %v, %v; want it recorded removed, for owner %+v and access "+
			"point %s, by a run", got.ID, recorded, found, err, owner, ap.ID)
	}

	// EVERY EMPTYING, not only the last: each for this run's home, each once EFS showed its removal's authority on it
	// (the removal's id and the run that claimed it), none removing anything, and one of them emptied.
	authority := recorded.ID + "." + recorded.Run
	emptied := false

	for i, at := range attempts {
		if at.target != ap.ID || !at.tagged || at.tag != authority || at.answer.Removed != 0 {
			t.Errorf("emptying %d: %+v; want it for %s, tagged %s=%s before it ran, removing nothing", i, at, ap.ID,
				efshome.TagRemoval, authority)
		}

		if at.failed == "" && at.answer.Outcome == nodeapi.HomeEmptyDone {
			emptied = true
		}
	}

	if !emptied {
		t.Fatalf("no emptying answered %s: %+v", nodeapi.HomeEmptyDone, attempts)
	}

	// GONE BY EFS'S OWN WORD, by id.
	if _, err := client.DescribeAccessPoint(t.Context(), ap.ID); !errors.Is(err, awsefs.ErrAccessPointNotFound) {
		t.Fatalf("the access point %s after the removal: %v; want it not found", ap.ID, err)
	}
}

// removeLiveAccessPoints deletes this run's access points, made, or where its create's answer was lost every access
// point on fileSystem whose client token is deployment's and owner's, and fails the test naming any it cannot prove
// gone. A read that could not tell is asked again within the cleanup's minute, never taken for gone.
func removeLiveAccessPoints(t *testing.T, client *awsefs.Client, fileSystem, deployment string,
	owner agentauth.Owner, made string,
) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
	defer cancel()

	ids := []string{made}

	if made == "" {
		ids = nil

		aps, err := client.AccessPoints(ctx, fileSystem)
		if err != nil {
			t.Errorf("LEFT?: this run's create did not answer and %s's access points could not be listed (%v); "+
				"delete any whose client token is deployment %s's for owner %d/%d", fileSystem, err, deployment,
				owner.Org, owner.User)

			return
		}

		for _, ap := range aps {
			if efshome.TokenOwnedBy(ap.ClientToken, deployment, fileSystem, owner) {
				ids = append(ids, ap.ID)
			}
		}
	}

	for _, id := range ids {
		for {
			_, err := client.DescribeAccessPoint(ctx, id)
			if errors.Is(err, awsefs.ErrAccessPointNotFound) {
				break
			}

			if err == nil {
				if derr := client.DeleteAccessPoint(ctx, id); derr != nil &&
					!errors.Is(derr, awsefs.ErrAccessPointNotFound) {
					t.Logf("delete access point %s: %v", id, derr)
				}
			}

			select {
			case <-ctx.Done():
				t.Errorf("LEFT: access point %s could not be proved gone (last answer: %v); delete it by id", id, err)

				return
			case <-time.After(5 * time.Second):
			}
		}
	}
}
