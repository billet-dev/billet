package fleetops

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/claimrecord"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodecontracts"
	"github.com/billet-dev/billet/internal/state"
)

// cmdNodesContracts says what the ledger records of every host's guest contract (#1710), and with
// --json writes it as the proof a split deployment's image reap reads (`billet images reap
// --proof`), with the deployment the ledger is bound to and when it was read. Read-only.
func cmdNodesContracts(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet nodes contracts", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	asJSON := fs.Bool("json", false, "write the proof `billet images reap --proof` reads, rather than a table")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	if cfg.Server == nil {
		return errors.New("billet nodes contracts: this command runs where the control plane's ledger is, and " +
			"this config has no server section")
	}

	db, err := app.OpenLedger(ctx, cfg, app.LedgerInspect)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	// THE DEPLOYMENT'S OWN IDENTITY, the one a node beside it adopts, read without minting one; and
	// a ledger bound to another refuses, since its nodes would be some other deployment's.
	deployment, ok, err := state.PeekServerDeploymentID(cfg.Server.IdentityDir, cfg.Server.DeploymentID)
	switch {
	case err != nil:
		return fmt.Errorf("billet nodes contracts: read this deployment's identity: %w", err)
	case !ok:
		return errors.New("billet nodes contracts: this deployment has no identity yet, so no proof can name it; " +
			"start the control plane first")
	}

	bound, err := db.DeploymentBinding(ctx)
	if err != nil {
		return fmt.Errorf("billet nodes contracts: read the deployment this ledger is bound to: %w", err)
	}

	if bound != "" && bound != deployment {
		return fmt.Errorf("billet nodes contracts: this ledger is bound to deployment %s, not this host's %s",
			bound, deployment)
	}

	a, err := app.NewAllocator(cfg, db)
	if err != nil {
		return err
	}

	// ONLY THE CONTROLLER THAT HOLDS THE CLAIM NOW WRITES A PROOF: a ledger a stopped controller
	// left, a host a controller moved from, or a standby's copy holds nodes at contracts no one
	// is updating, which would hide a node below the reap's that the word never could.
	epoch, err := proveHeldClaim(ctx, a, deployment)
	if err != nil {
		return err
	}

	read := time.Now()

	nodes, err := a.NodeGuestContracts(ctx)
	if err != nil {
		return fmt.Errorf("billet nodes contracts: read the nodes' guest contracts: %w", err)
	}

	doc := nodecontracts.Document{Deployment: deployment, Epoch: epoch, Read: read, Nodes: documentNodes(nodes)}

	if *asJSON {
		return nodecontracts.Write(env.Stdout, doc)
	}

	fmt.Fprintf(env.Stdout, "deployment %s, read %s\n", deployment, read.UTC().Format(time.RFC3339))

	for _, n := range doc.Nodes {
		contract := n.Contract
		if contract == "" {
			contract = "-"
		}

		standing := "registered"

		switch {
		case n.Released:
			standing = "released"
		case n.Decommissioned:
			standing = "decommissioned"
		case !n.Live:
			standing = "not registered"
		}

		fmt.Fprintf(env.Stdout, "  %-32s %-12s contract %-4s %s\n", n.Name, n.Provider, contract, standing)
	}

	return nil
}

// controllerClaimDir is where this host's controller records its claim (claimrecord.Dir); a test
// points it at a directory of its own.
var controllerClaimDir = claimrecord.Dir

// proveHeldClaim proves this host's billet server holds deployment's controller claim now, as the
// sealing key commands prove it (#1530): its record, its process running, no standby, at the
// epoch the ledger holds; anything less refuses, since the reap then has the operator's word.
func proveHeldClaim(ctx context.Context, a *alloc.Allocator, deployment string) (int64, error) {
	record, err := claimrecord.Read(controllerClaimDir)
	if err == nil && record.Deployment != deployment {
		err = fmt.Errorf("%w: its record is deployment %s's, not %s's", claimrecord.ErrNotProved,
			record.Deployment, deployment)
	}

	if err == nil {
		err = claimrecord.Prove(record)
	}

	if err != nil {
		return 0, fmt.Errorf("billet nodes contracts: a proof is written only where this deployment's controller "+
			"runs and holds the claim, and that could not be told here (%w); run it on the host whose billet server "+
			"holds the claim, or give the reap --no-node-runs-below instead", err)
	}

	if record.Standby {
		return 0, fmt.Errorf("billet nodes contracts: this host's billet server (%s) is a standby, whose ledger is "+
			"no proof; run it on the host whose billet server holds the claim", claimrecord.Describe(record))
	}

	holder, epoch, err := a.ControllerClaim(ctx)
	if err != nil {
		return 0, fmt.Errorf("billet nodes contracts: read the controller claim: %w", err)
	}

	if epoch == 0 || epoch != record.Epoch {
		return 0, fmt.Errorf("billet nodes contracts: the ledger's controller claim is %q at epoch %d, and this "+
			"host's billet server (%s) recorded epoch %d; run it on the host whose billet server holds the claim",
			holder, epoch, claimrecord.Describe(record), record.Epoch)
	}

	return epoch, nil
}

// documentNodes are the ledger's hosts in the proof's words.
func documentNodes(nodes []alloc.NodeGuestContract) []nodecontracts.Node {
	out := make([]nodecontracts.Node, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, nodecontracts.Node{Name: n.Name, Provider: string(n.Provider), Contract: n.Contract,
			Live: n.Live, Decommissioned: n.Decommissioned, Released: n.Released})
	}

	return out
}
