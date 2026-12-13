package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/node"
	"github.com/billet-dev/billet/internal/nodeclient"
	"github.com/billet-dev/billet/internal/provider/docker"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/supervise"
	"github.com/billet-dev/billet/internal/webauth"
	"github.com/billet-dev/billet/internal/workspace"
)

// The fixed parts of `billet dev browsers`' deployment (#1031): its one browser golden's image, its
// node's name, its application's name, what its writes say made them, and a session's size.
const (
	DevGoldenImage     = "dev-browser"
	devNodeName        = "dev"
	DevApplicationName = "dev"
	devBy              = "billet dev browsers"
	devSessionVCPU     = 2
	devSessionMemory   = 2 * config.GiB
	// devNodeWithin bounds the wait for the node in this process to register before a golden can
	// be built on it.
	devNodeWithin = 2 * time.Minute
)

// DevBrowsersOptions are what `billet dev browsers` runs from.
type DevBrowsersOptions struct {
	// Dir is the dev deployment's own directory, absolute: its ledger, identity, node state,
	// contexts and builds, held by one process at a time.
	Dir string
	// Listen is the edge's address, on loopback.
	Listen string
	// Owner is the developer's local name, which owns the dev application.
	Owner string
	// Billet answers the static Linux billet the browser image carries, for the daemon's machine.
	Billet func() ([]byte, error)
	// ChromeAccepted is the developer's acceptance of the google-chrome component (#584).
	ChromeAccepted bool
	// NewKey mints the application a key even where it has one, revoking every other.
	NewKey bool
	// Docker is the docker CLI, "docker" when empty.
	Docker string
	Out    io.Writer
	Log    *slog.Logger
	// Ready, when set, is told once the edge serves, the application stands and its golden is
	// published; a test's hook.
	Ready func(DevBrowsersReady)
}

// DevBrowsersReady is a dev deployment serving.
type DevBrowsersReady struct {
	// Origin is the edge's, whose API is at Origin/api/v1/.
	Origin        string
	ApplicationID string
	// Key is a key minted this start, shown once; empty when the application kept its own.
	Key    webauth.Secret
	Golden string
}

// ServeDevBrowsers runs `billet dev browsers`' deployment until ctx ends (#1031): its own control
// plane over a SQLite ledger in o.Dir (OpenDevControlPlane: no GitHub, no job, an edge serving
// applications' keys alone), a node in this process on its loopback wire running each browser
// session in a local Docker container (docker.DevBrowsers), a sealing key for its contexts, an
// application owned by o.Owner's local name with a key printed once, and its browser golden built
// on the daemon. Every step is the one `billet server` and `billet node` take.
func ServeDevBrowsers(ctx context.Context, o DevBrowsersOptions) error {
	if !filepath.IsAbs(o.Dir) || o.Billet == nil || o.Owner == "" || !config.LoopbackAddr(o.Listen) {
		return errors.New("app: billet dev browsers needs an absolute directory, a billet, an owner and a " +
			"loopback address")
	}

	if o.Log == nil {
		o.Log = slog.Default()
	}

	if o.Out == nil {
		o.Out = io.Discard
	}

	dirs := devDirs(o.Dir)
	for _, d := range []string{o.Dir, dirs.server, dirs.node, dirs.contexts, dirs.backend, dirs.profiles} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("app: make %s: %w", d, err)
		}
	}

	unlock, err := lockDevDir(o.Dir)
	if err != nil {
		return err
	}
	defer unlock()

	// THE DEPLOYMENT'S IDENTITY BEFORE ITS BACKEND, which labels what it makes with it.
	deployment, err := state.DeploymentID(dirs.server)
	if err != nil {
		return err
	}

	backend, err := docker.NewDevBrowsers(docker.DevBrowsersOptions{Owner: deployment, Dir: dirs.backend,
		Billet: o.Billet, ChromeAccepted: o.ChromeAccepted, Docker: o.Docker, Log: o.Log})
	if err != nil {
		return err
	}

	daemon, err := backend.Daemon(ctx)
	if err != nil {
		return err
	}

	cfg := devConfig(o, dirs, daemon)

	cp, err := OpenDevControlPlane(ctx, cfg, Host{
		ServerAccess:  devAccess,
		AuthorityLock: devAccess,
		Ready:         func() error { return nil },
		Status:        func(string) error { return nil },
		Out:           o.Out,
	})
	if err != nil {
		return err
	}

	err = serveDev(ctx, o, cp, dirs, backend, daemon)

	return closeDev(err, cp)
}

// closeDev closes the dev plane's ledger after its run, answering both.
func closeDev(err error, cp *ControlPlane) error {
	return errors.Join(err, cp.Close())
}

// serveDev is the dev plane after its open: its controller, wire, edge and scheduler, its node,
// its application and its golden, until ctx ends.
func serveDev(ctx context.Context, o DevBrowsersOptions, cp *ControlPlane, dirs devDirectories,
	backend *docker.DevBrowsers, daemon docker.DaemonFacts,
) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	ctl, err := cp.BecomeController(ctx, stop)
	if err != nil {
		return err
	}
	defer ctl.Close()

	adopted, err := ctl.AdoptAuthority(ctx)
	if err != nil {
		return err
	}

	fleet, err := ctl.ForgetFleet(ctx)
	if err != nil {
		return err
	}

	wire, err := ctl.ServeWire(ctx, fleet, adopted)
	if err != nil {
		return err
	}
	defer wire.Stop()

	published, err := ctl.PublishAuthority(ctx, wire)
	if err != nil {
		return err
	}

	// THE EDGE IS THE COMMAND'S WHOLE POINT, so one that could not be served ends it.
	edge, err := ctl.ServeEdge(ctx, wire)
	if err != nil {
		return err
	}

	if edge.Addr() == nil {
		return fmt.Errorf("app: the dev edge could not be served on %s; the log above says why", o.Listen)
	}

	// A CONTEXT'S PROFILE IS SEALED AT REST, as in any deployment (#1023).
	if _, _, _, err := MintSealingKey(ctx, ctl.Allocator(), dirs.server, ctl.Deployment(), devBy); err != nil {
		return err
	}

	scheduler, err := ctl.Schedule(wire, published, ScheduleOptions{})
	if err != nil {
		return err
	}

	nc, err := NewNodeClient(&config.Config{Node: &config.NodeConfig{Name: devNodeName,
		ServerAddr: "http://" + wire.Addr}}, nil)
	if err != nil {
		return err
	}

	runner := NewNodeRunner(nc, devNodeName, backend, o.Log, node.WithBrowserProfiles(dirs.profiles))

	group := supervise.New(ctx, o.Log)

	group.Essential(scheduler.Run)
	group.Essential(func(ctx context.Context) error {
		return RunNodeLoop(ctx, nc, runner, nodeclient.LoopOptions{
			Provider: config.ProviderDevDocker, Deployment: ctl.Deployment(), VCPU: daemon.CPUs,
			Memory: daemon.Memory, Architectures: []config.Arch{daemon.Arch},
			Workspaces: NodeWorkspaceCapability(ctx, backend, o.Log),
		})
	})
	group.Essential(func(ctx context.Context) error {
		ready, err := readyDev(ctx, o, ctl, scheduler, edge)
		if err != nil {
			return err
		}

		if o.Ready != nil {
			o.Ready(ready)
		}

		<-ctx.Done()

		return nil
	})

	return errors.Join(group.Wait()...)
}

// readyDev stands the dev application and its golden up, and says how they are reached.
func readyDev(ctx context.Context, o DevBrowsersOptions, ctl *Controller, scheduler *Scheduler,
	edge *ServingEdge,
) (DevBrowsersReady, error) {
	a := ctl.Allocator()
	ready := DevBrowsersReady{Origin: "http://" + edge.Addr().String()}

	app, key, err := devApplication(ctx, a, o)
	if err != nil {
		return ready, err
	}

	ready.ApplicationID, ready.Key = app.ID, key

	fmt.Fprintf(o.Out, "billet dev browsers serves the API at %s/api/v1/ for application %s (%s).\n",
		ready.Origin, app.ID, app.Name)

	if key != "" {
		fmt.Fprintf(o.Out, "Its key, shown once: %s\n", key.Reveal())
	}

	golden, err := devGolden(ctx, a, scheduler, o.Out)
	if err != nil {
		return ready, err
	}

	ready.Golden = golden

	fmt.Fprintf(o.Out, "Its browser golden %s is published: sessions can start.\n", golden)

	return ready, nil
}

// devApplication is the dev application, made owned by o.Owner's local name where none stands, and
// the key minted for it this start: a new application's first, or every start asked for one, each
// other standing key then revoked. Empty where the application keeps its own.
func devApplication(ctx context.Context, a *alloc.Allocator, o DevBrowsersOptions) (alloc.Application, webauth.Secret,
	error,
) {
	quotas := application.Quotas{Contexts: 10, ConcurrentSessions: 4, SessionsPerMinute: 30}

	app, err := a.ApplicationNamed(ctx, DevApplicationName)

	switch {
	case errors.Is(err, alloc.ErrApplicationNotFound):
		if app, err = a.CreateLocalApplication(ctx, DevApplicationName, o.Owner, quotas, quotas, devBy); err != nil {
			return alloc.Application{}, "", err
		}
	case err != nil:
		return alloc.Application{}, "", err
	case !o.NewKey:
		return app, "", nil
	}

	keys, err := a.ApplicationKeys(ctx, app.ID, 1000)
	if err != nil {
		return alloc.Application{}, "", err
	}

	key, err := webauth.NewToken(webauth.ApplicationKeyPrefix)
	if err != nil {
		return alloc.Application{}, "", err
	}

	if _, err := a.CreateApplicationKey(ctx, alloc.NewApplicationKey{ApplicationID: app.ID, Hash: key.Hash(),
		Prefix: webauth.KeyDisplayPrefix(key), Label: "dev", Scopes: webauth.ApplicationScopes(), By: devBy}); err != nil {
		return alloc.Application{}, "", err
	}

	for i := range keys {
		if keys[i].RevokedAt.IsZero() {
			if _, err := a.RevokeApplicationKey(ctx, keys[i].ID, alloc.ApplicationKeyRevoked, devBy); err != nil {
				return alloc.Application{}, "", err
			}
		}
	}

	return app, key, nil
}

// devGolden is the dev browser golden, published: the newest one published where one stands, else
// one built now, waited for while it builds.
func devGolden(ctx context.Context, a *alloc.Allocator, scheduler *Scheduler, out io.Writer) (string, error) {
	scope := workspace.BrowserScope(DevGoldenImage)

	var building string

	// THE NODE REGISTERS BESIDE THIS: until it has, no host builds a golden.
	nodeBy := time.Now().Add(devNodeWithin)

	for said := false; ; {
		goldens, err := a.Goldens(ctx, false, 100)
		if err != nil {
			return "", err
		}

		building = ""

		for i := range goldens {
			g := &goldens[i]

			if g.Kind != workspace.GoldenBrowser || g.Scope != scope {
				continue
			}

			switch g.State {
			case workspace.GoldenPublished:
				return g.ID, nil
			case workspace.GoldenBuilding, workspace.GoldenPublishing:
				building = g.ID
			}
		}

		if building == "" {
			g, err := scheduler.Browsers().BuildGolden(ctx, DevGoldenImage, devSessionVCPU, devSessionMemory, devBy)

			switch {
			case errors.Is(err, alloc.ErrNoCapacity) && time.Now().Before(nodeBy):
				// THE NODE IN THIS PROCESS HAS NOT REGISTERED YET: asked again once it has.
				if err := sleepCtx(ctx, 2*time.Second); err != nil {
					return "", err
				}

				continue
			case err != nil:
				return "", err
			}

			building = g.ID
		}

		if !said {
			fmt.Fprintf(out, "Building browser golden %s on the local Docker daemon; a first build takes a few "+
				"minutes.\n", building)

			said = true
		}

		g, err := a.Golden(ctx, building)
		if err != nil {
			return "", err
		}

		if g.State == workspace.GoldenFailed {
			return "", fmt.Errorf("app: the dev browser golden %s failed: %s", g.ID, g.Detail)
		}

		if err := sleepCtx(ctx, 2*time.Second); err != nil {
			return "", err
		}
	}
}

// sleepCtx waits d, or answers ctx's end.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// devDirectories are where a dev deployment keeps each of its parts.
type devDirectories struct {
	server, node, contexts, backend, profiles string
}

func devDirs(dir string) devDirectories {
	return devDirectories{server: filepath.Join(dir, "server"), node: filepath.Join(dir, "node"),
		contexts: filepath.Join(dir, "contexts"), backend: filepath.Join(dir, "backend"),
		profiles: filepath.Join(dir, "node", "browser-profiles")}
}

// devConfig is the dev deployment's configuration, built here and never read from a file: no
// GitHub, no tier, an edge on loopback for applications' keys alone, and browser sessions of
// devSessionVCPU and devSessionMemory with contexts in a directory.
func devConfig(o DevBrowsersOptions, dirs devDirectories, daemon docker.DaemonFacts) *config.Config {
	automatic := false

	return &config.Config{
		Server: &config.ServerConfig{
			IdentityDir: dirs.server,
			Listen:      "127.0.0.1:0",
			MaxVCPU:     daemon.CPUs,
			MaxMemory:   daemon.Memory,
			Edge: &config.EdgeConfig{Listen: o.Listen, PublicURL: "http://" + o.Listen,
				Applications: &config.EdgeApplicationsConfig{}},
			Browsers: &config.BrowsersConfig{GoldenImages: []string{DevGoldenImage}, MaxVCPU: devSessionVCPU,
				MaxMemory: devSessionMemory,
				Contexts:  &config.BrowserContextsConfig{Store: config.BrowserContextStore{Directory: dirs.contexts}}},
		},
		Release: &config.ReleaseConfig{Automatic: &automatic},
	}
}

// devAccess is the dev plane's identity exclusion, which lockDevDir already holds for the whole
// process.
func devAccess(context.Context, string) (func() error, error) {
	return func() error { return nil }, nil
}

// lockDevDir holds dir for this process alone, refusing it when another holds it.
func lockDevDir(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("app: open %s's lock: %w", dir, err)
	}

	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()

		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("app: another billet dev browsers runs from %s", dir)
		}

		return nil, fmt.Errorf("app: lock %s: %w", dir, err)
	}

	return func() { _ = f.Close() }, nil
}
