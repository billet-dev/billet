package setup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// Gateway is `billet gateway`: the deployment's gateway for managed browser sessions (ADR-057), the
// one way a Lambda MicroVM's session reaches out, run as an account of its own beside the node.
// ready tells the service manager it serves, as cmd/billet hands it. A SIGHUP (`systemctl reload
// billet-gateway`) reads its file again for the nodes its remote control channel admits (#2200).
func Gateway(ctx context.Context, env cli.Env, args []string, ready func() error) error {
	if len(args) == 0 || args[0] != "serve" {
		return errors.New("usage: billet gateway serve --config gateway.yaml")
	}

	fs := cli.NewFlagSet("billet gateway serve", env.Stdout)
	path := fs.String("config", "", "the gateway's own config file, never a billet.yaml")

	if err := cli.Parse(fs, args[1:]); err != nil {
		return err
	}

	if *path == "" {
		return errors.New("billet gateway serve: --config names the gateway's file: where sessions reach it, its " +
			"state directory, its nodes' control socket, and its resolvers")
	}

	cfg, err := config.LoadGateway(*path)
	if err != nil {
		return fmt.Errorf("billet gateway serve: %w", err)
	}

	reloads, stop := app.GatewayHangups(ctx)
	defer stop()

	return app.ServeGateway(ctx, cfg, slog.Default(), app.GatewayRun{Ready: ready, Reloads: reloads,
		Reread: func() (*config.GatewayConfig, error) { return config.LoadGateway(*path) }})
}
