package fleetops

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodecontracts"
	"github.com/junioryono/billet/internal/state"
)

// THE CONTROLLER WRITES THE PROOF A SPLIT DEPLOYMENT'S REAP READS (#1710): every host the ledger
// records, with the contract it said, as of when it was read, under the deployment the ledger is
// bound to, which the reap's own reader takes as a proof.
func TestTheControllerWritesTheProofTheReapReads(t *testing.T) {
	stateDir := t.TempDir()
	cfgPath := writeCAConfig(t, stateDir)
	ctx := t.Context()

	a, closeDB, err := ControlPlaneAllocator(ctx, cfgPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	if _, err := a.RegisterNode(ctx, alloc.NodeRegistration{
		Name: "fc1", Provider: config.ProviderFirecracker, VCPU: 2, Memory: 8 * config.GiB, GuestContract: "9",
	}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	closeDB()

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// THE IDENTITY A CONTROLLER MINTS AT ITS FIRST START.
	deployment, err := state.DeploymentID(cfg.Server.IdentityDir)
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer

	before := time.Now()
	if err := Nodes(ctx, cli.Env{Stdout: &out, Stderr: &out}, []string{"contracts", "--config", cfgPath, "--json"}); err != nil {
		t.Fatalf("billet nodes contracts --json: %v\n%s", err, out.String())
	}

	doc, err := nodecontracts.Read(strings.NewReader(out.String()), deployment, time.Now())
	if err != nil {
		t.Fatalf("the proof does not read as one: %v\n%s", err, out.String())
	}

	if doc.Read.Before(before.Add(-time.Second)) || len(doc.Nodes) != 1 ||
		doc.Nodes[0] != (nodecontracts.Node{Name: "fc1", Provider: "firecracker", Contract: "9", Live: true}) {
		t.Errorf("the proof says %+v, want fc1 at contract 9, read now", doc)
	}
}
