package fleetops

import (
	"bytes"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/claimrecord"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodecontracts"
	"github.com/billet-dev/billet/internal/state"
)

// THE CONTROLLER THAT HOLDS THE CLAIM WRITES THE PROOF A SPLIT DEPLOYMENT'S REAP READS (#1710): every
// host the ledger records, with the contract it said, as of when it was read, under the deployment's
// identity and the claim's epoch, which the reap's own reader takes as a proof; and a host whose
// billet server is not proved holding the claim now (no record, a standby, another epoch) writes
// none, since a ledger no controller updates would hide a node below the reap's contract.
//
// Not parallel: it points the package's claim directory at its own.
func TestOnlyTheControllerHoldingTheClaimWritesTheProof(t *testing.T) {
	stateDir := t.TempDir()
	cfgPath := writeCAConfig(t, stateDir)
	ctx := t.Context()

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// THE IDENTITY A CONTROLLER MINTS AT ITS FIRST START, AND THE CLAIM IT TAKES.
	deployment, err := state.DeploymentID(cfg.Server.IdentityDir)
	if err != nil {
		t.Fatal(err)
	}

	controller, err := state.Open(ctx, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = controller.Close() })

	claim, err := controller.ClaimController(ctx, "this host", deployment)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}

	epoch := claim.Epoch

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

	saved := controllerClaimDir
	t.Cleanup(func() { controllerClaimDir = saved })

	write := func(record *claimrecord.Record) (string, error) {
		t.Helper()

		controllerClaimDir = t.TempDir()
		if record != nil {
			if err := claimrecord.Write(controllerClaimDir, *record); err != nil {
				t.Fatal(err)
			}
		}

		var out bytes.Buffer
		err := Nodes(ctx, cli.Env{Stdout: &out, Stderr: &out}, []string{"contracts", "--config", cfgPath, "--json"})

		return out.String(), err
	}

	// NO RECORD OF A RUNNING CONTROLLER HERE, WHICH IS ANY PLATFORM'S: no proof.
	if out, err := write(nil); err == nil || strings.Contains(out, nodecontracts.Format) {
		t.Errorf("no record: wrote %q, %v; want no proof", out, err)
	}

	// A RECORD NAMES ITS PROCESS BY /proc, WHICH LINUX ALONE HAS.
	if runtime.GOOS != "linux" {
		t.Skip("a controller's claim record is proved from /proc, which only Linux has")
	}

	held, err := claimrecord.Self(deployment, epoch, "")
	if err != nil {
		t.Fatal(err)
	}

	before := time.Now()

	out, err := write(&held)
	if err != nil {
		t.Fatalf("billet nodes contracts --json: %v\n%s", err, out)
	}

	doc, err := nodecontracts.Read(strings.NewReader(out), deployment, time.Now())
	if err != nil {
		t.Fatalf("the proof does not read as one: %v\n%s", err, out)
	}

	if doc.Read.Before(before.Add(-time.Second)) || doc.Epoch != epoch || len(doc.Nodes) != 1 ||
		doc.Nodes[0] != (nodecontracts.Node{Name: "fc1", Provider: "firecracker", Contract: "9", Live: true}) {
		t.Errorf("the proof says %+v, want fc1 at contract 9, read now at epoch %d", doc, epoch)
	}

	standby, err := claimrecord.Self(deployment, 0, "")
	if err != nil {
		t.Fatal(err)
	}

	stale, err := claimrecord.Self(deployment, epoch+1, "")
	if err != nil {
		t.Fatal(err)
	}

	for name, record := range map[string]*claimrecord.Record{
		"a standby":     &standby,
		"another epoch": &stale,
	} {
		if out, err := write(record); err == nil || strings.Contains(out, nodecontracts.Format) {
			t.Errorf("%s: wrote %q, %v; want no proof", name, out, err)
		}
	}
}
