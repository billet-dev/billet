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
// each said, a failure of any failing the check, since a node of them serves no session. A
// maintenance probe asks AWS nothing and says so.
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
	say("gateway", proof.Gateway, fmt.Sprintf("answers on %s as %s, identity %s", b.Gateway.ControlSocket,
		b.Gateway.Account, hex.EncodeToString(proof.Identity[:])))

	if !proof.Asked {
		fmt.Fprintf(env.Stdout, "microvm  (the connector's and the image builder's AWS checks skipped during maintenance)\n")
	} else {
		say("connector", proof.Connector, proof.Version+" proved: ACTIVE, in one VPC whose DNS is off, "+
			"its groups letting out the gateway alone")
		say("builder", proof.Builder, b.Build.BuilderRole+" assumed by this node's credential; nothing created")
	}

	if err := proof.Err(); err != nil {
		return fmt.Errorf("node.lambda_microvm: this node would serve no browser session: %w", err)
	}

	return nil
}
