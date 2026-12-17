package host

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// NodeGatewayKey is `billet node gateway-key` (#2200): the SHA-256 of the key this node presents to
// a gateway on another host, made at its first asking and never replaced but by a rotation, which
// the gateway's file lists under nodes. `rotate` makes the next key and prints its digest, for the
// gateway's file to list beside the current one; `rotate --promote` makes it the node's own once
// the gateway is proved to admit it.
func NodeGatewayKey(ctx context.Context, env cli.Env, args []string) error {
	return nodeGatewayKey(ctx, env, args, config.Load)
}

func nodeGatewayKey(ctx context.Context, env cli.Env, args []string, load func(string) (*config.Config, error)) error {
	if len(args) > 0 && args[0] == "rotate" {
		return nodeGatewayKeyRotate(ctx, env, args[1:], load)
	}

	flags := cli.NewFlagSet("billet node gateway-key", env.Stdout)
	cfgPath := cli.AddConfigFlag(flags)

	if err := cli.Parse(flags, args); err != nil {
		return err
	}

	if flags.NArg() != 0 {
		return fmt.Errorf("billet node gateway-key: %q is not a subcommand; the one there is is rotate", flags.Arg(0))
	}

	cfg, err := gatewayKeyConfig("billet node gateway-key", *cfgPath, load)
	if err != nil {
		return err
	}

	digest, err := app.NodeGatewayKey(cfg, false)
	if err != nil {
		return fmt.Errorf("billet node gateway-key: %w", err)
	}

	_, err = fmt.Fprintf(env.Stdout, "%x\n", digest)

	return err
}

// gatewayKeyConfig is the node's configuration at path, one whose gateway is on another host.
func gatewayKeyConfig(command, path string, load func(string) (*config.Config, error)) (*config.Config, error) {
	cfg, err := load(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", command, err)
	}

	if cfg.Node == nil || cfg.Node.LambdaMicroVM == nil || cfg.Node.LambdaMicroVM.Gateway.Control == nil {
		return nil, errors.New(command + ": node.lambda_microvm.gateway names no control on another host, " +
			"whose gateway alone a node presents a key to")
	}

	return cfg, nil
}

// nodeGatewayKeyRotate is `billet node gateway-key rotate`.
func nodeGatewayKeyRotate(ctx context.Context, env cli.Env, args []string,
	load func(string) (*config.Config, error),
) error {
	flags := cli.NewFlagSet("billet node gateway-key rotate", env.Stdout)
	cfgPath := cli.AddConfigFlag(flags)
	promote := flags.Bool("promote", false,
		"make the next key this node's own, once its gateway is proved to admit it")

	if err := cli.Parse(flags, args); err != nil {
		return err
	}

	cfg, err := gatewayKeyConfig("billet node gateway-key rotate", *cfgPath, load)
	if err != nil {
		return err
	}

	if *promote {
		digest, err := app.PromoteNodeGatewayKey(ctx, cfg)
		if err != nil {
			return fmt.Errorf("billet node gateway-key rotate --promote: %w", err)
		}

		_, err = fmt.Fprintf(env.Stdout, "%x\nthis node presents it from its next request; the gateway's file "+
			"may now list it alone\n", digest)

		return err
	}

	digest, err := app.NodeGatewayKey(cfg, true)
	if err != nil {
		return fmt.Errorf("billet node gateway-key rotate: %w", err)
	}

	_, err = fmt.Fprintf(env.Stdout, "%x\nlist it beside this node's key in the gateway's file, `systemctl reload "+
		"billet-gateway`, then `billet node gateway-key rotate --promote --config %s`\n", digest, shellQuote(*cfgPath))

	return err
}

// shellQuote is s as one word of a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
