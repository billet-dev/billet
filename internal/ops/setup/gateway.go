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
	if len(args) > 0 && args[0] == "check" {
		return gatewayCheck(env, args[1:])
	}

	if len(args) > 0 && args[0] == "held" {
		return gatewayHeld(ctx, env, args[1:])
	}

	if len(args) > 0 && args[0] == "applied" {
		return gatewayApplied(ctx, env, args[1:])
	}

	if len(args) == 0 || args[0] != "serve" {
		return errors.New("usage: billet gateway serve --config gateway.yaml, billet gateway check --config " +
			"gateway.yaml, billet gateway held, or billet gateway applied")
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

// gatewayCheck is `billet gateway check`: whether the gateway would take its file, by its own
// validation and the checks of its start (#2200), which the unit's reload runs before it signals the
// gateway, so a reload of a file it would not take fails rather than leaving the nodes it admitted.
// It says nothing of what a running gateway admits.
func gatewayCheck(env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet gateway check", env.Stdout)
	path := fs.String("config", "", "the gateway's own config file, never a billet.yaml")
	digests := fs.Bool("digests", false, "print the file's digests as `billet gateway applied` prints a running gateway's, "+
		"and nothing else")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *path == "" {
		return errors.New("billet gateway check: --config names the gateway's file")
	}

	cfg, err := config.LoadGateway(*path)
	if err != nil {
		return fmt.Errorf("billet gateway check: %w", err)
	}

	if err := app.CheckGateway(cfg); err != nil {
		return fmt.Errorf("billet gateway check: %w", err)
	}

	if *digests {
		full, restart, err := cfg.Digests()
		if err != nil {
			return fmt.Errorf("billet gateway check: %w", err)
		}

		_, err = fmt.Fprintf(env.Stdout, "applied %x\nrestart %x\n", full, restart)

		return err
	}

	_, err = fmt.Fprintf(env.Stdout, "%s: a file the gateway would take, naming %d nodes on other hosts; a running "+
		"gateway's journal says what it admits\n", *path, len(cfg.Nodes))

	return err
}

// gatewayHeld is `billet gateway held`: how many sessions the gateway on this host holds, every
// node's, asked on its control socket, which a restart of it would end (#2200). Its host's converge
// restarts a running gateway only on its answer of none. It prints `held N` and fails where the
// gateway could not say, which is never none.
func gatewayHeld(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet gateway held", env.Stdout)
	socket := fs.String("socket", "/run/billet-gateway/control.sock", "the gateway's control socket")
	account := fs.String("account", "billet-gateway", "the account the gateway runs as, which holds the socket")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	held, err := app.GatewayHeld(ctx, *socket, *account)
	if err != nil {
		return fmt.Errorf("billet gateway held: could not tell how many sessions the gateway holds: %w", err)
	}

	_, err = fmt.Fprintf(env.Stdout, "held %d\n", held)

	return err
}

// gatewayApplied is `billet gateway applied`: the digests of the file the gateway on this host runs,
// asked on its control socket (#2200), as `billet gateway check --digests` prints a file's: its
// host's converge reloads it until the two agree. It fails where the gateway could not say.
func gatewayApplied(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet gateway applied", env.Stdout)
	socket := fs.String("socket", "/run/billet-gateway/control.sock", "the gateway's control socket")
	account := fs.String("account", "billet-gateway", "the account the gateway runs as, which holds the socket")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	full, restart, err := app.GatewayApplied(ctx, *socket, *account)
	if err != nil {
		return fmt.Errorf("billet gateway applied: could not tell what the gateway runs: %w", err)
	}

	_, err = fmt.Fprintf(env.Stdout, "applied %x\nrestart %x\n", full, restart)

	return err
}
