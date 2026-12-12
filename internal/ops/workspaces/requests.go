package workspaces

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// `billet workspaces goldens requests [ls|approve|refuse]` (#1588): the requests people made for
// a repository's first golden, which an operator approves by building it, or refuses.

const requestsUsage = "billet workspaces goldens requests [ls [--all]] | approve <request> --image IMAGE " +
	"--vcpu N --memory SIZE [network flags] [--by NAME] | refuse <request> --reason TEXT [--by NAME]"

// goldenRequests is `billet workspaces goldens requests`.
func goldenRequests(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return listGoldenRequests(ctx, env, args)
	}

	switch args[0] {
	case "ls", "list":
		return listGoldenRequests(ctx, env, args[1:])
	case "approve":
		return approveGoldenRequest(ctx, env, args[1:])
	case "refuse":
		return refuseGoldenRequest(ctx, env, args[1:])
	}

	return fmt.Errorf("unknown goldens requests command %q; usage: %s", args[0], requestsUsage)
}

// listGoldenRequests prints the open requests, or every one with --all, newest first.
func listGoldenRequests(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces goldens requests", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	all := fs.Bool("all", false, "include requests that ended: built, failed, refused or withdrawn")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	// ONLY READS, so the ledger is opened to be read.
	a, closeDB, err := app.OpenReport(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	list, err := a.GoldenRequests(ctx, *all, listLimit)
	if err != nil {
		return err
	}

	printGoldenRequests(env.Stdout, list)

	return nil
}

// printGoldenRequests prints requests for an operator, the requester's note always quoted.
func printGoldenRequests(out io.Writer, list []workspace.GoldenRequest) {
	if len(list) == 0 {
		fmt.Fprintln(out, "No golden requests.")

		return
	}

	w := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "REQUEST\tREPOSITORY\tASKED BY\tASKED\tSTATE\tGOLDEN\tDECIDED BY\tDETAIL\tNOTE")

	for i := range list {
		r := &list[i]

		note := "-"
		if r.Note != "" {
			note = fmt.Sprintf("%q", r.Note)
		}

		fmt.Fprintf(w, "%s\t%s\t%s (%d)\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Scope, r.RequestedBy, r.RequestedByID,
			r.RequestedAt, r.State, dash(r.GoldenID), dash(r.DecidedBy), printable(dash(r.Detail)), note)
	}

	_ = w.Flush()
}

// approveGoldenRequest approves a request by building its repository's golden.
func approveGoldenRequest(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces goldens requests approve", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	image := fs.String("image", "", "the image the golden boots, one server.workspaces.golden_images names (required)")
	vcpu := fs.Int("vcpu", 0, "the golden's vCPUs, and every workspace's restored from it (required)")
	memory := fs.String("memory", "", "the golden's memory, such as 8GiB (required)")
	by := fs.String("by", "", "who approves it, recorded with the request and the build")

	var egress egressFlag

	var ports portsFlag

	fs.Var(&egress, "egress", "as `goldens build --egress`: the golden's default network, replacing the "+
		"declaration's (repeatable)")
	fs.Var(&ports, "preview-port", "as `goldens build --preview-port` (repeatable)")
	empty := fs.Bool("empty-network", false, "as `goldens build --empty-network`")
	level := fs.String("egress-level", "", "as `goldens build --egress-level`")
	packages := fs.String("package-managers", "", "as `goldens build --package-managers`")

	id, err := cli.ParseWithName(fs, args)
	if err != nil {
		return err
	}

	if workspace.CheckID(id) != nil {
		return errors.New("usage: " + requestsUsage + ": a request is named by its id, 32 lowercase hexadecimal " +
			"digits (`billet workspaces goldens requests` prints it)")
	}

	shape, err := egressShape(*level, *packages)
	if err != nil {
		return err
	}

	if *empty && (egress.set || ports.set || shape.set) {
		return errors.New("--empty-network names a network of nothing, and --egress, --preview-port, " +
			"--egress-level or --package-managers names something of it")
	}

	mem, err := config.ParseByteSize(*memory)
	if err != nil {
		return fmt.Errorf("--memory: %w", err)
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	var block *config.WorkspacesConfig
	if cfg.Server != nil {
		block = cfg.Server.Workspaces
	}

	a, _, closeDB, err := app.OpenOperatorWith(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeDB()

	// THE ADMISSION AN OPERATOR'S OWN BUILD TAKES, its declaration read at the default branch;
	// the ledger records the golden with the request's move, or nothing.
	built, err := workspacectl.ApproveGoldenRequest(ctx, block, app.NewWorkspaceAccess(cfg), a, id,
		alloc.GoldenBuildRequest{Image: *image, VCPU: *vcpu, Memory: mem,
			Network: buildNetwork(egress, ports, *empty, shape)}, operatorName(*by))
	if err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Approved request %s:\n", id)
	for i := range built {
		g := &built[i]
		fmt.Fprintf(env.Stdout, "  recorded golden %s of %s (%d vCPU, %s) on %s; the control plane builds and "+
			"publishes it.\n", g.ID, g.Scope, g.VCPU, g.Memory, g.Node)
	}

	return nil
}

// refuseGoldenRequest refuses a request not yet decided, for a reason its requester reads.
func refuseGoldenRequest(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces goldens requests refuse", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	reason := fs.String("reason", "", "why, which its requester reads (required)")
	by := fs.String("by", "", "who refuses it, recorded with the request")

	id, err := cli.ParseWithName(fs, args)
	if err != nil {
		return err
	}

	if workspace.CheckID(id) != nil {
		return errors.New("usage: " + requestsUsage + ": a request is named by its id")
	}

	if strings.TrimSpace(*reason) == "" {
		return errors.New("--reason is required: its requester reads it")
	}

	a, _, closeDB, err := app.OpenOperator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	refused, err := a.RefuseGoldenRequest(ctx, id, operatorName(*by), *reason)
	if err != nil {
		return err
	}

	if !refused {
		r, err := a.GoldenRequest(ctx, id)
		if err != nil {
			return err
		}

		return fmt.Errorf("request %s is %s, and only a request not yet decided is refused", id, r.State)
	}

	fmt.Fprintf(env.Stdout, "Refused request %s; its requester reads why.\n", id)

	return nil
}
