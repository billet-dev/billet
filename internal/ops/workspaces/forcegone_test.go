package workspaces

import (
	"bytes"
	"database/sql"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/workspace"
)

// force-gone SAYS IT LEADS TO A DELETION WHERE IT IS ASKED (#2336), and what a VMM still running would lose; one that
// left no disk another host could discard says nothing of one.
func TestForceGoneSaysTheRootDiskGoes(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	printForcedGone(&out, workspace.Compute{ID: "c1", Node: "h1", StoreID: "ceph:fsid/pool",
		Kind: workspace.KindWorkspace, Provider: config.ProviderFirecracker, Phase: workspace.PhaseGone, GoneProof: workspace.ProofOperatorForced})

	for _, want := range []string{"Released compute c1 on h1", "Its root disk will be discarded from ceph:fsid/pool",
		"its checkout is kept", "that VMM loses its root disk: power the host off"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("force-gone said %q, want it to say %q", out.String(), want)
		}
	}

	out.Reset()
	printForcedGone(&out, workspace.Compute{ID: "c1", Node: "h1", StoreID: "lambda-microvm:1:us",
		Provider: config.ProviderLambdaMicroVM, Phase: workspace.PhaseGone, GoneProof: workspace.ProofOperatorForced})

	if strings.Contains(out.String(), "discarded") {
		t.Errorf("a compute with no root disk was said to lose a disk: %q", out.String())
	}

	out.Reset()
	printForcedGone(&out, workspace.Compute{ID: "c1", Node: "h1", StoreID: "ceph:fsid/pool",
		Kind: workspace.KindGoldenBuild, Provider: config.ProviderFirecracker, Phase: workspace.PhaseGone,
		GoneProof: workspace.ProofOperatorForced})

	if !strings.Contains(out.String(), "will be discarded") || strings.Contains(out.String(), "checkout") {
		t.Errorf("a golden's builder was said to keep a checkout: %q", out.String())
	}

	out.Reset()
	printForcedGone(&out, workspace.Compute{ID: "c1", Node: "h1", StoreID: "ceph:fsid/pool",
		Kind: workspace.KindWorkspace, Provider: config.ProviderFirecracker, Phase: workspace.PhaseGone,
		GoneProof: workspace.ProofInventoryAbsent})

	if !strings.Contains(out.String(), "was already proved gone (inventory_absent)") ||
		strings.Contains(out.String(), "Released") || strings.Contains(out.String(), "will be discarded") {
		t.Errorf("a compute its own host proved gone was said %q", out.String())
	}
}

// THE COMMAND SAYS IT OF THE COMPUTE AS ITS ASSERTION LEFT IT (#2336), never as it was read before.
func TestForceGoneSaysWhatItsAssertionLedTo(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	cfgPath, stateDir := goldenHost(t)
	ledgertest.Seed(t, stateDir)

	db, err := state.Open(ctx, stateDir)
	if err != nil {
		t.Fatal(err)
	}

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.RegisterNode(ctx, alloc.NodeRegistration{Name: "h1", Incarnation: "one", Provider: config.ProviderFirecracker,
		VCPU: 8, Memory: 16 * config.GiB, RunsWorkspaces: true, WireMin: nodeapi.MinVersion, WireMax: nodeapi.Version,
		WireVersion: nodeapi.Version}); err != nil {
		t.Fatal(err)
	}

	id := strings.Repeat("c", 32)

	if err := db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO workspace_computes
			(id, kind, node, provider, store_id, vcpu, memory, phase, created_at)
			VALUES ('`+id+`', 'browser_session', 'h1', 'firecracker', 'ceph:fsid/pool', 1, 1, 'running', 't')`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := a.Decommission(ctx, alloc.DecommissionRequest{Node: "h1", Actor: "ops", Force: true}); err != nil {
		t.Fatal(err)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer

	if err := forceGone(ctx, cli.Env{Stdout: &out, Stderr: &out}, []string{id, "--by", "ops", "--config", cfgPath}); err != nil {
		t.Fatalf("force-gone: %v\n%s", err, out.String())
	}

	if !strings.Contains(out.String(), "Released compute "+id) || !strings.Contains(out.String(), "will be discarded from ceph:fsid/pool") {
		t.Errorf("force-gone said %q, want the release and the disk it leads to discarding", out.String())
	}
}
