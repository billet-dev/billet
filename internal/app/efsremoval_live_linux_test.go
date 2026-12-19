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
	noderuntime "github.com/billet-dev/billet/internal/node"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/state"
)

// observedEmptier is a node's own efsHomes as the live test's emptier, refusing any access point but the one the run
// made, and recording what it was asked and what it answered: the proof that the removal went through the real
// emptying, not around it.
type observedEmptier struct {
	real  noderuntime.HomeEmptier
	allow string

	mu     sync.Mutex
	asked  []string
	answer nodeapi.HomeEmptiedAnswer
	failed string
}

func (o *observedEmptier) Empty(ctx context.Context, home agentauth.EFSHome, notAfter time.Time,
) (nodeapi.HomeEmptiedAnswer, error) {
	o.mu.Lock()
	o.asked = append(o.asked, home.AccessPoint)
	o.mu.Unlock()

	// ONLY THIS RUN'S OWN HOME is ever emptied, whatever the plane names.
	if home.AccessPoint != o.allow {
		return nodeapi.HomeEmptiedAnswer{}, fmt.Errorf("the live test empties %s alone, and was asked %s", o.allow,
			home.AccessPoint)
	}

	answer, err := o.real.Empty(ctx, home, notAfter)

	o.mu.Lock()
	defer o.mu.Unlock()

	o.answer = answer
	if err != nil {
		// THE NODE'S OWN WORDS, which the relay leaves to a node's log; no credential is in them.
		o.failed = err.Error()
	}

	return answer, err
}

// liveEmptyPlane is the scripted wire as the operator socket's plane, its emptying carried out by the node's own path
// on this host (node.EmptyHome, through the observed emptier). Every other command is the scripted wire's.
type liveEmptyPlane struct {
	socketPlane
	emptier noderuntime.HomeEmptier
}

func (p liveEmptyPlane) WorkspaceCommand(ctx context.Context, node string, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand, dispatch nodeplane.WorkspaceDispatch,
) (nodeapi.CommandResult, string, error) {
	if kind != nodeapi.CommandHomeEmpty {
		return p.socketPlane.WorkspaceCommand(ctx, node, kind, body, dispatch)
	}

	// A NODE'S FAILURE IS ITS RESULT'S, as a real node answers one, never the dispatch's.
	answer, err := noderuntime.EmptyHome(ctx, p.emptier, body)

	res := nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{HomeEmptied: &answer}}
	if err != nil {
		res = nodeapi.CommandResult{Error: err.Error()}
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

	homes, err := NewEFSHomes(efsCfg, deployment, a)
	if err != nil {
		t.Fatalf("NewEFSHomes: %v", err)
	}

	ap, _, err := homes.Ensure(t.Context(), owner)
	if err != nil {
		t.Fatalf("make the owner's home: %v", err)
	}

	t.Logf("the owner's home is access point %s", ap.ID)

	client := awsefs.New(region, "", awscreds.Default(), nil)

	// ONLY ITS OWN ACCESS POINT, BY ID, and proved gone or said left: a read that could not tell is asked again
	// within the cleanup's minute, never taken for gone.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
		defer cancel()

		for {
			_, err := client.DescribeAccessPoint(ctx, ap.ID)
			if errors.Is(err, awsefs.ErrAccessPointNotFound) {
				return
			}

			if err == nil {
				if derr := client.DeleteAccessPoint(ctx, ap.ID); derr != nil &&
					!errors.Is(derr, awsefs.ErrAccessPointNotFound) {
					t.Logf("delete access point %s: %v", ap.ID, derr)
				}
			}

			select {
			case <-ctx.Done():
				t.Errorf("LEFT: access point %s could not be proved gone (last answer: %v); delete it by id", ap.ID,
					err)

				return
			case <-time.After(5 * time.Second):
			}
		}
	})

	// THE NODE THE RELAY CHOOSES, at the emptying's wire, its probe of this file system recorded reached; the
	// scripted wire's own emptying fails, so only the node's real one can answer.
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

	observed := &observedEmptier{real: node, allow: ap.ID}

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

	began := time.Now()

	got, err := RemoveHomeRemoval(t.Context(), cfg, a, db, owner.Org, owner.User, "operator live", "")

	observed.mu.Lock()
	asked, answer, failed := append([]string(nil), observed.asked...), observed.answer, observed.failed
	observed.mu.Unlock()

	if err != nil || got.ID == "" || got.Open || got.Abandoned {
		t.Fatalf("RemoveHomeRemoval = %+v, %v; want the removal done (the node's emptying was asked %v and said %q)",
			got, err, asked, failed)
	}

	t.Logf("MEASURED: the home removed from its operator's command in %s", time.Since(began).Round(time.Millisecond))

	// THE NODE'S OWN EMPTYING RAN, for this run's home, and answered it emptied, with nothing under its root.
	if len(asked) == 0 || asked[len(asked)-1] != ap.ID || answer.Outcome != nodeapi.HomeEmptyDone ||
		answer.Removed != 0 {
		t.Fatalf("the node's emptying was asked %v and answered %+v (failed %q); want it run for %s, emptied, "+
			"removing nothing", asked, answer, failed, ap.ID)
	}

	// THE LEDGER'S OWN WORD, read back: done, for this owner, bound to this access point.
	recorded, found, err := a.HomeRemoval(t.Context(), got.ID)
	if err != nil || !found || !recorded.Removed || recorded.Open || recorded.Abandoned ||
		recorded.Org != owner.Org || recorded.User != owner.User || recorded.Target != ap.ID {
		t.Fatalf("the ledger's removal %s: %+v, found %v, %v; want it recorded removed, for owner %+v and access "+
			"point %s", got.ID, recorded, found, err, owner, ap.ID)
	}

	// GONE BY EFS'S OWN WORD, by id.
	if _, err := client.DescribeAccessPoint(t.Context(), ap.ID); !errors.Is(err, awsefs.ErrAccessPointNotFound) {
		t.Fatalf("the access point %s after the removal: %v; want it not found", ap.ID, err)
	}
}
