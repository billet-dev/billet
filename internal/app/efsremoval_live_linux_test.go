//go:build linux

package app

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awsefs"
	"github.com/billet-dev/billet/internal/config"
	noderuntime "github.com/billet-dev/billet/internal/node"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/state"
)

// liveEmptyPlane is the scripted wire as the operator socket's plane, its emptying carried out by a node's own
// efsHomes on this host: the tunnel, the mount in a namespace of its own and the walk that empties the home, as a
// node runs them for CommandHomeEmpty. Every other command is the scripted wire's.
type liveEmptyPlane struct {
	socketPlane
	node *efsHomes
}

func (p liveEmptyPlane) WorkspaceCommand(ctx context.Context, node string, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand, dispatch nodeplane.WorkspaceDispatch,
) (nodeapi.CommandResult, string, error) {
	if kind != nodeapi.CommandHomeEmpty {
		return p.socketPlane.WorkspaceCommand(ctx, node, kind, body, dispatch)
	}

	// THE NODE'S OWN PATH for CommandHomeEmpty, its refusals and its conversion of the delivery included.
	// A NODE'S FAILURE IS ITS RESULT'S, as a real node answers one, never the dispatch's.
	answer, err := noderuntime.EmptyHome(ctx, p.node, body)

	res := nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{HomeEmptied: &answer}}
	if err != nil {
		res = nodeapi.CommandResult{Error: err.Error()}
	}

	return res, dispatch.Incarnation, nil
}

// A HOME IS REMOVED FROM ITS OPERATOR'S COMMAND, AGAINST A REAL EFS FILE SYSTEM (#2268): the operator's
// RemoveHomeRemoval, as `billet workspaces homes remove` runs it, against a ledger bound to its deployment by that
// deployment's controller claim, tags the owner's access point, asks the control plane over its real operator socket
// to empty the home, which the relay carries to a node's own emptying (the tunnel under the credential the homes
// minted, the home mounted in a namespace of its own and walked empty), deletes the access point only on that
// answer, and records the removal done only on EFS's AccessPointNotFound by id.
//
// THE HOME HOLDS ITS ROOT ALONE: a new home is made for the run, so the walk removes nothing and the proof is of the
// path (the relay, the tunnel, the mount, the walk's read back and the delete on its answer), not of a tree's
// removal, which homeempty's own tests make and walk on real files.
//
// It runs as root, since the emptying mounts the home, against resources its caller made in a development account:
// an encrypted file system with billet's deny-only policy, a mount target this host reaches, and a client role the
// caller may assume that may mount and write through any access point of it. It makes one owner's home, of an owner
// made for this run alone, and removes nothing else: should the run stop before its delete, its cleanup deletes
// that one access point by id. The caller's credential is in the environment:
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

	// THE DEPLOYMENT'S IDENTITY, AND ITS LEDGER BOUND TO IT by the controller's claim, as a running control plane's
	// is: the removal refuses a ledger proved no deployment's or another's.
	identity := t.TempDir()

	deployment, err := state.DeploymentID(identity)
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

	cfg := socketConfig(t)
	cfg.Server.IdentityDir = identity
	cfg.Server.Workspaces = &config.WorkspacesConfig{Homes: &config.HomesConfig{Backend: config.HomesEFS,
		EFS: &efsCfg}}

	// AN OWNER OF THIS RUN'S OWN, whose home is new.
	owner := agentauth.Owner{Org: 2268, User: time.Now().UnixNano() % 1_000_000_000}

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

	// ONLY ITS OWN ACCESS POINT, BY ID, and only where the run did not.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
		defer cancel()

		if _, err := client.DescribeAccessPoint(ctx, ap.ID); err == nil {
			if err := client.DeleteAccessPoint(ctx, ap.ID); err != nil {
				t.Logf("LEFT: access point %s could not be deleted: %v", ap.ID, err)
			}
		}
	})

	// THE NODE THE RELAY CHOOSES, at the emptying's wire, its probe of the file system reached; its emptying is this
	// host's own, under a state directory of this run's.
	probedAt(t, a, ctlNode, nodeapi.VersionHomeEmpty)

	wire.mu.Lock()
	wire.incarnation = "inc-" + ctlNode
	wire.wires = map[string]int{ctlNode: nodeapi.VersionHomeEmpty}
	wire.homes = []string{config.HomesEFS}
	wire.mu.Unlock()

	node := newEFSHomes(config.NodeEFSHomesConfig{Region: region, FileSystemID: fsID})
	node.emptyDir = t.TempDir()

	discard := slog.New(slog.DiscardHandler)
	server := &operatorServer{jobs: unanswering{}, plane: liveEmptyPlane{socketPlane: socketPlane{wire}, node: node},
		log: discard, book: newAttachSessions(unanswering{}, discard), clock: time.Now,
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
	if err != nil || got.Open || got.Abandoned {
		t.Fatalf("RemoveHomeRemoval = %+v, %v; want the removal done", got, err)
	}

	t.Logf("MEASURED: the home removed from its operator's command in %s", time.Since(began).Round(time.Millisecond))

	// GONE BY EFS'S OWN WORD, by id.
	if _, err := client.DescribeAccessPoint(t.Context(), ap.ID); !errors.Is(err, awsefs.ErrAccessPointNotFound) {
		t.Fatalf("the access point %s after the removal: %v; want it not found", ap.ID, err)
	}

	asked := strconv.Itoa(len(wire.emptyAsked))
	t.Logf("the scripted wire was asked to empty %s times (the node's own emptying answered instead)", asked)
}
