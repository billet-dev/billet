package host

import (
	"context"
	"encoding/hex"
	"fmt"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/deploymentid"
)

// checkLambdaMicroVM is `billet check`'s word on a lambda-microvm node (ADR-057): its golden's
// billet, its gateway, its egress connector by the provider's own proof, and its image builder,
// each said, a failure of any failing the check, since a node's sessions need each proved. A
// maintenance probe (an upgrade's, or its rollback's validation) asks AWS nothing and fails on
// nothing of them, saying each: a gateway already down would otherwise roll back every upgrade,
// the one that would mend it among them.
func checkLambdaMicroVM(ctx context.Context, env cli.Env, cfg *config.Config, maintenanceProbe bool) error {
	proof, err := app.ProveLambdaMicroVMNode(ctx, cfg, deploymentid.Preflight, !maintenanceProbe)
	if err != nil {
		return err
	}

	b := cfg.Node.LambdaMicroVM

	say := func(what string, failed error, proved string) {
		if failed != nil {
			fmt.Fprintf(env.Stdout, "microvm  %s: FAILED: %v\n", what, failed)

			return
		}

		fmt.Fprintf(env.Stdout, "microvm  %s: %s\n", what, proved)
	}

	say("billet", proof.Billet, b.Build.Billet+" is linux/amd64, the billet every golden's image runs")
	var held string

	skipped := false

	if c := b.Gateway.Control; c != nil && proof.RemoteUnasked {
		fmt.Fprintf(env.Stdout, "microvm  gateway: at %s on another host, not asked during maintenance\n", c.Address)
		fmt.Fprintf(env.Stdout, "microvm  refusals: not proved, their gateway not asked during maintenance\n")

		skipped = true
	} else if c != nil {
		say("gateway", proof.Gateway, fmt.Sprintf("answers at %s with the key this node pins, identity %s, and "+
			"admits this node's key", c.Address, hex.EncodeToString(proof.Identity[:])))
		held = fmt.Sprintf("%d held from inside the gateway's unit on its own host (the instance metadata service, "+
			"loopback, its host's own addresses and the public addresses its file names, billet's state)",
			len(proof.Refusals))
	} else {
		say("gateway", proof.Gateway, fmt.Sprintf("answers on %s as %s, identity %s", b.Gateway.ControlSocket,
			b.Gateway.Account, hex.EncodeToString(proof.Identity[:])))
		held = fmt.Sprintf("%d held from inside the gateway's unit (the instance metadata service, loopback, this "+
			"host's own and public addresses, billet's state): %d by the unit, this host reaching them, and %d that "+
			"nothing on this host reaches", len(proof.Refusals), proof.ByUnit, proof.Unreached)
		if proof.PublicUnread {
			held += "; this host's public address not read during maintenance"
		}
	}

	if !skipped {
		say("refusals", proof.RefusalsErr, held)
	}

	if !proof.Asked {
		fmt.Fprintf(env.Stdout, "microvm  (the connector's and the image builder's AWS checks skipped during maintenance)\n")
	} else {
		say("connector", proof.Connector, proof.Version+" proved: ACTIVE, in one VPC whose DNS is off, "+
			"its groups letting out the gateway alone")
		say("builder", proof.Builder, b.Build.BuilderRole+" assumed by this node's credential; nothing created")
	}

	return lambdaMicroVMVerdict(env, proof, maintenanceProbe)
}

// lambdaMicroVMVerdict fails the check on any part unproved, unless in a maintenance probe, which
// says it and passes.
func lambdaMicroVMVerdict(env cli.Env, proof app.LambdaMicroVMProof, maintenanceProbe bool) error {
	err := proof.Err()

	switch {
	case err == nil:
		return nil
	case maintenanceProbe:
		fmt.Fprintf(env.Stdout, "microvm  (said, not failed, during maintenance: not every part this node's browser sessions need is proved)\n")

		return nil
	default:
		return fmt.Errorf("node.lambda_microvm: not every part this node's browser sessions need is proved: %w", err)
	}
}
