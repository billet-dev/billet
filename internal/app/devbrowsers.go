package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/node"
	"github.com/billet-dev/billet/internal/nodeclient"
	"github.com/billet-dev/billet/internal/provider"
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
	// devBuildWithin bounds a golden's build, the first of which installs Chrome and takes minutes.
	devBuildWithin = time.Hour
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
// plane over a SQLite ledger in o.Dir (ControlPlaneOptions.dev: no GitHub, no job, an edge serving
// applications' keys alone), a node in this process on its loopback wire running each browser
// session in a local Docker container (docker.DevBrowsers), a sealing key for its contexts, an
// application owned by o.Owner's local name with a key printed once, and its browser golden built
// on the daemon. Every step is the one `billet server` and `billet node` take.
func ServeDevBrowsers(ctx context.Context, o DevBrowsersOptions) error {
	if !filepath.IsAbs(o.Dir) || o.Billet == nil || o.Owner == "" || !devListen(o.Listen) {
		return errors.New("app: billet dev browsers needs an absolute directory, a billet, an owner and a " +
			"loopback address by its IP and a port")
	}

	if o.Log == nil {
		o.Log = slog.Default()
	}

	if o.Out == nil {
		o.Out = io.Discard
	}

	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return fmt.Errorf("app: make %s: %w", o.Dir, err)
	}

	unlock, err := lockDevDir(o.Dir)
	if err != nil {
		return err
	}
	defer unlock()

	// A DIRECTORY IS DEV'S ONLY ONCE IT SAYS SO, before anything is made in it: a deployment's own state
	// is never opened here, nor anything left in it.
	if err := claimDevDir(o.Dir); err != nil {
		return err
	}

	dirs := devDirs(o.Dir)
	for _, d := range []string{dirs.server, dirs.node, dirs.contexts, dirs.backend, dirs.profiles} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("app: make %s: %w", d, err)
		}
	}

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

	// EVERY SESSION'S ONE WAY OUT IS THIS PROCESS'S GATEWAY, on the dev network's own address, made
	// before the plane so it places a session naming a list only where one is held to it (#1031).
	gateway, gatewayListener, gatewayErr := devGateway(ctx, backend, o)
	if gatewayErr != nil {
		fmt.Fprintf(o.Out, "The dev gateway is not served (%v): sessions run on Docker's own bridge, and a session "+
			"naming allowed hosts is refused.\n", gatewayErr)
	}

	cp, err := OpenControlPlane(ctx, cfg, Host{
		ServerAccess:  devAccess,
		AuthorityLock: devAccess,
		Ready:         func() error { return nil },
		Status:        func(string) error { return nil },
		Out:           o.Out,
	}, nil, ControlPlaneOptions{dev: true, devGated: gatewayErr == nil})
	if err != nil {
		return errors.Join(err, closeGateway(gatewayListener))
	}

	err = errors.Join(serveDev(ctx, o, cp, dirs, backend, daemon, gateway, gatewayListener),
		closeGateway(gatewayListener))

	return closeDev(err, cp)
}

// closeDev closes the dev plane's ledger after its run, answering both.
func closeDev(err error, cp *ControlPlane) error {
	return errors.Join(err, cp.Close())
}

// serveDev is the dev plane after its open: its controller, wire, edge and scheduler, its node,
// its application and its golden, until ctx ends.
func serveDev(ctx context.Context, o DevBrowsersOptions, cp *ControlPlane, dirs devDirectories,
	backend *docker.DevBrowsers, daemon docker.DaemonFacts, gateway *devGate, gatewayListener net.Listener,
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
		ServerAddr: "http://" + wire.Addr}}, nil, NodeCustody{})
	if err != nil {
		return err
	}

	runner := NewNodeRunner(nc, devNodeName, backend, o.Log, node.WithBrowserProfiles(dirs.profiles))

	group := supervise.New(ctx, o.Log)

	if gateway != nil {
		group.Essential(func(ctx context.Context) error { return gateway.serve(ctx, gatewayListener) })
	}

	group.Essential(scheduler.Run)
	group.Essential(func(ctx context.Context) error {
		return RunNodeLoop(ctx, nc, runner, nodeclient.LoopOptions{
			Provider: config.ProviderDevDocker, Deployment: ctl.Deployment(), VCPU: daemon.CPUs,
			Memory: daemon.Memory, Architectures: []config.Arch{daemon.Arch},
			Workspaces: NodeWorkspaceCapability(ctx, backend, o.Log),
		})
	})
	group.Essential(func(ctx context.Context) error {
		ready, err := readyDev(ctx, o, ctl, scheduler, edge, backend)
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
	edge *ServingEdge, store devGoldenStore,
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
	} else {
		fmt.Fprintln(o.Out, "Its key was shown when it was made; --new-key mints another and revokes it.")
	}

	billet, err := o.Billet()
	if err != nil {
		return ready, fmt.Errorf("app: the billet a browser image carries: %w", err)
	}

	golden, err := devGolden(ctx, a, scheduler, store, docker.DevImageRecord(billet), o.Out)
	if err != nil {
		return ready, err
	}

	ready.Golden = golden

	fmt.Fprintf(o.Out, "Its browser golden %s is published: sessions can start.\n", golden)

	return ready, nil
}

// devGoldenStore is what the dev golden is judged against: the daemon's images and its id.
type devGoldenStore interface {
	FetchGolden(ctx context.Context, store string, want provider.SnapshotEvidence) error
	StoreID(ctx context.Context) (string, error)
}

// devGoldenVerdict is what a published dev golden is to this start.
type devGoldenVerdict int

const (
	// devGoldenWaiting is a golden its node has not taken yet: shared or fingerprinted not yet.
	devGoldenWaiting devGoldenVerdict = iota
	// devGoldenUsable is one a session can be placed from now.
	devGoldenUsable
	// devGoldenElsewhere is one built on another daemon, which no session here is placed from.
	devGoldenElsewhere
	// devGoldenImageGone is one whose image this daemon no longer holds.
	devGoldenImageGone
)

// superseded says no session will ever be placed from a golden judged v.
func (v devGoldenVerdict) superseded() bool {
	return v == devGoldenElsewhere || v == devGoldenImageGone
}

// why is what a superseded verdict says of its golden.
func (v devGoldenVerdict) why() string {
	if v == devGoldenElsewhere {
		return "was built on another Docker daemon than this one"
	}

	return "has its image no longer on the Docker daemon"
}

// judgeDevGolden judges g, published from this start's billet, against the daemon it would run on:
// another daemon's, or one whose image is gone, is superseded on the daemon's word; one shared and
// fingerprinted by the node, by its own word, is usable; anything else is waited for. Could-not-tell
// is an error.
func judgeDevGolden(ctx context.Context, a devGoldenFingerprints, store devGoldenStore, g workspace.Golden,
) (devGoldenVerdict, error) {
	id, err := store.StoreID(ctx)
	if err != nil {
		return devGoldenWaiting, err
	}

	if g.StoreID != id {
		return devGoldenElsewhere, nil
	}

	switch err := store.FetchGolden(ctx, "", provider.SnapshotEvidence{Disk: g.Evidence.Disk}); {
	case errors.Is(err, provider.ErrGoldenAbsent):
		return devGoldenImageGone, nil
	case err != nil:
		return devGoldenWaiting, err
	}

	known, err := a.NodeFingerprints(ctx, g.FingerprintKey())
	if err != nil {
		return devGoldenWaiting, err
	}

	// THE NODE'S OWN WORD, never an absence read as an empty fingerprint that matches.
	if taken, ok := known[devNodeName]; g.Shared && ok && taken != "" && taken == g.Evidence.Fingerprint {
		return devGoldenUsable, nil
	}

	return devGoldenWaiting, nil
}

// devGoldenFingerprints is the ledger's word on which nodes fingerprinted a golden.
type devGoldenFingerprints interface {
	NodeFingerprints(ctx context.Context, key string) (map[string]string, error)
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
	}

	keys, err := a.ApplicationKeys(ctx, app.ID, 1000)
	if err != nil {
		return alloc.Application{}, "", err
	}

	// A KEY STANDS, AND NONE WAS ASKED FOR: the developer has it. One left with none (its first
	// never written, or every one revoked) is given one.
	if !o.NewKey && slices.ContainsFunc(keys, func(k alloc.ApplicationKey) bool { return keyStands(&k) }) {
		return app, "", nil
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
		if keyStands(&keys[i]) {
			if _, err := a.RevokeApplicationKey(ctx, keys[i].ID, alloc.ApplicationKeyRevoked, devBy); err != nil {
				return alloc.Application{}, "", err
			}
		}
	}

	return app, key, nil
}

// keyStands says k is neither revoked nor expired.
func keyStands(k *alloc.ApplicationKey) bool {
	return k.RevokedAt.IsZero() && (k.ExpiresAt.IsZero() || time.Now().Before(k.ExpiresAt))
}

// devGolden is the dev browser golden, published, whose image was built from record (this billet and
// this Dockerfile): one published where it stands, else one built now and waited for, so a billet
// upgraded since a golden was built is never run in its stale image.
func devGolden(ctx context.Context, a *alloc.Allocator, scheduler *Scheduler, store devGoldenStore, record string,
	out io.Writer,
) (string, error) {
	return devGoldenRun{
		ledger: a,
		build: func(ctx context.Context) (workspace.Golden, error) {
			return scheduler.Browsers().BuildGolden(ctx, DevGoldenImage, devSessionVCPU, devSessionMemory, devBy)
		},
		store: store, record: record, out: out,
		pace: 2 * time.Second, nodeWithin: devNodeWithin, buildWithin: devBuildWithin,
	}.golden(ctx)
}

// devGoldenLedger is what the dev golden's wait reads of the ledger and asks of it.
type devGoldenLedger interface {
	devGoldenFingerprints
	Goldens(ctx context.Context, includeRemoved bool, limit int) ([]workspace.Golden, error)
	Golden(ctx context.Context, id string) (workspace.Golden, error)
	RetireGolden(ctx context.Context, id string) error
}

// devGoldenRun is one start's wait for its dev golden: the ledger, how a build is asked for, the
// daemon it runs on, the record its billet makes, where it says what it does, how often it looks,
// and its bounds.
type devGoldenRun struct {
	ledger                        devGoldenLedger
	build                         func(context.Context) (workspace.Golden, error)
	store                         devGoldenStore
	record                        string
	out                           io.Writer
	pace, nodeWithin, buildWithin time.Duration
}

// golden is the dev golden sessions can start from: one published from this start's billet that
// its node has taken, the others retired, or one built for it. The build this start asks for is
// read by its id every pass (a listing leaves a failed golden out), and anything but its being
// taken ends the wait: its failure, its retirement or removal by another, its publication from
// another billet, another daemon's or with its image gone, or its node not taking it in its bound.
// A golden an earlier start published is given up, and one built in its place, where it is another
// daemon's, its image is gone, or its node does not take it within its own bound.
func (r devGoldenRun) golden(ctx context.Context) (string, error) {
	scope := workspace.BrowserScope(DevGoldenImage)

	// superseded are goldens this start gave up on; placeBy when each published one waited for must
	// have been taken by.
	superseded, placeBy := map[string]bool{}, map[string]time.Time{}

	// THE NODE REGISTERS BESIDE THIS: until it has, no host builds a golden. AND A BUILD ENDS WITHIN
	// ITS BOUND, so a golden whose builder nothing resolves never holds the command for ever.
	nodeBy, builtBy := time.Now().Add(r.nodeWithin), time.Now().Add(r.buildWithin)

	var requested, said string

	// late says whether g, published and not yet taken by the node, is past its bound, which starts
	// when it is first seen.
	late := func(g workspace.Golden) bool {
		by, seen := placeBy[g.ID]
		if !seen {
			// NOT BEFORE THE NODE COULD HAVE TAKEN IT: an earlier start's, seen as this one begins,
			// waits for the node in this process to register too.
			by = time.Now().Add(r.nodeWithin)
			if by.Before(nodeBy) {
				by = nodeBy
			}
			placeBy[g.ID] = by

			fmt.Fprintf(r.out, "Waiting for the node to take browser golden %s.\n", g.ID)
		}

		return time.Now().After(by)
	}

	for {
		if time.Now().After(builtBy) {
			if _, published := placeBy[requested]; requested != "" && published {
				return "", fmt.Errorf("app: the dev browser golden %s was published, and its node had not taken it "+
					"within %s", requested, r.buildWithin)
			}

			return "", fmt.Errorf("app: no dev browser golden was published within %s", r.buildWithin)
		}

		if requested != "" {
			id, done, err := r.own(ctx, requested, late)
			if done || err != nil {
				return id, err
			}

			if err := sleepCtx(ctx, r.pace); err != nil {
				return "", err
			}

			continue
		}

		goldens, err := r.ledger.Goldens(ctx, false, 100)
		if err != nil {
			return "", err
		}

		var building, waiting string

		for i := range goldens {
			g := &goldens[i]

			if g.Kind != workspace.GoldenBrowser || g.Scope != scope || superseded[g.ID] {
				continue
			}

			switch {
			case g.State == workspace.GoldenPublished && g.Evidence.Record == r.record:
				verdict, err := judgeDevGolden(ctx, r.ledger, r.store, *g)

				switch {
				case err != nil:
					return "", err
				case verdict == devGoldenUsable:
					return g.ID, retireOtherDevGoldens(ctx, r.ledger, goldens, g.ID, r.out)
				case verdict.superseded():
					superseded[g.ID] = true

					fmt.Fprintf(r.out, "Browser golden %s %s; giving it up.\n", g.ID, verdict.why())

					continue
				}

				if late(*g) {
					superseded[g.ID] = true

					fmt.Fprintf(r.out, "Browser golden %s was not shared and taken by the node within %s; giving it up.\n",
						g.ID, r.nodeWithin)

					continue
				}

				waiting = g.ID
			case g.State == workspace.GoldenBuilding || g.State == workspace.GoldenPublishing:
				building = g.ID
			}
		}

		if building == "" && waiting == "" {
			g, err := r.build(ctx)

			switch {
			case errors.Is(err, alloc.ErrNoCapacity) && time.Now().Before(nodeBy):
				// THE NODE IN THIS PROCESS HAS NOT REGISTERED YET: asked again once it has.
				if err := sleepCtx(ctx, r.pace); err != nil {
					return "", err
				}

				continue
			case err != nil:
				return "", err
			}

			requested = g.ID

			fmt.Fprintf(r.out, "Building browser golden %s on the local Docker daemon; a first build takes a few "+
				"minutes.\n", requested)

			continue
		}

		if building != "" && building != said {
			fmt.Fprintf(r.out, "Waiting for browser golden %s, whose build had begun.\n", building)

			said = building
		}

		if err := sleepCtx(ctx, r.pace); err != nil {
			return "", err
		}
	}
}

// own is what became of the golden this start asked for, read by its id: done with its id once it is
// taken (the others retired), done with an error on anything that ends the wait, and not done while
// it builds or its node has yet to take it.
func (r devGoldenRun) own(ctx context.Context, id string, late func(workspace.Golden) bool) (string, bool, error) {
	g, err := r.ledger.Golden(ctx, id)
	if err != nil {
		return "", true, fmt.Errorf("app: read the dev browser golden %s this start asked for: %w", id, err)
	}

	switch g.State {
	case workspace.GoldenBuilding, workspace.GoldenPublishing:
		return "", false, nil
	case workspace.GoldenFailed:
		return "", true, fmt.Errorf("app: the dev browser golden %s failed: %s", g.ID, g.Detail)
	case workspace.GoldenPublished:
	case workspace.GoldenRetired:
		return "", true, fmt.Errorf("app: the dev browser golden %s this start asked for was retired outside it", g.ID)
	default:
		return "", true, fmt.Errorf("app: the dev browser golden %s this start asked for is %s, outside it", g.ID,
			g.State)
	}

	if g.Evidence.Record != r.record {
		return "", true, fmt.Errorf("app: the dev browser golden %s was built from another billet than this start's "+
			"(the billet changed under it); start billet dev browsers again", g.ID)
	}

	verdict, err := judgeDevGolden(ctx, r.ledger, r.store, g)

	switch {
	case err != nil:
		return "", true, err
	case verdict == devGoldenUsable:
		goldens, err := r.ledger.Goldens(ctx, false, 100)
		if err != nil {
			return "", true, err
		}

		return g.ID, true, retireOtherDevGoldens(ctx, r.ledger, goldens, g.ID, r.out)
	case verdict.superseded():
		return "", true, fmt.Errorf("app: the dev browser golden %s this start built %s; start billet dev browsers "+
			"again", g.ID, verdict.why())
	}

	if late(g) {
		return "", true, fmt.Errorf("app: the dev browser golden %s this start built was not shared and taken by the "+
			"node within %s", g.ID, r.nodeWithin)
	}

	return "", false, nil
}

// retireOtherDevGoldens retires every published dev golden but keep: one built from another billet or
// Dockerfile, which no session starts from once retired, and a context pinned to moves forward from.
func retireOtherDevGoldens(ctx context.Context, a devGoldenLedger, goldens []workspace.Golden, keep string,
	out io.Writer,
) error {
	scope := workspace.BrowserScope(DevGoldenImage)

	for i := range goldens {
		g := &goldens[i]

		if g.ID == keep || g.Kind != workspace.GoldenBrowser || g.Scope != scope || g.State != workspace.GoldenPublished {
			continue
		}

		if err := a.RetireGolden(ctx, g.ID); err != nil {
			return fmt.Errorf("app: retire the superseded dev browser golden %s: %w", g.ID, err)
		}

		fmt.Fprintf(out, "Retired browser golden %s, which %s supersedes.\n", g.ID, keep)
	}

	return nil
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

// devMarker is the file that says a directory is `billet dev browsers`' own, and devLock the one it
// is held by.
const (
	devMarker = "billet-dev-browsers"
	devLock   = ".lock"
)

// claimDevDir says dir is a dev deployment's: it holds devMarker already, or it holds nothing but its
// lock and the marker is written now. A directory holding anything else without the marker is
// someone else's (a deployment's state, a home), which dev never writes into.
func claimDevDir(dir string) error {
	switch info, err := os.Lstat(filepath.Join(dir, devMarker)); {
	case err == nil && info.Mode().IsRegular():
		return nil
	case err == nil:
		return fmt.Errorf("app: %s in %s is not billet dev browsers' marker", devMarker, dir)
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("app: read %s's marker: %w", dir, err)
	}

	held, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("app: read %s: %w", dir, err)
	}

	for _, e := range held {
		if e.Name() != devLock {
			return fmt.Errorf("app: %s holds what billet dev browsers did not make (%s); it keeps a directory of "+
				"its own, so name an empty one or none with --dir", dir, e.Name())
		}
	}

	if _, err := (durablefile.Installer{}).InstallNew(dir, devMarker, 0o600, func(w io.Writer) error {
		_, err := io.WriteString(w, "billet dev browsers keeps this directory (#1031); no deployment's state is here.\n")

		return err
	}); err != nil {
		return fmt.Errorf("app: mark %s as billet dev browsers': %w", dir, err)
	}

	return nil
}

// devListen says addr is a loopback address by its IP, with a port: what the edge is served on and
// what its origin names to every viewer.
func devListen(addr string) bool {
	ap, err := netip.ParseAddrPort(addr)

	return err == nil && ap.Addr().Zone() == "" && ap.Addr().Unmap().IsLoopback() && ap.Port() != 0
}

// devAccess is the dev plane's identity exclusion, which lockDevDir already holds for the whole
// process.
func devAccess(context.Context, string) (func() error, error) {
	return func() error { return nil }, nil
}

// lockDevDir holds dir for this process alone, refusing it when another holds it.
func lockDevDir(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, devLock), os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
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

// devGatewayPort is the dev gateway's port on the dev network's host address.
const devGatewayPort = 8412

// devResolvers are the public resolvers the dev gateway resolves every name by.
var devResolvers = []netip.AddrPort{netip.MustParseAddrPort("1.1.1.1:53"), netip.MustParseAddrPort("8.8.8.8:53")}

// hostNear is whether a is on one of this host's own networks, the host itself among them: inside
// the prefix of an address one of its interfaces holds now (its LAN's other machines, a public
// IPv6 /64 or an office's public IPv4 among them). Read at every ask, since a host's addresses (an
// IPv6 privacy address, a VPN's) change under a running process; what cannot be read is near,
// refusing it.
func hostNear(a netip.Addr) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return true
	}

	a = a.Unmap()

	for _, held := range addrs {
		ipnet, ok := held.(*net.IPNet)
		if !ok {
			continue
		}

		h, ok := netip.AddrFromSlice(ipnet.IP)
		if !ok {
			continue
		}

		ones, _ := ipnet.Mask.Size()
		if h.Unmap() == a {
			return true
		}

		if p, err := h.Unmap().Prefix(ones); err == nil && h.Unmap().Is4() == a.Is4() && p.Contains(a) {
			return true
		}
	}

	return false
}

// devGateRegistrant is who registers the dev deployment's sessions at its gateway.
const devGateRegistrant = "billet-dev-browsers"

// devGate is the dev deployment's gateway (#1031): browsergateway's, judging what a session reaches
// exactly as a deployment's does, its sessions named by their containers' addresses on the dev
// network (browsergateway.Sources), which is the docker backend's SessionGate.
type devGate struct {
	gateway *browsergateway.Gateway
	reg     *browsergateway.Registry
	sources *browsergateway.Sources

	mu       sync.Mutex
	admitted map[string]devAdmission
}

// devAdmission is what a container (by its whole id) was admitted as.
type devAdmission struct {
	name   string
	addr   netip.Addr
	digest browsergateway.Digest
}

// devGateway makes the dev network and serves its gateway on the host's own address on it, the one
// address a session's container reaches, handing the backend the gate.
func devGateway(ctx context.Context, backend *docker.DevBrowsers, o DevBrowsersOptions) (*devGate, net.Listener, error) {
	network, host, prefix, err := backend.SessionNetwork(ctx)
	if err != nil {
		return nil, nil, err
	}

	// ONE PORT FOR GOOD: a container started before this process's restart was told it, and reaches
	// the gateway there again.
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", netip.AddrPortFrom(host, devGatewayPort).String())
	if err != nil {
		return nil, nil, fmt.Errorf("listen on the dev network's %s: %w", host, err)
	}

	g := &devGate{reg: browsergateway.NewRegistry(), sources: browsergateway.NewSources(),
		admitted: map[string]devAdmission{}}

	// AS A DEPLOYMENT'S GATEWAY JUDGES: the dev network itself is no destination beside every address
	// that is not public, nor is any on this host's own networks when it is asked, and names are
	// resolved by public resolvers alone, never the developer's own (a VPN's, /etc/hosts).
	if g.gateway, err = browsergateway.New(browsergateway.Config{Registry: g.reg,
		Resolver: gatewayResolver(devResolvers), Deny: []netip.Prefix{prefix}, Held: hostNear,
		Log: o.Log}); err != nil {
		return nil, nil, errors.Join(err, l.Close())
	}

	backend.UseGate(network, "http://"+l.Addr().String(), g)

	return g, l, nil
}

// serve serves the gateway on l until ctx ends.
func (g *devGate) serve(ctx context.Context, l net.Listener) error {
	return g.gateway.ServeSources(ctx, l, g.sources)
}

// closeGateway closes the dev gateway's listener, whatever path the process took: one its serve
// already closed is no failure.
func closeGateway(l net.Listener) error {
	if l == nil {
		return nil
	}

	if err := l.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}

	return nil
}

// devSessionDigest is how the dev gateway knows a session's container: never a credential, since
// none is sent, and one a container, so two containers of a session are never one registration.
func devSessionDigest(session, container string) browsergateway.Digest {
	return sha256.Sum256([]byte("billet-dev-session:" + session + "/" + container))
}

// Admit names addr, container's (named name), session's at the gateway with hosts (nil for every
// public host): refused, never overwritten, while another session holds addr, another container
// was admitted under name, or container was admitted as another.
func (g *devGate) Admit(name, container string, addr netip.Addr, session string, hosts []string) error {
	d := devSessionDigest(session, container)

	g.mu.Lock()
	defer g.mu.Unlock()

	if was, ok := g.admitted[container]; ok && (was.addr != addr.Unmap() || was.digest != d || was.name != name) {
		return fmt.Errorf("%w: container %s was admitted as another", browsergateway.ErrSourceHeld, container)
	}

	if other, ok := g.admittedAs(name); ok && other != container {
		return fmt.Errorf("%w: %s's last container was not forgotten", browsergateway.ErrSourceHeld, name)
	}

	if err := g.sources.Bind(addr, d); err != nil {
		return err
	}

	if err := g.reg.Register(devGateRegistrant, d, browsergateway.Rule{Hosts: hosts}); err != nil {
		// WHAT THIS CALL BOUND, AND NOTHING ELSE: a container admitted before keeps its address.
		if _, ok := g.admitted[container]; !ok {
			g.sources.Unbind(addr, d)
		}

		return err
	}

	g.admitted[container] = devAdmission{name: name, addr: addr.Unmap(), digest: d}

	return nil
}

// Holder is the container admitted at addr, if one is.
func (g *devGate) Holder(addr netip.Addr) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	for container, was := range g.admitted {
		if was.addr == addr.Unmap() {
			return container, true
		}
	}

	return "", false
}

// Admitted is the container admitted under name, and its address, if one is.
func (g *devGate) Admitted(name string) (string, netip.Addr, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	container, ok := g.admittedAs(name)
	if !ok {
		return "", netip.Addr{}, false
	}

	return container, g.admitted[container].addr, true
}

// admittedAs is Admitted under g.mu.
func (g *devGate) admittedAs(name string) (string, bool) {
	for container, was := range g.admitted {
		if was.name == name {
			return container, true
		}
	}

	return "", false
}

// Forget unbinds what container was admitted as and forgets its session, ending what it holds:
// container its whole id, or a prefix naming one admitted container alone (the short id `docker ps`
// prints); one naming none, or more than one, forgets nothing.
func (g *devGate) Forget(container string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if container == "" {
		return
	}

	var matched []string

	for id := range g.admitted {
		if strings.HasPrefix(id, container) {
			matched = append(matched, id)
		}
	}

	if len(matched) != 1 {
		return
	}

	was := g.admitted[matched[0]]

	g.sources.Unbind(was.addr, was.digest)
	g.reg.Forget(devGateRegistrant, was.digest)
	delete(g.admitted, matched[0])
}
