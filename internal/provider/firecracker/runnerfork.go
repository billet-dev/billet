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
	"time"

	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspacenet"
)

// A TIER'S RUNNER RESTORED FROM A GOLDEN (#939) is a fork like a workspace's, in a network
// namespace of its own: every fork of one golden resumes holding the golden's MAC and
// address, which on the shared bridge would collide. Its namespace is a workspace's, made
// by the same code under the same host rules, recorded in the jail's network record
// without a workspace's identity; the node's guest-facing service, which the guest's
// metadata names on the golden's gateway, is reached through a forwarder the node holds in
// the namespace.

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
//     executables' directories (findJail, as the lifecycle's reservation looks) and no
//     cgroup at its jail's path, where a VMM would be.
//
// ANYTHING ELSE IS SOMEONE'S, AND SAYS NOTHING: a name that is no lease's, a jail found
// elsewhere, a refusal naming one (ErrJailExists), a lock that could not be taken, or a look
// that could not tell.
//
// THE CGROUP IS ASKED UNDER THIS EXECUTABLE'S DIRECTORY ALONE, and that is enough because a
// teardown removes a jail before its cgroup, and only once its stop proved the cgroup empty:
// a cgroup under another executable's directory with no jail beside it holds no VMM.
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

// forwardDialTimeout bounds the forwarder's connection to the node's guest service.
const forwardDialTimeout = 5 * time.Second

// checkRunnerFork refuses a runner's fork this node cannot run, before anything is claimed,
// so its caller boots the job cold instead: only where its egress is a list (#1751), on a
// node given a range for its veths and told where its guest service listens, of a golden
// whose network was recorded, whose gateway is where the guest's metadata sends it, and
// with the host's rules around every namespace proved in force. Its trust was Restore's to
// refuse. It answers the golden's network and the service port the namespace admits, zero
// for a tier with no cache.
func (p *Provider) checkRunnerFork(ctx context.Context, spec provider.Spec, snapshot string,
	golden compatibility,
) (goldenNetwork, uint16, error) {
	switch {
	case !provider.RunnerScope(golden.Scope):
		// ONLY A RUNNER'S GOLDEN (ADR-060), a build of its image alone: never an application's,
		// whose build ran a repository's code, nor a workspace's base.
		return goldenNetwork{}, 0, fmt.Errorf("firecracker: %s is a runner's fork, and %s is no runner's golden",
			spec.Name, snapshot)
	case spec.GuestAttach || spec.GuestHold != "" || spec.GuestSSH != nil:
		// A TERMINAL IS DIALLED ON ITS GUEST'S OWN PORT, which a runner's fork is never dialled on
		// (reachable), so a tier that may be attached to starts its job cold.
		return goldenNetwork{}, 0, fmt.Errorf("firecracker: %s's tier may be attached to, and a runner's fork is "+
			"dialled at its hold alone", spec.Name)
	case !spec.Egress.Listed():
		return goldenNetwork{}, 0, fmt.Errorf("firecracker: %s's tier has no network allowlist, and a runner's fork "+
			"runs only where its egress is a list", spec.Name)
	case !spec.RegistryMirrors.Empty():
		// THE NODE'S MIRRORS (node.registry_mirrors, which the host role sets by default) are on
		// the host's own addresses or the site's network, which a runner on the bridge reaches
		// and the host's rules around a namespace refuse: a fork would pull from wherever its
		// list allows instead, or fail to. Refused until a namespace admits each mirror's exact
		// address and port, so its job starts cold.
		return goldenNetwork{}, 0, fmt.Errorf("firecracker: %s is a runner's fork, and this node's "+
			"registry_mirrors are not reached from a runner's namespace yet", spec.Name)
	case !p.pool.IsValid():
		return goldenNetwork{}, 0, fmt.Errorf("firecracker: %s is a runner's fork, and this node has no "+
			"node.firecracker.workspace_network to give its veth an address in", spec.Name)
	case golden.Network == nil:
		return goldenNetwork{}, 0, fmt.Errorf("firecracker: %w: %s", errNotWorkspaceGolden, snapshot)
	}

	if err := p.checkGoldenNetwork(*golden.Network); err != nil {
		return goldenNetwork{}, 0, fmt.Errorf("firecracker: %w: %s: %w", errNotWorkspaceGolden, snapshot, err)
	}

	// AN UNTRUSTED TIER'S FORK ONLY ON A FIRECRACKER ITS VSOCK WAS MEASURED ON (ADR-060).
	if spec.Trust == provider.TrustUntrusted {
		if err := p.untrustedForkReady(ctx, spec); err != nil {
			return goldenNetwork{}, 0, err
		}
	}

	service, err := p.forkService(spec, *golden.Network)
	if err != nil {
		return goldenNetwork{}, 0, err
	}

	if err := p.checkPoolRoutes(ctx); err != nil {
		return goldenNetwork{}, 0, err
	}

	if err := p.ensureHostRules(ctx); err != nil {
		return goldenNetwork{}, 0, fmt.Errorf("firecracker: %s is a runner's fork, and the host's rules around "+
			"namespaces are not in force: %w", spec.Name, err)
	}

	return *golden.Network, service, nil
}

// forkService is the port a runner's fork reaches the node's guest service on, through its
// gateway: the port of the endpoint its metadata names, which must be the golden's gateway
// and the port the node's service listens on. Zero for a job given no cache endpoint.
func (p *Provider) forkService(spec provider.Spec, network goldenNetwork) (uint16, error) {
	if spec.CacheEndpoint == "" {
		return 0, nil
	}

	if !p.guestService.IsValid() {
		return 0, fmt.Errorf("firecracker: %s is a runner's fork with a cache, and this provider was not told "+
			"where the node's guest service listens", spec.Name)
	}

	gateway, err := netip.ParsePrefix(network.Gateway)
	if err != nil {
		return 0, fmt.Errorf("firecracker: the golden's gateway %q does not read: %w", network.Gateway, err)
	}

	u, err := url.Parse(spec.CacheEndpoint)
	if err != nil || u.Scheme != "http" || u.Port() == "" {
		return 0, fmt.Errorf("firecracker: %s's cache endpoint is not an http origin with a port", spec.Name)
	}

	host, err := netip.ParseAddr(u.Hostname())
	if err != nil {
		return 0, fmt.Errorf("firecracker: %s's cache endpoint names no address", spec.Name)
	}

	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || port == 0 {
		return 0, fmt.Errorf("firecracker: %s's cache endpoint names no port", spec.Name)
	}

	// THE GUEST SENDS TO ITS GATEWAY, the golden's, which inside the namespace is the tap's
	// own address: a golden built behind another bridge address would send its cache
	// somewhere nothing in the namespace answers, so it is never forked here.
	if host != gateway.Addr() {
		return 0, fmt.Errorf("firecracker: %s's cache endpoint is on %s, and its golden's gateway is %s, so the "+
			"golden was built behind another bridge", spec.Name, host, gateway.Addr())
	}

	if port != uint64(p.guestService.Port()) {
		return 0, fmt.Errorf("firecracker: %s's cache endpoint is on port %d, and the node's guest service "+
			"listens on %d", spec.Name, port, p.guestService.Port())
	}

	if workspacenet.ReservedService(uint16(port)) {
		return 0, fmt.Errorf("firecracker: %s's cache endpoint is on a port its namespace serves itself", spec.Name)
	}

	return uint16(port), nil
}

// runnerRecordFor is the network a runner's fork will have, from the tap index it was
// given, the golden's network and its service port: a workspace's record with no
// workspace's identity, preview or home.
func (p *Provider) runnerRecordFor(res resources, network goldenNetwork, service uint16, spec provider.Spec,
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
		Runner: true, Service: service,
	}

	if _, err := rec.parse(); err != nil {
		return workspaceRecord{}, err
	}

	return rec, nil
}

// forwarder carries each connection its listener takes, inside a fork's namespace, to the
// node's guest service in the host's namespace, until it is closed.
type forwarder struct {
	ln     net.Listener
	to     netip.AddrPort
	log    *slog.Logger
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// serveGuestService starts a runner's fork's forwarder on its gateway, bound to its tap, and
// holds it on w; a namespace with no service port gets none.
func (p *Provider) serveGuestService(ctx context.Context, name string, w *workspaceNet, tap string,
	n workspaceNetwork,
) error {
	if n.service == 0 {
		return nil
	}

	if !p.guestService.IsValid() {
		return errors.New("this provider was not told where the node's guest service listens")
	}

	ln, err := w.ns.ListenService(ctx, tap, n.lease.Gateway.Addr(), n.service)
	if err != nil {
		return err
	}

	// IT OUTLIVES THE LAUNCH THAT MADE IT, as the guest does: ended only by its close.
	serving, cancel := context.WithCancel(context.WithoutCancel(ctx))
	f := &forwarder{ln: ln, to: p.guestService, log: p.log.With("runner", name), cancel: cancel}

	w.serviceMu.Lock()
	w.service = f
	w.serviceMu.Unlock()

	f.wg.Add(1)

	go f.serve(serving)

	return nil
}

// keepGuestService gives w, the namespace a recovery holds anew, a runner's fork's
// forwarder: the one this process already serves there, moved over so replacing the old
// hold ends none of the job's connections, or a new one when this process holds none in
// that namespace (a node that restarted).
func (p *Provider) keepGuestService(ctx context.Context, name string, w *workspaceNet, tap string,
	n workspaceNetwork,
) error {
	if n.service == 0 {
		return nil
	}

	if old := p.workspaces.get(name); old != nil && old != w {
		if sameNamespace(w.ns, old.ns) == nil {
			old.serviceMu.Lock()
			f := old.service
			old.service = nil
			old.serviceMu.Unlock()

			if f != nil {
				w.serviceMu.Lock()
				w.service = f
				w.serviceMu.Unlock()

				return nil
			}
		}
	}

	return p.serveGuestService(ctx, name, w, tap, n)
}

// forwardBackoff bounds how long serve waits after a refused Accept before asking again.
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

				f.log.Warn("a runner's fork's forwarder could not take a connection, and asks again", "error", err)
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

		f.wg.Add(1)

		go f.carry(ctx, c)
	}
}

// carry joins one guest connection to the node's guest service, each way until either end
// closes, and both closes when the forwarder does.
func (f *forwarder) carry(ctx context.Context, c net.Conn) {
	defer f.wg.Done()
	defer c.Close()

	d := net.Dialer{Timeout: forwardDialTimeout}

	up, err := d.DialContext(ctx, "tcp", f.to.String())
	if err != nil {
		// THE GUEST'S CONNECTION ENDS, as one to a service that is down would; said, so a
		// cache service that is down or moved is visible.
		if ctx.Err() == nil {
			f.log.Warn("a runner's fork could not be carried to the node's guest service", "service", f.to,
				"error", err)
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
