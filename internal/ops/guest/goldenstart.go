package guest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/guestgolden"
)

// goldenStart is `billet guest golden start`, which a workspace restored from an
// application's golden runs as a unit of its own once its checkout, its secrets and its
// previews' URLs are in place (#518): it starts the checkout services from the golden's own
// declaration, waits for the stack to be healthy within start.timeout, and writes what became
// of it, the guest's word, which decides nothing. It exits 0 whatever became of the stack: a
// stack that failed leaves the workspace as it is, its terminal and its agent included.
func goldenStart(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest golden start", env.Stdout)
	link := fs.String("checkout", defaultCheckoutLink, "the workspace's checkout, or the link to it")
	specPath := fs.String("spec", guestgolden.SpecPath, "the declaration the golden was built from")
	statusPath := fs.String("status", guestgolden.StatusPath, "where what became of the stack is written")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	log := slog.New(slog.NewTextHandler(env.Stderr, nil))
	write := func(s guestgolden.StackStatus) error { return guestgolden.WriteStatus(*statusPath, s) }

	spec, err := guestgolden.ReadSpec(*specPath)
	if err != nil {
		log.Warn("the golden's declaration could not be read, so its stack is not started", "error", err)

		return write(guestgolden.StackStatus{State: guestgolden.StackFailed})
	}

	checkout, err := resolveCheckout(*link)
	if err != nil {
		log.Warn("the workspace's checkout could not be found, so its stack is not started", "error", err)

		return write(guestgolden.StackStatus{State: guestgolden.StackFailed})
	}

	status := guestgolden.Start(ctx, spec, checkout, guestgolden.StartSteps{
		Docker: func(compose goldenspec.Compose, checkout string) guestgolden.StartDocker {
			return &dockerCLI{bin: "/usr/bin/docker", compose: compose, checkout: checkout, daemonJSON: dockerDaemonJSON}
		},
		Run: func(ctx context.Context, argv []string, checkout string, watch bool) (guestgolden.StartUnit, error) {
			return startArgv(ctx, systemctlRun, argv, checkout, defaultSecretsUser, watch)
		},
		Probe: probeLoopback,
		Write: write,
	})

	log.Info("the application's stack is started", "state", status.State, "seconds", status.Seconds)

	return nil
}

// resolveCheckout is the checkout link names: an absolute, clean path under the workspaces'
// root, which the guest's start pointed the link at.
func resolveCheckout(link string) (string, error) {
	dir, err := filepath.EvalSymlinks(link)
	if err != nil {
		return "", err
	}

	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || !strings.HasPrefix(dir, "/work/") {
		return "", errors.New("the checkout link names no workspace's checkout")
	}

	return dir, nil
}

// UpServices starts the named services, none they depend on, nothing built and nothing
// pulled: in a workspace, what they depend on is the golden's warm stack, and their images
// are the golden's bytes, whatever pull policy the checkout's compose file names.
func (d *dockerCLI) UpServices(ctx context.Context, services []string) error {
	_, err := d.run(ctx, d.composeArgs(append([]string{"up", "--detach", "--no-deps", "--no-build", "--pull", "never"},
		services...)...)...)

	return err
}

// startArgv starts argv in checkout as account, as a transient systemd service of its own,
// and does not wait for it: what a workspace's start runs (a host process its application
// needs) runs on once it is started. Its words are never expanded by systemd. A watched unit is
// kept once it ends, failed or not, so its result can be read, until the start releases it; an
// unwatched one is let go by systemd as it ends (#518).
func startArgv(ctx context.Context, run commandRun, argv []string, checkout, account string, watch bool,
) (guestgolden.StartUnit, error) {
	if len(argv) == 0 || argv[0] == "" || strings.Contains(argv[0], "=") || strings.HasPrefix(argv[0], "-") {
		return nil, errors.New("the start names no program to run")
	}

	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		return nil, err
	}

	unit := "billet-golden-start-" + hex.EncodeToString(suffix) + ".service"
	args := []string{"--unit=" + unit, "--quiet", "--service-type=exec", "--expand-environment=no", "--uid=" + account,
		"--working-directory=" + checkout, "--setenv=PATH=" + stackPath, "--setenv=BILLET_CHECKOUT=" + checkout}

	if watch {
		// KEPT ONCE IT ENDS, its result and exit read before it is released; stopped at the
		// start's bound with every process of it.
		args = append(args, "--property=KillMode=control-group", "--property=TimeoutStopSec=10s")
	} else {
		args = append(args, "--collect")
	}

	if _, err := run(ctx, "/usr/bin/systemd-run", append(append(args, "--", "/usr/bin/env", "--"), argv...)...); err != nil {
		// A RUN THAT FAILED MAY HAVE MADE ITS UNIT (an exec job that failed after it was loaded),
		// which a watched one's settings keep: let go, its name being known.
		if watch {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()

			_, _ = run(releaseCtx, "/usr/bin/systemctl", "reset-failed", unit) //nolint:errcheck // a unit never made answers an error, and there is none to let go
		}

		return nil, err
	}

	return &startUnit{run: run, name: unit}, nil
}

// startUnit is a workspace's start.argv unit, asked through systemctl and journalctl as root.
type startUnit struct {
	run  commandRun
	name string
}

// The codes systemd gives a main process's end (ExecMainCode, the kernel's CLD_ codes).
const (
	cldExited = "1"
	cldKilled = "2"
	cldDumped = "3"
)

// Ended reads the unit's state from systemd: ended once inactive or failed, or once systemd no
// longer holds it, with its result and exit where systemd says them. Measured on the guest's
// systemd 255, 2026-12-13: a watched unit that fails stays loaded, failed, with its Result and
// ExecMain code and status; one that exits 0, or is stopped, is let go at once, and systemd then
// says LoadState=not-found beside a Result of success it no longer knows, so nothing past the
// load state is read of a unit it let go.
func (u *startUnit) Ended(ctx context.Context) (guestgolden.UnitEnd, bool, error) {
	out, err := u.run(ctx, "/usr/bin/systemctl", "show",
		"--property=LoadState,ActiveState,Result,ExecMainCode,ExecMainStatus", u.name)
	if err != nil {
		return guestgolden.UnitEnd{}, false, err
	}

	props := map[string]string{}

	for line := range strings.SplitSeq(string(out), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			props[key] = value
		}
	}

	switch {
	case props["LoadState"] == "not-found":
		return guestgolden.UnitEnd{}, true, nil
	case props["ActiveState"] == "":
		return guestgolden.UnitEnd{}, false, errors.New("systemd said nothing of the start's unit")
	case props["ActiveState"] != "inactive" && props["ActiveState"] != "failed":
		return guestgolden.UnitEnd{}, false, nil
	}

	end := guestgolden.UnitEnd{Result: props["Result"]}

	switch props["ExecMainCode"] {
	case cldExited:
		end.Exit = "status " + props["ExecMainStatus"]
	case cldKilled, cldDumped:
		end.Exit = "signal " + props["ExecMainStatus"]
	}

	return end, true, nil
}

// startLines is how many of the unit's last lines are read for its record, which keeps fewer.
const startLines = "40"

// Output is the last lines the unit's own processes wrote, as its journal holds them, nothing
// where it cannot be read: matched by _SYSTEMD_UNIT, never --unit, which also takes systemd's own
// lines about the unit (its command line among them) into the few the record keeps (measured on
// the guest's systemd 255, 2026-12-13; its result and exit are read from systemd apart).
func (u *startUnit) Output(ctx context.Context) []string {
	out, err := u.run(ctx, "/usr/bin/journalctl", "_SYSTEMD_UNIT="+u.name, "--output=cat", "--no-pager", "--quiet",
		"--lines="+startLines)
	if err != nil {
		return nil
	}

	text := strings.TrimRight(string(out), "\n")
	if text == "" {
		return nil
	}

	return strings.Split(text, "\n")
}

// Stop stops the unit, every process of it, and proves it stopped, answering how it ended.
func (u *startUnit) Stop(ctx context.Context) (guestgolden.UnitEnd, error) {
	_, _ = u.run(ctx, "/usr/bin/systemctl", "stop", u.name) //nolint:errcheck // an unloaded unit answers an error; its state is read next

	end, ended, err := u.Ended(ctx)
	if err != nil || !ended {
		return guestgolden.UnitEnd{}, errors.New("the start's unit could not be proved stopped")
	}

	return end, nil
}

// Release lets go of the unit's record, which systemd keeps for a failed unit.
func (u *startUnit) Release(ctx context.Context) {
	_, _ = u.run(ctx, "/usr/bin/systemctl", "reset-failed", u.name) //nolint:errcheck // a unit systemd already let go answers an error, and is let go
}
