package guest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/signal"
	"syscall"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/guestclone"
	"github.com/billet-dev/billet/internal/guestgolden"
	"github.com/billet-dev/billet/internal/guestsetup"
)

// setup is `billet guest setup`: a workspace restored from the deployment's base golden runs
// its repository's setup once its checkout is cloned (#1588). `asked` records that it was
// asked, before its unit starts, so the guest never answers a setup it was asked for as one
// it was not; `run` runs it.
func setup(ctx context.Context, env cli.Env, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "asked":
			return setupAsked(env, args[1:])
		case "run":
			return setupRun(ctx, env, args[1:])
		}
	}

	return errors.New("usage: billet guest setup <asked|run> [flags] (run inside a workspace's VM)")
}

// setupAsked records a setup as running, which its run replaces with what became of it; with
// --not-started, a setup asked for that its guest could not start.
func setupAsked(env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest setup asked", env.Stdout)
	status := fs.String("status", guestsetup.StatusPath, "where what became of the setup is recorded")
	notStarted := fs.Bool("not-started", false, "the setup was asked for and could not be started")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *notStarted {
		return guestsetup.WriteStatus(*status, guestsetup.Record{State: guestsetup.StateFailed,
			Reason: guestsetup.ReasonNotStarted})
	}

	return guestsetup.WriteStatus(*status, guestsetup.Record{State: guestsetup.StateRunning})
}

// setupRun is `billet guest setup run`, which the workspace's start runs as a unit of its own
// once its checkout is cloned, its secrets and its previews' URLs are in place: what the
// repository's .billet/golden.yaml declares at the cloned commit, as the workspace's account,
// on the workspace's own network. It exits 0 whatever became of the setup: one that failed
// leaves the workspace as it is, its terminal and its agent included, and says so.
func setupRun(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest setup run", env.Stdout)
	link := fs.String("checkout", defaultCheckoutLink, "the workspace's checkout, or the link to it")
	dir := fs.String("clone-dir", guestclone.DefaultDir, "where the clone's outcome is recorded")
	status := fs.String("status", guestsetup.StatusPath, "where what became of the setup is recorded")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	log := slog.New(slog.NewTextHandler(env.Stderr, nil))
	// A RECORD THAT COULD NOT BE WRITTEN IS SAID IN THE JOURNAL: the setup goes on, and its
	// service answers whatever was last written, which is never this.
	write := func(r guestsetup.Record) error {
		err := guestsetup.WriteStatus(*status, r)
		if err != nil {
			log.Warn("what became of the repository's setup could not be recorded", "state", r.State, "error", err)
		}

		return err
	}

	checkout, err := resolveCheckout(*link)
	if err != nil {
		log.Warn("the workspace's checkout could not be found, so its setup does not run", "error", err)

		return write(guestsetup.Record{State: guestsetup.StateFailed, Reason: guestsetup.ReasonCheckoutUnread})
	}

	steps := setupSteps(*dir, checkout)
	steps.Write = write

	rec := guestgolden.Setup(ctx, checkout, steps)

	log.Info("the repository's setup ended", "state", rec.State, "reason", rec.Reason, "step", rec.Step,
		"seconds", rec.Seconds)

	return nil
}

// setupSteps are the steps of a workspace's setup in its guest: the clone's outcome for the
// commit, git's own read of the declaration at it, the guest's dockerd and the docker CLI,
// the warm-up as the workspace's account (BILLET_WORKSPACE_SETUP=1, never a golden build's
// marker), the start as the golden's start starts it, and probes on the guest's loopback.
func setupSteps(cloneDir, checkout string) guestgolden.SetupSteps {
	return guestgolden.SetupSteps{
		Cloned: func() (string, error) {
			o, err := guestclone.ReadOutcome(cloneDir)
			if err != nil {
				return "", err
			}

			if o.State != guestclone.Cloned {
				return "", fmt.Errorf("the clone is %s", o.State)
			}

			return o.Commit, nil
		},
		Declaration: func(ctx context.Context, commit string) ([]byte, error) {
			return guestclone.ReadFile(ctx, checkout, commit, goldenspec.Path, guestclone.Options{})
		},
		Docker: func(compose goldenspec.Compose, checkout string) guestgolden.Docker {
			return &dockerCLI{bin: "/usr/bin/docker", compose: compose, checkout: checkout,
				startPlain: true}
		},
		Probe: probeLoopback,
		WarmUp: func(ctx context.Context, argv []string, checkout string) error {
			return warmUp(ctx, systemctlRun, argv, checkout, defaultSecretsUser, []string{
				"BILLET_WORKSPACE_SETUP=1", "BILLET_CHECKOUT=" + checkout,
			})
		},
		Start: func(ctx context.Context, argv []string, checkout string) error {
			_, err := startArgv(ctx, systemctlRun, argv, checkout, defaultSecretsUser, false)

			return err
		},
	}
}
