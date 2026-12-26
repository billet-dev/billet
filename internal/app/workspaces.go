package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/billet-dev/billet/internal/alerts"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// newWorkspaceController is the controller's workspace and golden controller
// (ADR-017), over the node wire this controller serves. It is built whether or not
// server.workspaces is configured: a deployment that stopped configuring it still
// has computes charged until each is proved gone, and only this settles them.
func newWorkspaceController(cfg *config.Config, a *alloc.Allocator, plane *nodeplane.Plane, deployment string,
	cephHomes *controllerHomes, kick *workspacectl.Kick, steering []workspacectl.Option,
) (*workspacectl.Controller, error) {
	var block *config.WorkspacesConfig
	if cfg.Server != nil {
		block = cfg.Server.Workspaces
	}

	opts := []workspacectl.Option{workspacectl.WithNotifier(alertNotifier{cfg: cfg, log: slog.Default()})}

	// NO WORKSPACES APP, NO CREATE: a controller without the proof refuses every
	// create and fork, so one is given it only where a target can answer.
	if anyWorkspacesApp(cfg) {
		opts = append(opts, workspacectl.WithWriteAccess(NewWorkspaceAccess(cfg)))
	}

	// EACH WORKSPACE'S SECRETS, BESIDE ITS TOKEN (#1008), AND ITS GENERATION KEY (#514):
	// opened, made and unwrapped here, where the sealing ring is, never written anywhere in
	// the clear, and a generation key carried to a node on a suspend or a resume alone.
	opts = append(opts, workspacectl.WithSecrets(newWorkspaceSecretSets(cfg, deployment, a)),
		workspacectl.WithGenerationKeys(generationKeys{cfg: cfg, deployment: deployment, a: a}))

	// EACH WORKSPACE'S OWNER'S HOME (#513), on the deployment's backend, provisioned by the
	// control plane alone: an EFS home's access point and an hour's credential (#1176,
	// #1177), a cephfs home's subvolume and a key per compute, which this control plane
	// revokes once the compute is proved gone (#1157, #1214). Either way a workspace is
	// placed only on a node that lists the backend (nodeplane.WithHomes).
	switch cfg.HomesBackend() {
	case config.HomesEFS:
		homes, err := NewEFSHomes(*cfg.Server.Workspaces.Homes.EFS, deployment, a)
		if err != nil {
			return nil, err
		}

		opts = append(opts, workspacectl.WithHomes(homes))
	case config.HomesCephFS:
		homes, err := cephHomes.client()
		if err != nil {
			return nil, err
		}

		opts = append(opts, workspacectl.WithHomes(homes))
	}

	// EACH PREVIEW'S URL, as the edge spells it, which a workspace's guest is told.
	if cfg.Server != nil && cfg.Server.Edge != nil && cfg.Server.Edge.Previews != nil {
		opts = append(opts, workspacectl.WithPreviewOrigins(cfg.Server.Edge.PreviewOrigin))
	}

	// WHAT THIS DEPLOYMENT ACCEPTS BOUNDS WHAT A GOLDEN'S AGENTS ADD (#1446).
	opts = append(opts, workspacectl.WithAcceptedComponents(cfg.Images.Accepted()))
	opts = append(opts, steering...)

	// AND THE KICK EVERY ACCEPTED REGISTRATION WAKES (#2279), last, so nothing above replaces it.
	return workspacectl.New(a, plane, block, deployment, slog.Default(), append(opts, workspacectl.WithKick(kick))...)
}

// alertNotifier sends a workspace's idle warning to every destination server.alerts
// names. Best effort, as the controller treats it: the warning is recorded first.
type alertNotifier struct {
	cfg *config.Config
	log *slog.Logger
}

func (n alertNotifier) NotifyIdle(ctx context.Context, w alloc.IdleWorkspace, since, now time.Time) error {
	if n.cfg.Server == nil || n.cfg.Server.Alerts == nil {
		return nil
	}

	notice := alerts.NewWorkspaceIdleNotice(w.ID, w.Name, w.Owner, w.Organisation, w.Repository, since, now)

	var errs []error

	for i := range n.cfg.Server.Alerts.Destinations {
		d := &n.cfg.Server.Alerts.Destinations[i]

		sender, err := AlertSender(d, os.Getenv)
		if err != nil {
			errs = append(errs, fmt.Errorf("destination %s: %w", d.Name, err))

			continue
		}

		body, err := notice.Render(d.Kind)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		if err := sender.Send(ctx, body); err != nil {
			errs = append(errs, fmt.Errorf("destination %s: %w", d.Name, err))
		}
	}

	return errors.Join(errs...)
}

// NodeWorkspaceCapability is what a node tells its control plane it can do with
// workspaces: whether its provider runs them now, whether it builds goldens, and the
// store its goldens share through. Nil is nothing, which is every backend but those
// that implement the capabilities; and a Firecracker host runs no workspace until
// its network namespace and restore barrier exist (WorkspaceReady).
func NodeWorkspaceCapability(ctx context.Context, p provider.Provider, log *slog.Logger) *nodeapi.WorkspaceCapability {
	var c nodeapi.WorkspaceCapability

	// A HOST THAT STARTS EVERY RUNNER COLD SAYS SO (#2498), whatever its store answers, or a tier's runner golden
	// is built and kept where none of its runners is restored from it.
	if gate, ok := p.(provider.RunnerForkGate); ok {
		if err := gate.RunnerForkSupported(); errors.Is(err, provider.ErrRunnerForkUnsupported) {
			log.Info("this node starts every runner cold", "reason", err)

			c.ColdRunners = true
		}
	}

	store, ok := p.(provider.GoldenStore)
	if !ok {
		return nil
	}

	id, err := store.StoreID(ctx)
	if err != nil || id == "" {
		log.Warn("this node's golden store cannot say what it is, so it builds and runs no workspace",
			"error", err)

		return coldRunnersAlone(c)
	}

	c.Store = id

	_, captures := p.(provider.GoldenCapturer)
	_, fingerprints := p.(provider.HostFingerprinter)
	c.Builds = captures && fingerprints

	if host, ok := p.(provider.WorkspaceHost); ok {
		if err := host.WorkspaceReady(ctx); err != nil {
			log.Info("this node runs no workspace yet", "reason", err)
		} else {
			c.Runs = fingerprints
		}
	}

	// THE SIZE A CHECKOUT IT CREATES IS CHARGED AT (#516), said only by a node that runs
	// workspaces: one that does not creates none.
	if sizer, ok := p.(provider.WorkspaceVolumeSizer); ok && c.Runs {
		c.VolumeBytes = sizer.WorkspaceVolumeBytes()
	}

	// SUSPENDING IS THE INTERFACE, AND NOTHING ELSE SAYS IT (#1070): a provider that
	// suspends answers whether a resumed fork was released too, which that interface
	// carries, so no backend says it suspends without it.
	_, suspends := p.(provider.WorkspaceSuspender)

	// AND ONLY WHERE ITS HOST MAY (#514): a backend whose gate proves this host one that may not
	// says it does not. COULD-NOT-TELL CHANGES NOTHING: saying it does not would withdraw a node that
	// holds generations, which its registration refuses, and every suspension asks the gate again
	// before it begins.
	if gate, ok := p.(provider.SuspendGate); ok && suspends && c.Runs {
		err := gate.SuspendReady(ctx)

		switch {
		case errors.Is(err, provider.ErrSuspendUnsupported):
			log.Info("this node suspends no workspace", "reason", err)

			suspends = false
		case err != nil:
			log.Warn("whether this node's host may suspend a workspace could not be told; each suspension "+
				"asks again before it begins", "error", err)
		}
	}

	c.Suspends = c.Runs && suspends

	// FORKING IS THE INTERFACE TOO (#1150), said apart only by a provider that forks and
	// does not suspend: one that suspends forks too, which the plane takes from its
	// Suspends at every wire, so it sends what it did before, which an older plane reads.
	_, forks := p.(provider.WorkspaceForker)
	c.Forks = c.Runs && forks && !c.Suspends

	// A BROWSER SESSION IS A RESTORE OF A GOLDEN THIS HOST CAN FINGERPRINT, in a
	// namespace its network can make now (#1022).
	if host, ok := p.(provider.BrowserHost); ok {
		if err := host.BrowserReady(ctx); err != nil {
			log.Info("this node runs no browser session yet", "reason", err)
		} else {
			c.Browsers = fingerprints
		}
	}

	if !c.Builds && !c.Runs && !c.Browsers {
		return coldRunnersAlone(c)
	}

	// WHETHER IT REFUSES ITS OWN PUBLIC ADDRESS (#1437), said only by a node that learns one:
	// one that learns none omits it, so its registration reaches an older plane as before. SAID
	// WHATEVER OF THE THREE IT DOES (#1511): a host that runs sessions or builds goldens, and no
	// workspace yet, is placed them only on its yes where that is required.
	c.OwnAddress = NodeOwnAddress(p)

	return &c
}

// coldRunnersAlone is what a node that does nothing with workspaces says of itself: that it starts every runner
// cold, or nothing.
func coldRunnersAlone(c nodeapi.WorkspaceCapability) *nodeapi.WorkspaceCapability {
	if !c.ColdRunners {
		return nil
	}

	return &nodeapi.WorkspaceCapability{ColdRunners: true}
}

// NodeOwnAddress is what p's node says of refusing its own public address now (#1437, #1509): yes
// while it vouches for it, could-not-tell while it learns one and cannot (none learned, its probe
// silent past egress.OwnAddressFreshFor, or its record unreadable), and nothing for a node that learns
// none, which a registration omits so it reaches an older plane as before. Read cheaply, changing
// nothing, after every sweep.
func NodeOwnAddress(p provider.Provider) string {
	refuser, ok := p.(provider.OwnAddressRefuser)
	if !ok {
		return ""
	}

	switch learns, refuses := refuser.OwnAddress(); {
	case refuses:
		return nodeapi.OwnAddressRefused
	case learns:
		return nodeapi.OwnAddressUnlearned
	}

	return ""
}
