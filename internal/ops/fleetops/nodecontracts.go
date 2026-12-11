package fleetops

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodecontracts"
	"github.com/junioryono/billet/internal/state"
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
	deployment, ok, err := state.PeekDeploymentID(cfg.Server.IdentityDir)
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

	read := time.Now()

	nodes, err := a.NodeGuestContracts(ctx)
	if err != nil {
		return fmt.Errorf("billet nodes contracts: read the nodes' guest contracts: %w", err)
	}

	doc := nodecontracts.Document{Deployment: deployment, Read: read, Nodes: documentNodes(nodes)}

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

// documentNodes are the ledger's hosts in the proof's words.
func documentNodes(nodes []alloc.NodeGuestContract) []nodecontracts.Node {
	out := make([]nodecontracts.Node, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, nodecontracts.Node{Name: n.Name, Provider: string(n.Provider), Contract: n.Contract,
			Live: n.Live, Decommissioned: n.Decommissioned, Released: n.Released})
	}

	return out
}
