package docker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/guesthold"
	"github.com/billet-dev/billet/internal/provider"
)

// DevBrowsers runs an application's browser sessions in local Docker containers, for `billet dev
// browsers` (#1031) alone: a developer's machine, never a deployment's (config.ProviderDevDocker,
// refused in any configuration). A browser golden is an image it builds on the daemon from
// Ubuntu, the developer's accepted Chrome and their billet; a session is a container started
// fresh from it, whose engine asks no fork's proof (ADR-042), runs Chrome with its sandbox on
// under Docker's default seccomp profile and the one rule Chrome's namespaces need, and is reached
// through `docker exec` of `billet guest browser dial`, since a container has no vsock.
//
// ITS SESSIONS SIT ON DOCKER'S OWN BRIDGE, which reaches the host and its network as well as the
// internet: no list of allowed hosts is enforced here, and a session with one is refused, as the
// plane already refuses to place one on this kind.
type DevBrowsers struct {
	log    *slog.Logger
	docker string
	owner  string
	// billet is the static Linux billet a browser image carries, for the daemon's machine.
	billet func() ([]byte, error)
	// chrome is the developer's acceptance of the google-chrome component, without which no
	// image is built (#584).
	chrome bool
	// profile is where the seccomp profile a session's container runs under is written, under
	// the dev directory.
	profile string
	// builds is where each golden build's context is written while it builds.
	builds string

	mu      sync.Mutex
	pending map[string]*devBuild

	// gate is the dev deployment's gateway, network the Docker network only its sessions and the
	// gateway are on, and proxy the gateway as Chrome is told it (UseGate): nil, empty and empty
	// until then, when a session is started on Docker's own bridge and a list of allowed hosts refused.
	gate    SessionGate
	network string
	proxy   string

	// holds is whether this host's interface of a name holds an address: hostHolds, or a test's.
	holds func(name string, addr netip.Addr) bool
}

// SessionGate is the dev deployment's gateway, every session's one way out (#1031): a session's
// container's address admitted with its rule before its engine answers, refused (never overwritten)
// while another container holds the address, and forgotten before the container leaves the network.
type SessionGate interface {
	// Admit names addr, the dev network's address of container (its whole id) named name,
	// session's, with hosts its list of allowed hosts, or nil for every public host: refused while
	// another container holds addr or name, or container was admitted as another.
	Admit(name, container string, addr netip.Addr, session string, hosts []string) error
	// Admitted is the container (its whole id) admitted under name, and the address it was admitted
	// at, if one is.
	Admitted(name string) (string, netip.Addr, bool)
	// Holder is the container (its whole id) admitted at addr, if one is.
	Holder(addr netip.Addr) (string, bool)
	// Forget forgets what container was admitted as, ending what its session holds: its whole id,
	// or a prefix of it (the short id `docker ps` prints) naming one admitted container alone; any
	// other, nothing.
	Forget(container string)
}

// UseGate puts every session started from now on network, a Docker network only the dev
// deployment's sessions and gate reach, with Chrome told proxy, gate's address as it reaches it.
func (d *DevBrowsers) UseGate(network, proxy string, gate SessionGate) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.network, d.proxy, d.gate = network, proxy, gate
}

// gated is the gate, its network and its proxy, as UseGate set them.
func (d *DevBrowsers) gated() (SessionGate, string, string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.gate, d.network, d.proxy
}

// devNetworkLabel marks the network a dev deployment's sessions are on as its own.
const devNetworkLabel = "sh.billet.dev-browser.network"

// SessionNetwork makes, or finds, the dev deployment's own network for its sessions: a Docker
// network with no way out (--internal), on which a container reaches only what else is on it and the
// host's side of it, answering its name, the host's address on it and its prefix. A network of that
// name another deployment made is refused.
func (d *DevBrowsers) SessionNetwork(ctx context.Context) (string, netip.Addr, netip.Prefix, error) {
	name := d.networkName()

	read := func() (string, bool, error) {
		out, err := d.run(ctx, "network", "inspect", "--format",
			// {{with}}, SINCE A MISSING KEY RENDERS "<no value>" and an absent option is an empty one.
			"{{with index .Labels \""+devNetworkLabel+"\"}}{{.}}{{end}}\t{{.Internal}}\t"+
				"{{range .IPAM.Config}}{{.Gateway}} {{.Subnet}}{{end}}\t{{.Id}}"+
				"\t{{with index .Options \""+devBridgeNameOption+"\"}}{{.}}{{end}}"+
				"\t{{with index .Options \""+devICCOption+"\"}}{{.}}{{end}}", name)

		switch {
		case err != nil && strings.Contains(strings.ToLower(err.Error()), "not found"):
			return "", false, nil
		case err != nil:
			return "", false, fmt.Errorf("docker: read network %s: %w", name, err)
		}

		return strings.TrimSpace(out), true, nil
	}

	desc, found, err := read()
	if err != nil {
		return "", netip.Addr{}, netip.Prefix{}, err
	}

	if !found {
		// NO SESSION REACHES ANOTHER: inter-container traffic off, the host's side of it untouched.
		if _, err := d.run(ctx, "network", "create", "--internal", "--label", devNetworkLabel+"="+d.owner,
			"--opt", devICCOption+"=false", name); err != nil {
			return "", netip.Addr{}, netip.Prefix{}, fmt.Errorf("docker: make network %s: %w", name, err)
		}

		if desc, found, err = read(); err != nil || !found {
			return "", netip.Addr{}, netip.Prefix{}, errors.Join(err, fmt.Errorf("docker: network %s is not there", name))
		}
	}

	f := strings.Split(desc, "\t")
	if len(f) != 6 || f[0] != d.owner || f[1] != "true" || f[5] != "false" {
		return "", netip.Addr{}, netip.Prefix{}, fmt.Errorf("docker: network %s is not this dev deployment's own, "+
			"with no way out and no traffic between its containers", name)
	}

	ipam := strings.Fields(f[2])
	if len(ipam) != 2 {
		return "", netip.Addr{}, netip.Prefix{}, fmt.Errorf("docker: network %s names no one address and prefix", name)
	}

	gw, err := netip.ParseAddr(ipam[0])
	if err != nil {
		return "", netip.Addr{}, netip.Prefix{}, fmt.Errorf("docker: network %s's address: %w", name, err)
	}

	prefix, err := netip.ParsePrefix(ipam[1])
	if err != nil || !prefix.Contains(gw) {
		return "", netip.Addr{}, netip.Prefix{}, fmt.Errorf("docker: network %s's prefix %q", name, ipam[1])
	}

	// THE ADDRESS IS THE NETWORK'S OWN BRIDGE'S ON THIS HOST, never merely one this host holds: a
	// daemon elsewhere (a remote context, a VM's) has its network there, while a bridge here may
	// hold the same address for another network.
	bridge := f[4]
	if bridge == "" && len(f[3]) >= 12 {
		bridge = "br-" + f[3][:12]
	}

	if !d.holds(bridge, gw) {
		return "", netip.Addr{}, netip.Prefix{}, fmt.Errorf("docker: network %s's bridge %q on this host does not "+
			"hold its address %s", name, bridge, gw)
	}

	return name, gw, prefix, nil
}

// networkName is the name of the dev deployment's own network for its sessions.
func (d *DevBrowsers) networkName() string { return devImageRepo + "-" + d.owner }

// devBridgeNameOption and devICCOption are the bridge driver's options for its interface's name and
// for traffic between its containers.
const (
	devBridgeNameOption = "com.docker.network.bridge.name"
	devICCOption        = "com.docker.network.bridge.enable_icc"
)

// hostHolds is whether this host's interface named name holds addr; what cannot be read holds
// nothing.
func hostHolds(name string, addr netip.Addr) bool {
	if name == "" {
		return false
	}

	iface, err := net.InterfaceByName(name)
	if err != nil {
		return false
	}

	addrs, err := iface.Addrs()
	if err != nil {
		return false
	}

	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok {
			if held, ok := netip.AddrFromSlice(ipnet.IP); ok && held.Unmap() == addr.Unmap() {
				return true
			}
		}
	}

	return false
}

// devBuild is a golden build this process started: its image's build, which ends once, and how,
// err written before done is closed and read only after.
type devBuild struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

// The labels a dev browser's containers and images carry. A CONTAINER'S OWNER IS A LABEL OF ITS
// OWN, never ownerLabel: a job node's sweep destroys whatever carries that one and no lease
// accounts for, and an image's labels are every container's made from it, so an image carries
// none that names a container's owner (docker.md).
const (
	devOwnerLabel   = "sh.billet.dev-browser.owner"
	devSessionLabel = "sh.billet.dev-browser.session"
	devImageLabel   = "sh.billet.dev-browser.image"
	devBuilderLabel = "sh.billet.dev-browser.builder"
	devRecordLabel  = "sh.billet.dev-browser.record"
	devImageRepo    = "billet-dev-browser"
)

// The bounds of a session's container: the processes a browser and its engine may start, and the
// shared memory Chrome's renderers use, above Docker's 64 MiB default.
const (
	devPidsLimit = 4096
	devSHM       = 1 << 30
	// devFingerprintPrefix begins a dev host's fingerprint, its daemon's machine after it: a golden
	// is restored only on the machine it was built for.
	devFingerprintPrefix = "dev-docker/"
	// devMemoryDigest stands for a golden's memory digest, which a fresh container has none of.
	devMemoryDigest = "fresh-container"
	// devReadyWithin bounds a session's start waiting for its engine to answer.
	devReadyWithin = time.Minute
	// devExecLinger bounds a dial's client ending once its input is closed.
	devExecLinger = 15 * time.Second
)

// The capabilities `billet dev browsers`' node assembles from.
var (
	_ provider.Provider            = (*DevBrowsers)(nil)
	_ provider.BrowserHost         = (*DevBrowsers)(nil)
	_ provider.GoldenStore         = (*DevBrowsers)(nil)
	_ provider.HostFingerprinter   = (*DevBrowsers)(nil)
	_ provider.GoldenFingerprinter = (*DevBrowsers)(nil)
	_ provider.GoldenSharer        = (*DevBrowsers)(nil)
	_ provider.GoldenFetcher       = (*DevBrowsers)(nil)
	_ provider.GoldenReclaimer     = (*DevBrowsers)(nil)
	_ provider.GoldenCapturer      = (*DevBrowsers)(nil)
	_ provider.GoldenBuildHolder   = (*DevBrowsers)(nil)
	_ provider.GoldenRemover       = (*DevBrowsers)(nil)
)

// DevBrowsersOptions are what a dev browser backend is built from.
type DevBrowsersOptions struct {
	// Owner names the dev deployment, on every container it starts.
	Owner string
	// Dir is the dev directory's own, where the backend writes its seccomp profile and its
	// builds' contexts.
	Dir string
	// Billet answers the static Linux billet a browser image carries.
	Billet func() ([]byte, error)
	// ChromeAccepted is the developer's acceptance of the google-chrome component.
	ChromeAccepted bool
	// Docker is the CLI to run, "docker" when empty.
	Docker string
	Log    *slog.Logger
}

// NewDevBrowsers builds a dev browser backend, its seccomp profile written under o.Dir.
func NewDevBrowsers(o DevBrowsersOptions) (*DevBrowsers, error) {
	if o.Owner == "" || o.Billet == nil || !filepath.IsAbs(o.Dir) {
		return nil, errors.New("docker: a dev browser backend needs an owner, a billet and an absolute directory")
	}

	profile, err := devBrowserProfile()
	if err != nil {
		return nil, err
	}

	// WHAT AN EARLIER PROCESS'S BUILDS LEFT GOES: each context holds a whole billet, and no build of
	// it runs on, since the dev directory is one process's at a time.
	if err := os.RemoveAll(filepath.Join(o.Dir, "builds")); err != nil {
		return nil, fmt.Errorf("docker: clear the dev browser's earlier builds: %w", err)
	}

	if err := os.MkdirAll(filepath.Join(o.Dir, "builds"), 0o700); err != nil {
		return nil, fmt.Errorf("docker: make the dev browser's directory: %w", err)
	}

	path := filepath.Join(o.Dir, "seccomp-browser.json")
	if err := os.WriteFile(path, profile, 0o600); err != nil {
		return nil, fmt.Errorf("docker: write the dev browser's seccomp profile: %w", err)
	}

	d := &DevBrowsers{log: o.Log, docker: o.Docker, owner: o.Owner, billet: o.Billet, chrome: o.ChromeAccepted,
		profile: path, builds: filepath.Join(o.Dir, "builds"), pending: map[string]*devBuild{}, holds: hostHolds}

	if d.docker == "" {
		d.docker = "docker"
	}

	if d.log == nil {
		d.log = slog.Default()
	}

	return d, nil
}

// Kind reports the backend this is.
func (d *DevBrowsers) Kind() config.ProviderKind { return config.ProviderDevDocker }

// Accepts takes trusted work alone: a session's container shares the developer's kernel.
func (d *DevBrowsers) Accepts(trust provider.TrustClass) error {
	if trust != provider.TrustTrusted {
		return fmt.Errorf("docker: a dev browser's container shares this machine's kernel, and takes no %s work", trust)
	}

	return nil
}

// cli is the backend's docker CLI, as Provider runs it.
func (d *DevBrowsers) cli() *Provider { return &Provider{log: d.log, docker: d.docker} }

// run invokes the docker CLI and answers its standard output.
func (d *DevBrowsers) run(ctx context.Context, args ...string) (string, error) {
	return d.cli().run(ctx, args...)
}

// imageTag is the tag a builder's image is built under.
func imageTag(builder string) string { return devImageRepo + ":" + builder }

// Launch starts a browser golden's build, and refuses anything else: this backend runs no job, and
// its sessions are started by LaunchBrowser. The build runs on after Launch answers, since a
// node's command is bounded and an image with Chrome takes minutes; GoldenHold says where it is.
func (d *DevBrowsers) Launch(ctx context.Context, spec provider.Spec) (*provider.Instance, error) {
	if spec.Workload != provider.WorkloadGoldenBuild {
		return nil, fmt.Errorf("docker: %s asks to run a %s, and a dev browser backend runs browser sessions and "+
			"builds their goldens alone", spec.Name, spec.Workload)
	}

	if spec.Application != nil {
		return nil, fmt.Errorf("docker: %s asks an application's golden, and a dev browser backend builds a "+
			"browser's alone", spec.Name)
	}

	builder, ok := provider.LeaseOf(spec.Name)
	if !ok {
		return nil, fmt.Errorf("docker: %q is no instance billet named", spec.Name)
	}

	if err := d.Accepts(spec.Trust); err != nil {
		return nil, err
	}

	if !d.chrome {
		return nil, ErrChromeNotAccepted
	}

	// THE BUILD IS RECORDED BEFORE ANYTHING SLOW, and everything slow is the build's: a Destroy asked
	// meanwhile finds it and waits for it, as for any build.
	bctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	b := &devBuild{cancel: cancel, done: make(chan struct{})}

	d.mu.Lock()

	if known, ok := d.pending[spec.Name]; ok {
		d.mu.Unlock()
		cancel()

		return buildInstance(spec.Name, stateOf(known)), nil
	}

	d.pending[spec.Name] = b
	d.mu.Unlock()

	go func() {
		defer close(b.done)

		if b.err = d.build(bctx, builder); b.err != nil {
			d.log.Warn("a dev browser image's build failed", "builder", builder, "error", b.err)
		}
	}()

	return buildInstance(spec.Name, buildState{known: true}), nil
}

// build builds builder's image: the billet it carries checked against the daemon's machine, its
// context written, and the daemon asked, under labels naming this deployment, the builder and the
// context's digest, which a capture reads back.
func (d *DevBrowsers) build(ctx context.Context, builder string) error {
	arch, err := d.daemonArch(ctx)
	if err != nil {
		return err
	}

	billet, err := d.billet()
	if err != nil {
		return fmt.Errorf("docker: the billet a browser image carries: %w", err)
	}

	if err := linuxExecutableFor(billet, arch); err != nil {
		return err
	}

	dir, err := os.MkdirTemp(d.builds, builder+"-")
	if err != nil {
		return fmt.Errorf("docker: make %s's build context: %w", builder, err)
	}

	defer func() { _ = os.RemoveAll(dir) }()

	record, err := writeDevContext(dir, billet)
	if err != nil {
		return err
	}

	_, err = d.run(ctx, "build", "--quiet", "--pull=false", "--tag", imageTag(builder),
		"--label", devImageLabel+"="+d.owner, "--label", devBuilderLabel+"="+builder,
		"--label", devRecordLabel+"="+record, dir)

	return err
}

// buildInstance is a build's instance: running while it builds and once it is built, as a builder
// held at its hold is, until Destroy; ended only once it failed. A built golden's builder is never
// one that ended by itself, which the plane would fail its golden for.
func buildInstance(name string, b buildState) *provider.Instance {
	return &provider.Instance{ID: name, Name: name, Running: !b.failed, RunningObserved: !b.failed, Ended: b.failed}
}

// DaemonFacts are what the daemon runs its containers on: what a dev node offers.
type DaemonFacts struct {
	CPUs   int
	Memory config.ByteSize
	Arch   config.Arch
}

// Daemon reads the daemon's CPUs, memory and machine, which may be fewer than this host's (a Mac's
// Docker runs a VM of its own), so a dev node offers what its containers can have.
func (d *DevBrowsers) Daemon(ctx context.Context) (DaemonFacts, error) {
	cpus, err := d.DaemonCPUs(ctx)
	if err != nil {
		return DaemonFacts{}, err
	}

	out, err := d.run(ctx, "info", "--format", "{{.MemTotal}}")
	if err != nil {
		return DaemonFacts{}, fmt.Errorf("docker: ask the daemon its memory: %w", err)
	}

	memory, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil || memory < 1 {
		return DaemonFacts{}, fmt.Errorf("docker: the daemon answered %q bytes of memory", strings.TrimSpace(out))
	}

	arch, err := d.daemonArch(ctx)
	if err != nil {
		return DaemonFacts{}, err
	}

	return DaemonFacts{CPUs: cpus, Memory: config.ByteSize(memory), Arch: arch}, nil
}

// DaemonCPUs is how many CPUs the daemon runs its containers on, which may be fewer than this
// host's (a Mac's Docker runs a VM of its own).
func (d *DevBrowsers) DaemonCPUs(ctx context.Context) (int, error) {
	out, err := d.run(ctx, "info", "--format", "{{.NCPU}}")
	if err != nil {
		return 0, fmt.Errorf("docker: ask the daemon its CPUs: %w", err)
	}

	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || n < 1 {
		return 0, fmt.Errorf("docker: the daemon answered %q CPUs", strings.TrimSpace(out))
	}

	return n, nil
}

// daemonArch is the machine the daemon runs its containers on.
func (d *DevBrowsers) daemonArch(ctx context.Context) (config.Arch, error) {
	out, err := d.run(ctx, "version", "--format", "{{.Server.Arch}}")
	if err != nil {
		return "", fmt.Errorf("docker: ask the daemon its machine: %w", err)
	}

	arch, ok := config.HostArch(strings.TrimSpace(out))
	if !ok {
		return "", fmt.Errorf("docker: the daemon runs %q, which no browser image is built for", strings.TrimSpace(out))
	}

	return arch, nil
}

// buildState is a golden build as this process knows it: known says this process started it,
// ended that its build ended, failed that it failed.
type buildState struct{ known, ended, failed bool }

// built answers name's build as this process knows it.
func (d *DevBrowsers) built(name string) buildState {
	d.mu.Lock()
	b, known := d.pending[name]
	d.mu.Unlock()

	if !known {
		return buildState{}
	}

	return stateOf(b)
}

// stateOf is b's state now.
func stateOf(b *devBuild) buildState {
	select {
	case <-b.done:
		return buildState{known: true, ended: true, failed: b.err != nil}
	default:
		return buildState{known: true}
	}
}

// devImage is a browser image as the daemon describes it.
type devImage struct {
	id     string
	owner  string
	record string
}

// image reads the image ref names, found false where the daemon says it holds none; any other
// failure is could-not-tell.
func (d *DevBrowsers) image(ctx context.Context, ref string) (devImage, bool, error) {
	out, err := d.run(ctx, "image", "inspect", "--format",
		"{{.Id}}\t{{index .Config.Labels \""+devImageLabel+"\"}}\t{{index .Config.Labels \""+devRecordLabel+"\"}}", ref)

	switch {
	case err != nil && imageMissing(err):
		return devImage{}, false, nil
	case err != nil:
		return devImage{}, false, fmt.Errorf("docker: read image %s: %w", ref, err)
	}

	f := strings.Split(strings.TrimSpace(out), "\t")
	if len(f) != 3 || f[0] == "" {
		return devImage{}, false, fmt.Errorf("docker: cannot read image %s's description", ref)
	}

	return devImage{id: f[0], owner: f[1], record: f[2]}, true, nil
}

// ours is the image ref names, this deployment's: an image another made, or none, is absent to it.
func (d *DevBrowsers) ours(ctx context.Context, ref string) (devImage, bool, error) {
	img, found, err := d.image(ctx, ref)
	if err != nil || !found || img.owner != d.owner {
		return devImage{}, false, err
	}

	return img, true, nil
}

// GoldenHold answers where name's build is: not yet while it builds, held once its image is
// there, unfit once it failed or its build ended with the process that ran it.
func (d *DevBrowsers) GoldenHold(ctx context.Context, name string) (provider.GoldenHold, error) {
	if b := d.built(name); b.known {
		switch {
		case !b.ended:
			return provider.GoldenHold{State: provider.HoldNotYet}, nil
		case b.failed:
			return provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedBuild}, nil
		}
	}

	builder, ok := provider.LeaseOf(name)
	if !ok {
		return provider.GoldenHold{}, fmt.Errorf("docker: %q is no instance billet named", name)
	}

	_, found, err := d.ours(ctx, imageTag(builder))

	switch {
	case err != nil:
		return provider.GoldenHold{}, err
	case found:
		return provider.GoldenHold{State: provider.HoldHeld}, nil
	default:
		return provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedBuild}, nil
	}
}

// PushBuildToken refuses: a browser golden reads no repository.
func (d *DevBrowsers) PushBuildToken(context.Context, string, int64, agentauth.RepositoryToken) error {
	return errors.New("docker: a browser golden's build takes no repository token")
}

// CaptureApplication refuses: this backend builds a browser's golden alone.
func (d *DevBrowsers) CaptureApplication(context.Context, string, string, string, provider.GoldenApplication,
	[]provider.ClearedToken,
) (provider.SnapshotEvidence, error) {
	return provider.SnapshotEvidence{}, errors.New("docker: a dev browser backend builds no application's golden")
}

// Capture is name's golden: its image, by id, named in the evidence every session's container is
// started from.
func (d *DevBrowsers) Capture(ctx context.Context, name, _ string, scope string) (provider.SnapshotEvidence, error) {
	builder, ok := provider.LeaseOf(name)
	if !ok {
		return provider.SnapshotEvidence{}, fmt.Errorf("docker: %q is no instance billet named", name)
	}

	b := d.built(name)
	if b.known && (!b.ended || b.failed) {
		return provider.SnapshotEvidence{}, fmt.Errorf("docker: %s's image is not built", name)
	}

	img, found, err := d.ours(ctx, imageTag(builder))

	switch {
	case err != nil:
		return provider.SnapshotEvidence{}, err
	case !found || img.record == "":
		return provider.SnapshotEvidence{}, fmt.Errorf("docker: %s's image is not on the daemon", name)
	}

	fingerprint, err := d.Fingerprint(ctx, "")
	if err != nil {
		return provider.SnapshotEvidence{}, err
	}

	// THE RECORD THE IMAGE CARRIES, so a capture asked again after a restart answers the same.
	state := sha256.Sum256([]byte(img.id))

	return provider.SnapshotEvidence{
		Deployment: d.owner, Builder: builder, Scope: scope, Disk: img.id, Fingerprint: fingerprint,
		Record: img.record, State: hex.EncodeToString(state[:]), Memory: devMemoryDigest,
	}, nil
}

// RemoveGolden removes nothing: the image is the daemon's, and its reclaim removes it.
func (d *DevBrowsers) RemoveGolden(context.Context, string, provider.SnapshotEvidence) error {
	return nil
}

// Fingerprint is the daemon's machine: a golden built for it is restored on it alone.
func (d *DevBrowsers) Fingerprint(ctx context.Context, _ string) (string, error) {
	arch, err := d.daemonArch(ctx)
	if err != nil {
		return "", err
	}

	return devFingerprintPrefix + string(arch), nil
}

// GoldenFingerprint is the daemon's machine, which every golden of its is built for.
func (d *DevBrowsers) GoldenFingerprint(ctx context.Context, _ string, _ provider.SnapshotEvidence) (string, error) {
	return d.Fingerprint(ctx, "")
}

// StoreID is the daemon's own id: its images are its store.
func (d *DevBrowsers) StoreID(ctx context.Context) (string, error) {
	out, err := d.run(ctx, "info", "--format", "{{.ID}}")
	if err != nil {
		return "", fmt.Errorf("docker: ask the daemon its id: %w", err)
	}

	id := strings.TrimSpace(out)
	if id == "" {
		return "", errors.New("docker: the daemon answered no id")
	}

	return "dev-docker:" + id, nil
}

// ShareGolden shares nothing: a golden is the daemon's image, every session's already, once it is
// there by its id.
func (d *DevBrowsers) ShareGolden(ctx context.Context, _ string, want provider.SnapshotEvidence) error {
	return d.FetchGolden(ctx, "", want)
}

// FetchGolden proves the golden's image is on the daemon by its id: ErrGoldenAbsent where it is
// not, which no fetch could change.
func (d *DevBrowsers) FetchGolden(ctx context.Context, _ string, want provider.SnapshotEvidence) error {
	_, found, err := d.ours(ctx, want.Disk)

	switch {
	case err != nil:
		return err
	case !found:
		return fmt.Errorf("docker: %w: image %s", provider.ErrGoldenAbsent, short(want.Disk))
	}

	return nil
}

// GoldenDisks lists the goldens this daemon holds of this deployment's: every image its label says
// it built, by its builder.
func (d *DevBrowsers) GoldenDisks(ctx context.Context) ([]provider.GoldenDisk, error) {
	out, err := d.run(ctx, "image", "ls", "--no-trunc", "--filter", "label="+devImageLabel+"="+d.owner,
		"--format", "{{.Repository}}\t{{.Tag}}")
	if err != nil {
		return nil, fmt.Errorf("docker: list the dev browser images: %w", err)
	}

	var disks []provider.GoldenDisk

	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}

		repo, tag, ok := strings.Cut(line, "\t")
		if !ok || strings.Contains(tag, "\t") {
			return nil, fmt.Errorf("docker: cannot read %q as an image's repository and tag", line)
		}

		if repo != devImageRepo {
			continue
		}

		disks = append(disks, provider.GoldenDisk{Builder: tag, Deployment: d.owner, Disk: true, Shared: true, Read: true})
	}

	return disks, nil
}

// ReclaimGolden removes builder's image, once no build of it runs here and no container of this
// deployment's runs from it.
func (d *DevBrowsers) ReclaimGolden(ctx context.Context, builder string) error {
	name := provider.InstanceName(builder)

	if b := d.built(name); b.known && !b.ended {
		return fmt.Errorf("%w: %s still builds", provider.ErrGoldenInUse, name)
	}

	img, found, err := d.ours(ctx, imageTag(builder))

	switch {
	case err != nil:
		return err
	case !found:
		return nil
	}

	held, err := d.list(ctx, "ancestor="+img.id)
	if err != nil {
		return err
	}

	if len(held) > 0 {
		return fmt.Errorf("%w: %d of this deployment's containers run from %s", provider.ErrGoldenInUse, len(held), name)
	}

	if _, err := d.run(ctx, "image", "rm", imageTag(builder)); err != nil && !imageMissing(err) {
		return fmt.Errorf("docker: remove %s's image: %w", name, err)
	}

	return nil
}

// Find reports the instance named name: a session's container, or a build this process runs.
func (d *DevBrowsers) Find(ctx context.Context, name string) (*provider.Instance, bool, error) {
	found, err := d.list(ctx, "name="+name)
	if err != nil {
		return nil, false, err
	}

	for _, inst := range found {
		if inst.Name == name {
			return inst, true, nil
		}
	}

	// GONE ON THE DAEMON'S WORD, which a node then asks no destroy of: what its gate held goes.
	if gate, _, _ := d.gated(); gate != nil {
		if err := d.forgetGone(ctx, gate, name); err != nil {
			return nil, false, err
		}
	}

	if b := d.built(name); b.known {
		return buildInstance(name, b), true, nil
	}

	return nil, false, nil
}

// List reports every container of this deployment's here, running or not, and every build this
// process runs; it errors rather than answering short.
func (d *DevBrowsers) List(ctx context.Context) ([]*provider.Instance, error) {
	listed, err := d.list(ctx)
	if err != nil {
		return nil, err
	}

	d.mu.Lock()
	names := make([]string, 0, len(d.pending))

	for name := range d.pending {
		names = append(names, name)
	}
	d.mu.Unlock()

	// A BUILD IS LISTED UNTIL DESTROY FORGETS IT, unless it failed: a built one is a held builder.
	for _, name := range names {
		if b := d.built(name); b.known && !b.failed {
			listed = append(listed, buildInstance(name, b))
		}
	}

	return listed, nil
}

// list is this deployment's containers, as Provider lists a job's, by the dev owner's label.
func (d *DevBrowsers) list(ctx context.Context, filters ...string) ([]*provider.Instance, error) {
	p := d.cli()
	p.owner = d.owner

	return p.listBy(ctx, devOwnerLabel, filters...)
}

// Destroy ends instance: a build this process runs, ended and waited for, or a session's container,
// stopped only once the daemon says it is gone.
func (d *DevBrowsers) Destroy(ctx context.Context, id string) (provider.Teardown, error) {
	d.mu.Lock()
	b, building := d.pending[id]
	d.mu.Unlock()

	if building {
		b.cancel()

		select {
		case <-b.done:
		case <-ctx.Done():
			return provider.TeardownRequested, ctx.Err()
		}

		d.mu.Lock()
		delete(d.pending, id)
		d.mu.Unlock()

		return provider.TeardownStopped, nil
	}

	// ONLY THIS DEPLOYMENT'S: a container another's labels name is left as it is.
	c, found, err := d.container(ctx, id)
	if err != nil {
		return provider.TeardownRequested, err
	}

	// A SESSION'S ADDRESS IS FORGOTTEN BEFORE ITS CONTAINER LEAVES THE NETWORK, so no other session
	// given it after is ever taken for this one; and the container goes only once it is. By its
	// whole id where the daemon holds it (a node destroys by the short id `docker ps` prints), else
	// by the id it was asked, which the gate matches as a prefix.
	if gate, _, _ := d.gated(); gate != nil {
		if found {
			gate.Forget(c.id)
		} else {
			gate.Forget(id)
		}
	}

	if !found {
		return provider.TeardownStopped, nil
	}

	return d.cli().Destroy(ctx, c.id)
}

// BrowserReady is nil once the daemon answers and the seccomp profile is in place.
func (d *DevBrowsers) BrowserReady(ctx context.Context) error {
	if _, err := d.run(ctx, "version", "--format", "{{.Server.Version}}"); err != nil {
		return fmt.Errorf("%w: the docker daemon does not answer: %w", provider.ErrWorkspaceNotReady, err)
	}

	if _, err := os.Stat(d.profile); err != nil {
		return fmt.Errorf("%w: the dev browser's seccomp profile: %w", provider.ErrWorkspaceNotReady, err)
	}

	return nil
}

// LaunchBrowser starts spec's session in a container of its own from want's image, and answers
// once its engine answers. Asked again, it answers the container it finds for the session running,
// and ends and starts afresh one it finds stopped. A session with a list of allowed hosts is
// refused: nothing here enforces one.
func (d *DevBrowsers) LaunchBrowser(
	ctx context.Context, spec provider.Spec, _ string, want provider.SnapshotEvidence,
) (*provider.Instance, error) {
	if err := provider.CheckBrowser(spec); err != nil {
		return nil, err
	}

	gate, network, proxy := d.gated()

	// A LIST IS HELD ONLY BEHIND THE GATE: with none, a session is on Docker's own bridge.
	if gate == nil && spec.Egress.IsHosts() {
		return nil, fmt.Errorf("docker: %s names a list of allowed hosts, which a dev browser's container on "+
			"Docker's bridge is not held to", spec.Name)
	}

	var hosts []string
	if spec.Egress.IsHosts() {
		hosts = spec.Egress.Hosts()
	}

	if err := d.Accepts(spec.Trust); err != nil {
		return nil, err
	}

	if _, ok := provider.LeaseOf(spec.Name); !ok {
		return nil, fmt.Errorf("docker: %q is no instance billet named", spec.Name)
	}

	session := spec.Browser.SessionID

	c, found, err := d.container(ctx, spec.Name)
	if err != nil {
		return nil, err
	}

	// WHAT THE GATE HOLDS UNDER THE NAME FOR ANOTHER CONTAINER goes once that one is gone or stopped.
	if gate != nil {
		if held, at, ok := gate.Admitted(spec.Name); ok && (!found || held != c.id) {
			if err := d.release(ctx, gate, held, at); err != nil {
				return nil, err
			}
		}
	}

	// KEPT ONLY WHERE IT IS WHERE IT SHOULD BE: behind the gate on the dev network alone, or, with no
	// gate, off the dev network, whose Chrome would be told a gateway no longer served.
	placed := (gate != nil && c.gated()) || (gate == nil && !c.addr.IsValid())

	switch {
	case found && c.session != session:
		return nil, fmt.Errorf("docker: %w: %s runs another session", provider.ErrNotWorkspace, spec.Name)
	case found && c.running && placed:
		// ITS ADDRESS ADMITTED AGAIN, as this process's gateway may have restarted with it; one the
		// gate refuses (its address changed in a restart) is started afresh below.
		err := d.admit(ctx, gate, spec.Name, c, session, hosts)
		if err == nil {
			inst, err := d.ready(ctx, spec.Name, session, c.id)
			if err != nil {
				return nil, err
			}

			inst.Reused = true

			return inst, nil
		}

		d.log.Warn("a dev session's running container was refused at its gateway, and is started afresh",
			"instance", spec.Name, "error", err)

		if _, err := d.Destroy(ctx, c.id); err != nil {
			return nil, err
		}
	case found:
		// NEVER ANSWERED, ENDED, OR NOT WHERE IT SHOULD BE: a fresh container holds nothing of
		// anyone's, so it is ended and started afresh.
		if _, err := d.Destroy(ctx, c.id); err != nil {
			return nil, err
		}
	}

	// COULD-NOT-TELL IS NEVER ABSENT: only the daemon's word that it holds no image of ours is.
	switch _, found, err := d.ours(ctx, want.Disk); {
	case err != nil:
		return nil, err
	case !found:
		return nil, fmt.Errorf("docker: %w: image %s", provider.ErrGoldenAbsent, short(want.Disk))
	}

	cpus, err := d.DaemonCPUs(ctx)
	if err != nil {
		return nil, err
	}

	if spec.VCPU > cpus {
		return nil, fmt.Errorf("docker: %s asks %d CPUs and the daemon runs %d", spec.Name, spec.VCPU, cpus)
	}

	// NO RAW SOCKET: a container's root forges no other address, which a gated session is known by.
	args := []string{"run", "--detach", "--init", "--name", spec.Name, "--cap-drop", "NET_RAW",
		"--label", devOwnerLabel + "=" + d.owner, "--label", devSessionLabel + "=" + session,
		"--security-opt", "seccomp=" + d.profile, "--pids-limit", strconv.Itoa(devPidsLimit),
		"--shm-size", strconv.FormatInt(devSHM, 10)}

	// ITS CPUS PINNED, NEVER A QUOTA: Chrome reads hardwareConcurrency from the CPUs it may run on,
	// which --cpus leaves at the host's and --cpuset-cpus does not (2026-12-13), and a context's
	// pinned identity holds a session to its count. Every session takes the daemon's first CPUs,
	// sharing them: a developer's sessions are few, and what they read is their count.
	if spec.VCPU > 0 {
		args = append(args, "--cpuset-cpus", "0-"+strconv.Itoa(spec.VCPU-1))
	}

	if spec.Memory > 0 {
		args = append(args, "--memory", strconv.FormatInt(int64(spec.Memory), 10))
	}

	// ITS ONE WAY OUT THE GATEWAY: on a network that reaches nothing else, its Chrome told the gateway.
	var engine []string
	if gate != nil {
		args = append(args, "--network", network)
		engine = append(engine, "--proxy", proxy)
	}

	out, err := d.run(ctx, append(append(args, want.Disk), engine...)...)
	if err != nil {
		return nil, fmt.Errorf("docker: start %s: %w", spec.Name, err)
	}

	id := strings.TrimSpace(out)

	if gate != nil {
		started, found, err := d.container(ctx, id)

		switch {
		case err != nil:
			return nil, err
		case !found:
			return nil, fmt.Errorf("docker: %s was gone once it was started", spec.Name)
		}

		// ADMITTED BEFORE ITS ENGINE ANSWERS, or the container goes: its address held by another
		// session is could-not-tell, never overwritten.
		if err := d.admit(ctx, gate, spec.Name, started, session, hosts); err != nil {
			_, derr := d.Destroy(context.WithoutCancel(ctx), id)

			return nil, errors.Join(err, derr)
		}

		// ONE ID FOR IT: the one its admission is kept under, which its destroy forgets by.
		id = started.id
	}

	return d.ready(ctx, spec.Name, session, id)
}

// admit names c, named name, at its address on the gate's network session's, with hosts; with no
// gate, nothing.
func (d *DevBrowsers) admit(
	ctx context.Context, gate SessionGate, name string, c devContainer, session string, hosts []string,
) error {
	if gate == nil {
		return nil
	}

	if !c.gated() {
		return fmt.Errorf("docker: session %s's container is not on the dev network alone", session)
	}

	err := gate.Admit(name, c.id, c.addr, session, hosts)

	// AN ADDRESS DOCKER GAVE AGAIN, held for a container that has left the network (gone, or stopped,
	// which frees it): that one is let go, and the admission asked once more.
	if holder, ok := gate.Holder(c.addr); err != nil && ok && holder != c.id {
		if rerr := d.release(ctx, gate, holder, c.addr); rerr != nil {
			return errors.Join(err, rerr)
		}

		err = gate.Admit(name, c.id, c.addr, session, hosts)
	}

	if err != nil {
		return fmt.Errorf("docker: admit session %s at the gateway: %w", session, err)
	}

	return nil
}

// release forgets container, admitted at at, once the daemon says it is no longer there: it is
// gone, stopped (which gives its address to the next container, and a new one when it is started
// again; Docker 29.9.2, 2026-12-13), or running at another address. A container running at at is
// kept, and could-not-tell forgets nothing.
func (d *DevBrowsers) release(ctx context.Context, gate SessionGate, container string, at netip.Addr) error {
	held, found, err := d.container(ctx, container)

	switch {
	case err != nil:
		return err
	case found && held.running && held.addr.Unmap() == at.Unmap():
		return nil
	}

	gate.Forget(container)

	return nil
}

// ready answers name's instance once its engine answers on its control socket, within its bound.
func (d *DevBrowsers) ready(ctx context.Context, name, session, id string) (*provider.Instance, error) {
	wait, cancel := context.WithTimeout(ctx, devReadyWithin)
	defer cancel()

	for {
		conn, err := d.dial(wait, name, session, guestbrowser.ControlPort)

		switch {
		case errors.Is(err, provider.ErrNotWorkspace) || errors.Is(err, provider.ErrWorkspaceNotRunning):
			// A CONTAINER GONE OR ENDED will not answer, however long it is waited for.
			return nil, err
		case err == nil:
			_, err = guestbrowser.Status(wait, conn)
			_ = conn.Close()

			if err == nil {
				return &provider.Instance{ID: id, Name: name, Running: true}, nil
			}
		}

		retry := time.NewTimer(250 * time.Millisecond)

		select {
		case <-wait.Done():
			retry.Stop()

			return nil, fmt.Errorf("docker: %s's engine did not answer within %s: %w", name, devReadyWithin, err)
		case <-retry.C:
		}
	}
}

// devContainer is a session's container as the daemon describes it, addr its address on the dev
// network, the zero address where it is on none.
type devContainer struct {
	id       string
	session  string
	running  bool
	addr     netip.Addr
	networks int
}

// devNoAddress is how a stopped container's address on a network renders.
const devNoAddress = "invalid IP"

// gated is whether c is on the dev network and on no other, which would be a way around the gateway.
func (c devContainer) gated() bool { return c.addr.IsValid() && c.networks == 1 }

// forgetGone forgets what the gate holds under name only once the daemon says the container it
// admitted there is gone: a container removed some other way frees its address. Could-not-tell
// forgets nothing.
func (d *DevBrowsers) forgetGone(ctx context.Context, gate SessionGate, name string) error {
	if gate == nil {
		return nil
	}

	admitted, _, ok := gate.Admitted(name)
	if !ok {
		return nil
	}

	_, found, err := d.container(ctx, admitted)

	switch {
	case err != nil:
		return fmt.Errorf("docker: read %s's last container: %w", name, err)
	case !found:
		gate.Forget(admitted)
	}

	return nil
}

// container reads name's container, found false where the daemon holds none of this deployment's
// by that name.
func (d *DevBrowsers) container(ctx context.Context, name string) (devContainer, bool, error) {
	network := d.networkName()

	out, err := d.run(ctx, "container", "inspect", "--format",
		"{{.Id}}\t{{index .Config.Labels \""+devOwnerLabel+"\"}}\t{{index .Config.Labels \""+devSessionLabel+
			"\"}}\t{{.State.Running}}\t{{with index .NetworkSettings.Networks \""+network+"\"}}{{.IPAddress}}{{end}}"+
			"\t{{len .NetworkSettings.Networks}}", name)

	switch {
	case err != nil && isAlreadyGone(err):
		return devContainer{}, false, nil
	case err != nil:
		return devContainer{}, false, fmt.Errorf("docker: read %s: %w", name, err)
	}

	f := strings.Split(strings.TrimRight(out, "\n"), "\t")
	if len(f) != 6 || f[0] == "" {
		return devContainer{}, false, fmt.Errorf("docker: cannot read %s's description", name)
	}

	networks, err := strconv.Atoi(f[5])
	if err != nil {
		return devContainer{}, false, fmt.Errorf("docker: cannot read %s's networks", name)
	}

	if f[1] != d.owner {
		return devContainer{}, false, fmt.Errorf("docker: %w: %s is not this deployment's", provider.ErrNotWorkspace, name)
	}

	c := devContainer{id: f[0], session: f[2], running: f[3] == "true", networks: networks}

	// A STOPPED CONTAINER HAS NO ADDRESS, which its network's entry renders "invalid IP" (Docker
	// 29.9.2, 2026-12-13): only a running one's unparsable address is could-not-tell.
	if f[4] != "" && (c.running || f[4] != devNoAddress) {
		addr, err := netip.ParseAddr(f[4])
		if err != nil {
			return devContainer{}, false, fmt.Errorf("docker: %s's address on the dev network: %w", name, err)
		}

		c.addr = addr
	}

	return c, true, nil
}

// devSockets are the engine's ports as its fresh sockets' names.
var devSockets = map[int]string{
	guestbrowser.ControlPort: guestbrowser.FreshControlSocket, guestbrowser.CDPPort: guestbrowser.FreshCDPSocket,
	guestbrowser.ViewPort: guestbrowser.FreshViewSocket, guestbrowser.InputPort: guestbrowser.FreshInputSocket,
}

// DialBrowser connects to a port of session's engine in instance's container: only a running
// container of this deployment's started for session, by the id the daemon names it by now,
// through `docker exec` of `billet guest browser dial`. What it answers carries the engine's bytes,
// which nothing here reads.
func (d *DevBrowsers) DialBrowser(ctx context.Context, instance, session string, port int) (io.ReadWriteCloser, error) {
	conn, err := d.dial(ctx, instance, session, port)
	if err != nil {
		return nil, err
	}

	return conn, nil
}

// dial is DialBrowser, answering the connection as the net.Conn it is.
func (d *DevBrowsers) dial(ctx context.Context, instance, session string, port int) (*execConn, error) {
	socket, ok := devSockets[port]
	if !ok {
		return nil, fmt.Errorf("docker: %s, port %d: %w", instance, port, provider.ErrNoGuestListener)
	}

	c, found, err := d.container(ctx, instance)

	switch {
	case err != nil:
		return nil, err
	case !found || c.session != session:
		return nil, fmt.Errorf("docker: %w: %s runs no such browser session", provider.ErrNotWorkspace, instance)
	case !c.running:
		return nil, fmt.Errorf("docker: %w: %s", provider.ErrWorkspaceNotRunning, instance)
	}

	return d.exec(ctx, c.id, socket)
}

// exec runs a dial of socket in container id, its input and output the connection answered.
func (d *DevBrowsers) exec(ctx context.Context, id, socket string) (*execConn, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("docker: a dial's input: %w", err)
	}

	outR, outW, err := os.Pipe()
	if err != nil {
		_, _ = inR.Close(), inW.Close()

		return nil, fmt.Errorf("docker: a dial's output: %w", err)
	}

	// #nosec G204 -- the binary is the backend's and every argument is built here: the container
	// by the id the daemon named it by, the socket one of four names.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), d.docker, "exec", "--interactive", id,
		devImageBillet, "guest", "browser", "dial", socket)
	cmd.Stdin, cmd.Stdout = inR, outW

	if err := cmd.Start(); err != nil {
		_, _, _, _ = inR.Close(), inW.Close(), outR.Close(), outW.Close()

		return nil, fmt.Errorf("docker: dial %s's %s: %w", short(id), socket, err)
	}

	// THE CHILD'S ENDS ARE ITS OWN NOW: the parent's copies closed, so the child's exit ends the
	// output and nothing else holds its input open.
	_, _ = inR.Close(), outW.Close()

	return newExecConn(cmd, inW, outR, d.log), nil
}
