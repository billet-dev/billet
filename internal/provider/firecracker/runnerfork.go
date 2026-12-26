package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// A TIER'S RUNNER RESTORED FROM A GOLDEN (#939) is a fork like a workspace's, in a network
// namespace of its own: every fork of one golden resumes holding the golden's MAC and
// address, which on the shared bridge would collide. Its namespace is a workspace's, made
// by the same code under the same host rules, recorded in the jail's network record
// without a workspace's identity; the node's guest-facing service, which the guest's
// metadata names on the golden's gateway, is reached through a forwarder the node holds in
// the namespace, and so is each of the node's registry mirrors, on its own port.

// runnerFork reports whether a start is a tier's runner restored from a golden into a
// namespace of its own.
func runnerFork(spec provider.Spec, snapshot string) bool {
	return snapshot != "" && spec.Workload == provider.WorkloadJob && spec.Forked
}

// neverReleased answers err marked provider.ErrNeverReleased when a runner's fork that
// failed is proved never released and gone, so its job may start cold, and err as it is
// otherwise. Both proofs, under the lease's lock (taken here unless the caller holds it):
//   - its release never began, nor did its guest say it was released (errReleaseBegun);
//   - nothing of the lease is on this host: no jail of its name under any of Firecracker's
//     executables' directories (findJail, as the lifecycle's reservation looks), no
//     cgroup at its jail's path, where a VMM would be, and none of its name under any other
//     executable's that holds a process (vmmGoneWithJail).
//
// ANYTHING ELSE IS SOMEONE'S, AND SAYS NOTHING: a name that is no lease's, a jail found
// elsewhere, a refusal naming one (ErrJailExists), a lock that could not be taken, or a look
// that could not tell.
//
// AT ITS JAIL'S PATH EVEN AN EMPTIED CGROUP REFUSES, since a VMM was there; under another
// executable's one that holds nothing is a teardown's remainder.
func (p *Provider) neverReleased(ctx context.Context, name string, held bool, err error) error {
	if err == nil || errors.Is(err, errReleaseBegun) || errors.Is(err, provider.ErrNeverReleased) ||
		errors.Is(err, ErrJailExists) {
		return err
	}

	if _, ours := provider.LeaseOf(name); !ours {
		return err
	}

	// ON A BOUND OF ITS OWN, so a refusal that came of its caller's deadline is judged too.
	if !held {
		lockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), neverReleasedLockWait)
		defer cancel()

		unlock, lockErr := p.lockLease(lockCtx, name)
		if lockErr != nil {
			return err
		}
		defer unlock()
	}

	if _, found, findErr := p.findJail(name); findErr != nil || found {
		return err
	}

	if state, stateErr := p.cgroupStateFn(p.jailFor(name)); stateErr != nil || state != cgroupAbsent {
		return err
	}

	if p.vmmGoneWithJail(name) != nil {
		return err
	}

	return fmt.Errorf("%w: %w", provider.ErrNeverReleased, err)
}

// neverReleasedLockWait bounds the judgement's wait for a lease's lock it does not hold.
const neverReleasedLockWait = 5 * time.Second

// untrustedForkMeasured are the Firecracker releases ADR-060's measurement was made on: an
// untrusted tier's runner is forked only on one of them. A NEW RELEASE IS ADDED HERE ONLY ONCE
// TestRealFirecrackerARunnersForkReachesNoHostOverVsock has passed on it, its measurement
// recorded in ADR-060: a release that changes the vsock device's model changes what a root job
// reaches through it, and until then a host running it starts an untrusted job cold.
var untrustedForkMeasured = [][3]int{{1, 16, 2}}

// untrustedForkReady refuses an untrusted tier's fork on a VMM that is not exactly a release
// ADR-060 was measured on: a later one among them, a prerelease, and a version that could not
// be read.
func (p *Provider) untrustedForkReady(ctx context.Context, spec provider.Spec) error {
	line, got, release, err := p.vmmVersion(ctx)
	if err != nil {
		return fmt.Errorf("firecracker: %s is an untrusted tier's runner, and whether %s is a Firecracker its "+
			"fork was measured on could not be told: %w", spec.Name, p.execPath, err)
	}

	if !release || !slices.Contains(untrustedForkMeasured, got) {
		return fmt.Errorf("firecracker: %s is an untrusted tier's runner, and %s is %s, which ADR-060's "+
			"measurement of a fork's vsock was not made on", spec.Name, p.execPath, bounded(line))
	}

	return nil
}

// refuseVsockListeners refuses a jail whose run directory holds a socket a connection from its
// guest's vsock would reach: Firecracker connects one to the host only through
// `<uds_path>_<port>` beside the jail's own socket (ADR-060). A directory that cannot be read
// is could-not-tell, and refused too.
func refuseVsockListeners(j jail) error {
	dir := filepath.Dir(filepath.Join(j.root(), guestVsockSocket))
	own := filepath.Base(guestVsockSocket)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("firecracker: %s is not released, since what listens on its vsock could not be told: %w",
			j.id, err)
	}

	for _, e := range entries {
		if strings.HasPrefix(e.Name(), own+"_") {
			return fmt.Errorf("firecracker: %s is not released, since its jail holds %s, a listener its guest's "+
				"vsock reaches", j.id, bounded(e.Name()))
		}
	}

	return nil
}

// forwardDialTimeout bounds a forwarder's connection to what it carries the guest to.
const forwardDialTimeout = 5 * time.Second

// forkWays is what a runner's fork reaches through its gateway: the node's guest service on
// its port (zero for a tier with no cache) and the address its metadata names it by where that
// is not the gateway (invalid where it is), and the node's registry mirrors.
type forkWays struct {
	service     uint16
	serviceAddr netip.Addr
	mirrors     []workspaceMirror
}

var _ provider.RunnerForkGate = (*Provider)(nil)

// RunnerForkSupported refuses a node with no range for its forks' veths, whose every runner's fork
// checkRunnerFork refuses.
func (p *Provider) RunnerForkSupported() error {
	if !p.pool.IsValid() {
		return fmt.Errorf("%w: it has no node.firecracker.workspace_network to give a fork's veth an address in",
			provider.ErrRunnerForkUnsupported)
	}

	return nil
}

// checkRunnerFork refuses a runner's fork this node cannot run, before anything is claimed,
// so its caller boots the job cold instead: only where its egress is a list or the host role's
// guard is proved to keep a cold runner off what a fork is refused (#1751), on a
// node given a range for its veths and told where its guest service listens, of a golden
// whose network was recorded, whose gateway is where the guest's metadata sends it, whose
// mirrors are on the host's bridges, and with the host's rules around every namespace proved
// in force. Its trust was Restore's to refuse. It answers the golden's network and what the
// namespace admits.
func (p *Provider) checkRunnerFork(ctx context.Context, spec provider.Spec, snapshot string,
	golden compatibility,
) (goldenNetwork, forkWays, error) {
	switch {
	case !provider.RunnerScope(golden.Scope):
		// ONLY A RUNNER'S GOLDEN (ADR-060), a build of its image alone: never an application's,
		// whose build ran a repository's code, nor a workspace's base.
		return goldenNetwork{}, forkWays{}, fmt.Errorf("firecracker: %s is a runner's fork, and %s is no runner's golden",
			spec.Name, snapshot)
	case spec.GuestAttach || spec.GuestHold != "" || spec.GuestSSH != nil:
		// A TERMINAL IS DIALLED ON ITS GUEST'S OWN PORT, which a runner's fork is never dialled on
		// (reachable), so a tier that may be attached to starts its job cold.
		return goldenNetwork{}, forkWays{}, fmt.Errorf("firecracker: %s's tier may be attached to, and a runner's fork is "+
			"dialled at its hold alone", spec.Name)
	case !spec.Egress.Listed() && p.egress == nil:
		return goldenNetwork{}, forkWays{}, fmt.Errorf("firecracker: %s's tier has no network allowlist, and this "+
			"provider has no egress host to watch a runner's fork by", spec.Name)
	case !p.pool.IsValid():
		return goldenNetwork{}, forkWays{}, fmt.Errorf("firecracker: %s is a runner's fork, and this node has no "+
			"node.firecracker.workspace_network to give its veth an address in", spec.Name)
	case golden.Network == nil:
		return goldenNetwork{}, forkWays{}, fmt.Errorf("firecracker: %w: %s", errNotWorkspaceGolden, snapshot)
	}

	if err := p.checkGoldenNetwork(*golden.Network); err != nil {
		return goldenNetwork{}, forkWays{}, fmt.Errorf("firecracker: %w: %s: %w", errNotWorkspaceGolden, snapshot, err)
	}

	// AN OPEN TIER'S FORK ONLY WHERE IT REACHES WHAT ITS COLD RUNNER DOES (#1751): the host's rules
	// around a namespace refuse it every internal range, and a cold runner on the bridge is refused
	// them only by the host role's guard, whose set an operator may narrow. Measured on billet-testenv
	// (2026-12-10) under the role's defaults, the two reach the same but for the host's on-link public
	// neighbours, which only the cold runner reaches (#1320), the cache and the mirrors, which a fork
	// reaches through its forwarders, and the host's other addresses, which neither reaches.
	if !spec.Egress.Listed() {
		// A ROUTED GUEST IS WATCHED, so its host must be ready to watch it, as a listed one's is.
		if err := p.EgressReady(); err != nil {
			return goldenNetwork{}, forkWays{}, fmt.Errorf("firecracker: %s is an open tier's runner's fork, and "+
				"this host cannot watch one: %w", spec.Name, err)
		}

		if err := p.egress.CheckGuestsInternal(ctx, p.bridgeFor(spec.Trust)); err != nil {
			return goldenNetwork{}, forkWays{}, fmt.Errorf("firecracker: %s is an open tier's runner's fork, and the "+
				"host's guard is not proved to keep its cold runner off what a fork is refused: %w", spec.Name, err)
		}
	}

	// AN UNTRUSTED TIER'S FORK ONLY ON A FIRECRACKER ITS VSOCK WAS MEASURED ON (ADR-060).
	if spec.Trust == provider.TrustUntrusted {
		if err := p.untrustedForkReady(ctx, spec); err != nil {
			return goldenNetwork{}, forkWays{}, err
		}
	}

	service, serviceAddr, err := p.forkService(spec, *golden.Network)
	if err != nil {
		return goldenNetwork{}, forkWays{}, err
	}

	mirrors, err := p.forkMirrors(spec, *golden.Network, service)
	if err != nil {
		return goldenNetwork{}, forkWays{}, err
	}

	if err := p.checkPoolRoutes(ctx); err != nil {
		return goldenNetwork{}, forkWays{}, err
	}

	if err := p.ensureHostRules(ctx); err != nil {
		return goldenNetwork{}, forkWays{}, fmt.Errorf("firecracker: %s is a runner's fork, and the host's rules around "+
			"namespaces are not in force: %w", spec.Name, err)
	}

	return *golden.Network, forkWays{service: service, serviceAddr: serviceAddr, mirrors: mirrors}, nil
}

// forkService is the port a runner's fork reaches the node's guest service on, through its
// gateway, and the address its metadata names it by where that is not the gateway: the
// endpoint's, which must be the golden's gateway or another of the host's bridges' addresses
// (the node's one service address, on the trusted bridge, while an untrusted tier's golden is
// built behind the untrusted one, which a cold runner reaches through the guard's admit of the
// service's port), on the port the node's service listens on. Zero for a job given no cache
// endpoint.
func (p *Provider) forkService(spec provider.Spec, network goldenNetwork) (uint16, netip.Addr, error) {
	if spec.CacheEndpoint == "" {
		return 0, netip.Addr{}, nil
	}

	if !p.guestService.IsValid() {
		return 0, netip.Addr{}, fmt.Errorf("firecracker: %s is a runner's fork with a cache, and this provider was not told "+
			"where the node's guest service listens", spec.Name)
	}

	gateway, err := netip.ParsePrefix(network.Gateway)
	if err != nil {
		return 0, netip.Addr{}, fmt.Errorf("firecracker: the golden's gateway %q does not read: %w", network.Gateway, err)
	}

	u, err := url.Parse(spec.CacheEndpoint)
	if err != nil || u.Scheme != "http" || u.Port() == "" {
		return 0, netip.Addr{}, fmt.Errorf("firecracker: %s's cache endpoint is not an http origin with a port", spec.Name)
	}

	host, err := netip.ParseAddr(u.Hostname())
	if err != nil {
		return 0, netip.Addr{}, fmt.Errorf("firecracker: %s's cache endpoint names no address", spec.Name)
	}

	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || port == 0 {
		return 0, netip.Addr{}, fmt.Errorf("firecracker: %s's cache endpoint names no port", spec.Name)
	}

	// THE GATEWAY, OR THE NODE'S SERVICE ADDRESS ON ANOTHER OF THE HOST'S BRIDGES, read now: inside
	// the namespace the gateway is the tap's own address, and the namespace sends the service's one
	// on another bridge to the forwarder there. Anything else, bridges that cannot be read among it,
	// is never forked.
	var named netip.Addr

	if host != gateway.Addr() {
		bridges, err := p.bridgeAddresses()
		if err != nil {
			return 0, netip.Addr{}, fmt.Errorf("firecracker: %s is a runner's fork whose cache endpoint is not its "+
				"golden's gateway: %w", spec.Name, err)
		}

		if !host.Is4() || host != p.guestService.Addr() || !slices.Contains(bridges, host) ||
			gateway.Masked().Contains(host) {
			return 0, netip.Addr{}, fmt.Errorf("firecracker: %s's cache endpoint is on %s, which is neither its golden's "+
				"gateway %s nor another of this host's bridges", spec.Name, host, gateway.Addr())
		}

		named = host
	}

	if port != uint64(p.guestService.Port()) {
		return 0, netip.Addr{}, fmt.Errorf("firecracker: %s's cache endpoint is on port %d, and the node's guest service "+
			"listens on %d", spec.Name, port, p.guestService.Port())
	}

	if workspacenet.ReservedService(uint16(port)) {
		return 0, netip.Addr{}, fmt.Errorf("firecracker: %s's cache endpoint is on a port its namespace serves itself", spec.Name)
	}

	return uint16(port), named, nil
}

// forkMirrors is each registry mirror the guest's metadata names, as its fork reaches it: the
// address and port its forwarder carries the guest to (#939). A FORK REACHES ONLY WHAT A COLD
// RUNNER DOES: a mirror is the host's own, on one of its bridges' addresses, which the host
// role's guard admits a bridge's guest to on its port, never a name, another host's address or
// the site's network, and its port is one no other way through the gateway takes. Anything else
// starts the job cold. None for a node naming no mirrors.
func (p *Provider) forkMirrors(spec provider.Spec, network goldenNetwork, service uint16) ([]workspaceMirror, error) {
	if spec.RegistryMirrors.Empty() {
		return nil, nil
	}

	gateway, err := netip.ParsePrefix(network.Gateway)
	if err != nil {
		return nil, fmt.Errorf("firecracker: the golden's gateway %q does not read: %w", network.Gateway, err)
	}

	// THE BRIDGES' ADDRESSES AS THE HOST HOLDS THEM NOW: one that cannot be read is could-not-tell,
	// and the job starts cold.
	bridges, err := p.bridgeAddresses()
	if err != nil {
		return nil, fmt.Errorf("firecracker: %s is a runner's fork with registry mirrors: %w", spec.Name, err)
	}

	ports := map[uint16]bool{service: service != 0}
	out := make([]workspaceMirror, 0, 3)

	for _, origin := range []string{spec.RegistryMirrors.DockerIO, spec.RegistryMirrors.GHCRIO,
		spec.RegistryMirrors.QuayIO} {
		u, err := url.Parse(origin)
		if err != nil || u.Scheme != "https" {
			return nil, fmt.Errorf("firecracker: %s has a registry mirror that is not an https origin", spec.Name)
		}

		addr, err := netip.ParseAddr(u.Hostname())
		if err != nil || !addr.Is4() || !slices.Contains(bridges, addr) {
			return nil, fmt.Errorf("firecracker: %s is a runner's fork, and its registry mirror %s is not on an "+
				"address of this host's bridges, so a fork would not reach it as a cold runner does", spec.Name, origin)
		}

		port := uint64(443)
		if u.Port() != "" {
			if port, err = strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
				return nil, fmt.Errorf("firecracker: %s's registry mirror %s names no port", spec.Name, origin)
			}
		}

		// ITS PORT IS ITS OWN ON THE GATEWAY, where every way the namespace admits is told apart by
		// its port alone.
		if workspacenet.ReservedService(uint16(port)) || ports[uint16(port)] {
			return nil, fmt.Errorf("firecracker: %s is a runner's fork, and its registry mirror %s is on a port "+
				"its gateway already serves", spec.Name, origin)
		}

		// ON THE GUEST'S OWN LINK, but not its gateway, the guest would ask its neighbours for it.
		if addr != gateway.Addr() && gateway.Masked().Contains(addr) {
			return nil, fmt.Errorf("firecracker: %s is a runner's fork, and its registry mirror %s is on its "+
				"golden's link", spec.Name, origin)
		}

		ports[uint16(port)] = true
		out = append(out, workspaceMirror{Address: addr.String(), Port: uint16(port)})
	}

	return out, nil
}

// bridgeAddresses is the address of each of the node's bridges, as the host holds it now; one
// that cannot be read is an error, never a bridge with none.
func (p *Provider) bridgeAddresses() ([]netip.Addr, error) {
	var out []netip.Addr

	for _, bridge := range []string{p.cfg.Bridge, p.cfg.UntrustedBridge} {
		if bridge == "" {
			continue
		}

		addr, err := p.bridgeAddress(bridge)
		if err != nil {
			return nil, fmt.Errorf("the address of %s could not be read: %w", bridge, err)
		}

		out = append(out, addr.Addr())
	}

	return out, nil
}

// runnerRecordFor is the network a runner's fork will have, from the tap index it was
// given, the golden's network and what it reaches through its gateway: a workspace's record
// with no workspace's identity, preview or home.
func (p *Provider) runnerRecordFor(res resources, network goldenNetwork, ways forkWays, spec provider.Spec,
) (workspaceRecord, error) {
	index, err := tapIndex(res.Tap)
	if err != nil {
		return workspaceRecord{}, fmt.Errorf("firecracker: the tap of %s: %w", spec.Name, err)
	}

	link, err := workspacenet.LinkFor(p.pool, index)
	if err != nil {
		return workspaceRecord{}, err
	}

	rec := workspaceRecord{
		Link: link.Host, HostAddr: link.HostAddr.String(), NamespaceAddr: link.NamespaceAddr.String(),
		Address: network.Address, MAC: network.MAC, Gateway: network.Gateway, GatewayMAC: network.GatewayMAC,
		Runner: true, Service: ways.service, Mirrors: slices.Clone(ways.mirrors),
	}

	if ways.serviceAddr.IsValid() {
		rec.ServiceAddr = ways.serviceAddr.String()
	}

	if _, err := rec.parse(); err != nil {
		return workspaceRecord{}, err
	}

	return rec, nil
}

// forwarder carries each connection its listener takes, inside a fork's namespace, to what
// it names in the host's namespace (the node's guest service, or a registry mirror), until
// it is closed.
type forwarder struct {
	ln     net.Listener
	to     netip.AddrPort
	what   string
	log    *slog.Logger
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// slots is the fork's connections in flight, shared by every forwarder of its namespace
	// (maxForkConnections), and refusedAt when it last said it could not carry one.
	slots     chan struct{}
	refusedAt atomic.Int64
}

// maxForkConnections bounds the connections a fork's forwarders carry at once, together: each
// holds two descriptors and goroutines in the node process, so a root job opening connections
// to its gateway without end would otherwise exhaust the node every other job runs under. One
// past it is closed as soon as it is taken. A pull asks a few at once (Docker's default is three
// downloads a pull), so a job's own work stays far below it.
const maxForkConnections = 256

// forwardsOf is each way a runner's fork's namespace takes its guest's connections on its
// gateway, by its port, to what in the host's namespace: the node's guest service, then each
// registry mirror at its own address. None for a namespace with no service and no mirror. A
// RECORDED MIRROR IS CARRIED ONLY TO ONE OF THE HOST'S BRIDGES AS IT IS NOW: a recovery after the
// node's mirrors or bridges changed serves none that is not, and none at all where the bridges
// cannot be read, so no forwarder dials an address only an old configuration named.
func (p *Provider) forwardsOf(name string, n workspaceNetwork) ([]forward, error) {
	var out []forward

	if n.service != 0 {
		if !p.guestService.IsValid() {
			return nil, errors.New("this provider was not told where the node's guest service listens")
		}

		out = append(out, forward{port: n.service, to: p.guestService, what: "the node's guest service"})
	}

	if len(n.mirrors) == 0 {
		return out, nil
	}

	bridges, err := p.bridgeAddresses()
	if err != nil {
		p.log.Warn("a runner's fork's registry mirrors are not served, since this host's bridges could not be read",
			"runner", name, "error", err)

		return out, nil
	}

	for _, m := range n.mirrors {
		if !slices.Contains(bridges, m.Addr) {
			p.log.Warn("a runner's fork's registry mirror is not served, since it is on no bridge of this host now",
				"runner", name, "mirror", netip.AddrPortFrom(m.Addr, m.Port))

			continue
		}

		out = append(out, forward{port: m.Port, to: netip.AddrPortFrom(m.Addr, m.Port), what: "a registry mirror"})
	}

	return out, nil
}

// forward is one way through a fork's gateway: its port there, and where it is carried to.
type forward struct {
	port uint16
	to   netip.AddrPort
	what string
}

// serveGuestService starts a runner's fork's forwarders on its gateway, bound to its tap, and
// holds them on w; a namespace with no way through its gateway gets none. ONE THAT CANNOT
// LISTEN closes those already started, so the launch's unwind finds none of them.
func (p *Provider) serveGuestService(ctx context.Context, name string, w *workspaceNet, tap string,
	n workspaceNetwork,
) error {
	forwards, err := p.forwardsOf(name, n)
	if err != nil || len(forwards) == 0 {
		return err
	}

	started := make([]*forwarder, 0, len(forwards))
	slots := make(chan struct{}, maxForkConnections)

	for _, fw := range forwards {
		ln, err := w.ns.ListenService(ctx, tap, n.lease.Gateway.Addr(), fw.port)
		if err != nil {
			for _, f := range started {
				f.close()
			}

			return fmt.Errorf("listen for %s on %d: %w", fw.what, fw.port, err)
		}

		// IT OUTLIVES THE LAUNCH THAT MADE IT, as the guest does: ended only by its close.
		serving, cancel := context.WithCancel(context.WithoutCancel(ctx))
		f := &forwarder{ln: ln, to: fw.to, what: fw.what, log: p.log.With("runner", name), cancel: cancel,
			slots: slots}

		f.wg.Add(1)

		go f.serve(serving)

		started = append(started, f)
	}

	w.forwardMu.Lock()
	w.forwarders = started
	w.forwardMu.Unlock()

	return nil
}

// keepGuestService gives w, the namespace a recovery holds anew, a runner's fork's
// forwarders: those this process already serves there, moved over so replacing the old hold
// ends none of the job's connections, or new ones when this process holds none in that
// namespace (a node that restarted).
func (p *Provider) keepGuestService(ctx context.Context, name string, w *workspaceNet, tap string,
	n workspaceNetwork,
) error {
	if n.service == 0 && len(n.mirrors) == 0 {
		return nil
	}

	if old := p.workspaces.get(name); old != nil && old != w {
		if sameNamespace(w.ns, old.ns) == nil {
			old.forwardMu.Lock()
			forwarders := old.forwarders
			old.forwarders = nil
			old.forwardMu.Unlock()

			if len(forwarders) > 0 {
				w.forwardMu.Lock()
				w.forwarders = forwarders
				w.forwardMu.Unlock()

				return nil
			}
		}
	}

	return p.serveGuestService(ctx, name, w, tap, n)
}

const forwardBackoff = time.Second

// serve takes the guest's connections until the forwarder is closed. ONLY A CLOSE ENDS IT:
// a refused Accept (a descriptor limit reached) is waited out and asked again, as
// net/http's server does, since a forwarder that ended otherwise would leave the job
// without its caches for the rest of its run, its namespace still held.
func (f *forwarder) serve(ctx context.Context) {
	defer f.wg.Done()

	wait := 5 * time.Millisecond

	var said time.Time

	for {
		c, err := f.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				return
			}

			// SAID AT ITS FIRST REFUSAL AND ONCE A MINUTE WHILE IT LASTS, so a job without its
			// caches is visible without a line a second.
			if time.Since(said) >= time.Minute {
				said = time.Now()

				f.log.Warn("a runner's fork's forwarder could not take a connection, and asks again", "to", f.what,
					"error", err)
			}

			timer := time.NewTimer(wait)

			select {
			case <-ctx.Done():
				timer.Stop()

				return
			case <-timer.C:
			}

			wait = min(2*wait, forwardBackoff)

			continue
		}

		// A NEW EPISODE OF REFUSALS IS SAID AGAIN, however soon.
		wait, said = 5*time.Millisecond, time.Time{}

		// ONE PAST THE FORK'S BOUND IS CLOSED, as a service that is full would.
		select {
		case f.slots <- struct{}{}:
		default:
			_ = c.Close()

			f.refused("a runner's fork holds as many connections as its forwarders carry at once, and one more " +
				"was closed")

			continue
		}

		f.wg.Add(1)

		go f.carry(ctx, c)
	}
}

// refused says why a connection was not carried at the first refusal and once a minute after, so a
// job that opens connections without end, or a target that is down, costs the node's journal a line
// a minute.
func (f *forwarder) refused(msg string, args ...any) {
	now := time.Now().UnixNano()

	if last := f.refusedAt.Load(); now-last < int64(time.Minute) || !f.refusedAt.CompareAndSwap(last, now) {
		return
	}

	f.log.Warn(msg, append([]any{"to", f.what}, args...)...)
}

// carry joins one guest connection to what its forwarder names, each way until either end
// closes, and both closes when the forwarder does.
func (f *forwarder) carry(ctx context.Context, c net.Conn) {
	defer f.wg.Done()
	defer func() { <-f.slots }()
	defer c.Close()

	d := net.Dialer{Timeout: forwardDialTimeout}

	up, err := d.DialContext(ctx, "tcp", f.to.String())
	if err != nil {
		// THE GUEST'S CONNECTION ENDS, as one to a service that is down would; said, so a
		// cache service or a mirror that is down or moved is visible.
		if ctx.Err() == nil {
			f.refused("a runner's fork could not be carried to what its forwarder names", "at", f.to, "error", err)
		}

		return
	}
	defer up.Close()

	stop := context.AfterFunc(ctx, func() {
		_ = c.Close()
		_ = up.Close()
	})
	defer stop()

	done := make(chan struct{}, 2)

	pipe := func(dst, src net.Conn) {
		// A WAY THAT ENDED, by either end's close or a reset, ends only itself: what ended
		// it is the guest's or the service's to say, never the forwarder's.
		_, copyErr := io.Copy(dst, src)

		// HALF-CLOSED, so the other way finishes what it was sending; a whole close follows
		// once both ways are done.
		if tcp, ok := dst.(interface{ CloseWrite() error }); ok && copyErr == nil {
			if err := tcp.CloseWrite(); err != nil {
				_ = dst.Close()
			}
		} else {
			_ = dst.Close()
		}

		done <- struct{}{}
	}

	go pipe(up, c)
	go pipe(c, up)

	<-done
	<-done
}

// close stops taking connections, ends every one it carries, and waits for them.
func (f *forwarder) close() {
	if f == nil {
		return
	}

	f.cancel()
	_ = f.ln.Close()
	f.wg.Wait()
}
