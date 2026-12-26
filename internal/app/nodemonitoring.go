package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"path/filepath"
	"time"

	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/metrics"
	"github.com/billet-dev/billet/internal/node"
	"github.com/billet-dev/billet/internal/nodeclient"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/firecracker"
	jobusage "github.com/billet-dev/billet/internal/usage"
	"github.com/billet-dev/billet/internal/usage/flows"
	"github.com/billet-dev/billet/internal/wallmeter"
)

// FirecrackerOptions are the provider options node configuration implies
// beyond the logger: with node.monitoring, the jailer is asked to account for
// memory and io where the host proves it can. billet check builds its provider
// with them too, so it refuses what the node would. The egress host does nothing
// until a node prepares it, so a provider built only to ask changes nothing.
func FirecrackerOptions(cfg *config.Config) []firecracker.Option {
	opts := []firecracker.Option{
		firecracker.WithLogger(slog.Default()),
		firecracker.WithNodeName(cfg.Node.Name),
		firecracker.WithEgress(egress.NewHost(EgressStateDir(cfg), slog.Default(),
			egress.WithGuestBridges(guestBridges(cfg)...), egress.WithOwnAddresses(OwnAddresses(cfg)),
			// A LISTED BROWSER SESSION'S TCP IS HELD TO ITS LIST BY THE NAME IT CARRIES (#1641).
			egress.WithInterceptor(browsergateway.NewNodeInterceptor(slog.Default())))),
	}
	if cfg.Node.Monitoring != nil {
		opts = append(opts, firecracker.WithJobAccounting())
	}

	// WHERE A RUNNER'S FORK REACHES THE NODE'S GUEST SERVICE, through its namespace's forwarder
	// (#939).
	if listen, ok := guestServiceOf(cfg); ok {
		opts = append(opts, firecracker.WithGuestService(listen))
	}

	// A SUSPENDED WORKSPACE'S GENERATIONS AND THE SCRATCH THEIR FILES PASS THROUGH (#514), under
	// the node's state directory, root's alone.
	if cfg.Node.StateDir != "" {
		opts = append(opts,
			firecracker.WithGenerations(firecracker.GenerationsDir(cfg.Node.StateDir)),
			firecracker.WithScratch(filepath.Join(cfg.Node.StateDir, "scratch")))
	}

	return opts
}

// guestServiceOf is where the node's guest service listens, node.cache.listen, which config
// already requires to be one literal address and port. One that does not read as that is
// said, and leaves the provider without it, which restores no runner's fork with a cache.
func guestServiceOf(cfg *config.Config) (netip.AddrPort, bool) {
	if cfg.Node == nil || cfg.Node.Cache == nil {
		return netip.AddrPort{}, false
	}

	listen, err := netip.ParseAddrPort(cfg.Node.Cache.Listen)
	if err != nil {
		slog.Default().Warn("node.cache.listen is not one address and port, so no runner with a cache is "+
			"restored from a golden on this node", "error", err)

		return netip.AddrPort{}, false
	}

	return listen, true
}

// guestBridges are the bridges this node's guests attach to, whose networks the host's
// guard may exempt from its storage drop.
func guestBridges(cfg *config.Config) []string {
	if cfg.Node == nil || cfg.Node.Firecracker == nil {
		return nil
	}

	var names []string

	for _, name := range []string{cfg.Node.Firecracker.Bridge, cfg.Node.Firecracker.UntrustedBridge} {
		if name != "" {
			names = append(names, name)
		}
	}

	return names
}

// guestMonitoring reports whether this node takes its guests' own reports
// (node.monitoring.guest), which its guest cache service then serves and its
// guests are told to send.
func guestMonitoring(cfg *config.Config) bool {
	return cfg.Node.Monitoring != nil && cfg.Node.Monitoring.Guest
}

// THE RUNNER FINDS WHERE A GUEST'S REPORT GOES BY ASSERTING ITS LEASE STORE, so
// a signature that drifted would compile and drop every report: the node client
// NewNodeRunner gives it is one.
var _ node.GuestRecorder = (*nodeclient.Client)(nil)

// requireJobAccounting refuses a Firecracker node whose node.monitoring the
// host cannot honour: a controller the host did not prove is never asked of
// the jailer, so its group would be recorded as unmeasured on every job. A
// provider built without node.monitoring, and every other backend, refuses
// nothing.
func requireJobAccounting(p provider.Provider) error {
	fc, ok := p.(*firecracker.Provider)
	if !ok {
		return nil
	}

	return fc.RequireJobAccounting()
}

// stoppableWait is how long a start asks again before it refuses a host for its cgroups, since a
// host that is still booting may answer in a moment; well inside the unit's TimeoutStartSec.
const stoppableWait = 20 * time.Second

// requireStoppable refuses a Firecracker node on a host where a microVM could not be stopped through its
// cgroup, or proved gone by it (#1212): every launch there is refused, and what one was charged would
// never be released. It asks what each launch asks, so a host that launches starts. Every other backend
// refuses nothing.
func requireStoppable(ctx context.Context, p provider.Provider) error {
	fc, ok := p.(*firecracker.Provider)
	if !ok {
		return nil
	}

	return provedWithin(ctx, stoppableWait, time.Second, fc.RequireStoppable)
}

// provedWithin asks prove until it answers or wait passes, and answers its last refusal with what puts
// it right.
func provedWithin(ctx context.Context, wait, every time.Duration, prove func() error) error {
	deadline := time.Now().Add(wait)

	for {
		err := prove()
		if err == nil {
			return nil
		}

		if !time.Now().Before(deadline) {
			return fmt.Errorf("%w; this node does not start until it can: run it on the host itself, not in a "+
				"container or a unit with private cgroups, on kernel 5.14 or newer with cgroup v2 mounted at "+
				"/sys/fs/cgroup, then see `billet check`", err)
		}

		again := time.NewTimer(every)

		select {
		case <-ctx.Done():
			again.Stop()

			return errors.Join(ctx.Err(), err)
		case <-again.C:
		}
	}
}

// requirePageReporting refuses a Firecracker node asked for free page reporting
// whose VMM would refuse the balloon's field (#753), so no launch is accepted that
// would fail at its configuration. Every other node refuses nothing.
func requirePageReporting(ctx context.Context, p provider.Provider) error {
	fc, ok := p.(*firecracker.Provider)
	if !ok {
		return nil
	}

	return fc.RequirePageReporting(ctx)
}

// usageCheckpointDir is where, under the node's state directory, a handover
// keeps what the sampler knew of each job it leaves running, for the next
// node process to continue measuring it from (#384).
const usageCheckpointDir = "usage"

// browserProfilesDir is where, under the node's state directory, a browser context's
// profile is spooled between its session's guest and the plane (#1023): a saved pack
// for the plane to read, and a pack a start restores.
const browserProfilesDir = "browser-profiles"

// browserImageStartsFile is where, under the node's state directory, when it last started each
// browser image is kept, for its starts' log lines alone.
const browserImageStartsFile = "browser-image-starts.json"

// The sampler reports through usage.Observer, which the usage package declares
// and internal/metrics satisfies without either importing the other.
var _ jobusage.Observer = (*metrics.UsageObserver)(nil)

// UsageMetrics is the node's job sampler as metrics: how long its ticks take,
// the intervals of jobs it did not see by why, and the disk reads it recorded
// as a lower bound (#495), told by the sampler as they happen. It has no gauge
// to read at a scrape, and without node.monitoring nothing reports to it.
func (n *Node) UsageMetrics() MetricsSource {
	return MetricsSource{
		name: "usage",
		attach: func(reg *metrics.Registry) error {
			causes := make([]string, 0, len(jobusage.GapCauses()))
			for _, c := range jobusage.GapCauses() {
				causes = append(causes, c.String())
			}
			o, err := reg.UsageObserver(causes)
			if err != nil {
				return err
			}
			n.sampled = o

			return nil
		},
	}
}

// nodeMonitorOptions starts the sampler node.monitoring asks for and returns
// the runner option that feeds it jobs, or none when monitoring is off. The
// sampler runs until ctx ends and reports how it keeps up to observer, nil
// reporting nowhere.
func nodeMonitorOptions(ctx context.Context, cfg *config.Config, p provider.Provider, observer jobusage.Observer,
) ([]node.Option, error) {
	m := cfg.Node.Monitoring
	if m == nil {
		return nil, nil
	}
	interval, err := m.IntervalDuration()
	if err != nil {
		return nil, err
	}

	// SAID AT STARTUP, so the log names what each job's cgroup accounts for;
	// requireJobAccounting has already refused a host that proved less.
	switch fc, ok := p.(*firecracker.Provider); {
	case ok:
		acct := fc.Accounting()
		slog.Info("measuring each job from the host", "interval", interval, "rapl", m.RAPL,
			"idle_package_watts", m.IdlePackageWatts, "memory", acct.Memory.String(),
			"io", acct.IO.String(), "reason", acct.Reason)
	case p.Kind() == config.ProviderTart && m.Meter != nil:
		slog.Info("measuring each job from the host", "interval", interval,
			"source", "each VM's own process accounting", "energy", "the wall, from the power meter",
			"meter", m.Meter.Shelly, "idle_watts", m.Meter.IdleWatts, "net", "each VM's own vmenet, from the host")
	case p.Kind() == config.ProviderTart:
		slog.Info("measuring each job from the host", "interval", interval,
			"source", "each VM's own process accounting", "net", "each VM's own vmenet, from the host")
	default:
		slog.Info("measuring each job from the host", "interval", interval, "rapl", m.RAPL,
			"idle_package_watts", m.IdlePackageWatts)
	}

	if m.Guest {
		slog.Info("asking each guest's agent for its own view of the job, through the guest cache " +
			"service; it is kept as the guest's and never acted on")
	}

	sampling := jobusage.Options{Interval: interval, RAPL: m.RAPL, IdleWatts: m.IdlePackageWatts,
		Observer: observer}
	if m.Meter != nil {
		plug := wallmeter.Shelly{URL: m.Meter.Shelly, Switch: m.Meter.Switch}
		sampling.Meter, sampling.IdleWatts = meterReader(ctx, plug.Watts, interval, slog.Default()),
			m.Meter.IdleWatts
	}
	if m.Perf {
		if sampling.Counters, err = counterSource(); err != nil {
			return nil, err
		}
	}
	monitor := jobusage.NewMonitor("/", sampling)
	go monitor.Run(ctx)

	opts := []node.Option{node.WithMonitor(monitor)}

	if m.Flows {
		watcher, err := startFlows(ctx, "/", interval)
		if err != nil {
			return nil, err
		}

		opts = append(opts, node.WithFlows(watcher, config.DHCPLeaseDir))
	}

	return opts, nil
}

// meterReadLimit bounds one read of the plug, so a plug that does not answer
// holds the sampler's one goroutine well short of the 2 s a job's start waits
// for it, at any interval. A plug on the LAN answers in tens of milliseconds.
const meterReadLimit = 500 * time.Millisecond

// meterReader is the sampler's read of the plug: bounded to half an interval
// and to meterReadLimit, since it runs on the sampler's one goroutine, and
// logged when it starts and stops failing rather than on every tick.
func meterReader(ctx context.Context, watts func(context.Context) (float64, error), interval time.Duration,
	log *slog.Logger,
) func() (float64, error) {
	failing := false

	return func() (float64, error) {
		readCtx, cancel := context.WithTimeout(ctx, min(interval/2, meterReadLimit))
		defer cancel()

		w, err := watts(readCtx)
		switch {
		case err != nil && !failing:
			log.Warn("could not read the power meter; the energy of every job running now is not measured",
				"error", err)
		case err == nil && failing:
			log.Info("reading the power meter again")
		}
		failing = err != nil

		return w, err
	}
}

// startFlows starts following guests' connections from the host's connection
// tracker, refusing a host (its /proc under root) that does not count and stamp
// them: asked for flows
// and unable to measure them, a node that started anyway would report every
// job's destinations as unmeasured with nobody told why.
func startFlows(ctx context.Context, root string, interval time.Duration) (*flows.Watcher, error) {
	// A SWITCH THAT IS OFF IS TURNED ON rather than refused, because the node
	// is root and the refusal had no other remedy: a reboot that applies the
	// host's sysctl.d before the connection tracker loads leaves both off.
	refuse := func(err error) error {
		return fmt.Errorf("node.monitoring.flows is set, but %w; set both with "+
			"`sysctl -w net.netfilter.nf_conntrack_acct=1 net.netfilter.nf_conntrack_timestamp=1` "+
			"(and persist them under /etc/sysctl.d, with nf_conntrack in /etc/modules-load.d so they "+
			"apply at boot), or remove flows", err)
	}

	on, err := flows.Enable(root)
	if len(on) > 0 {
		slog.Info("turned on the connection tracker's accounting that flows need", "switches", on)
	}

	if err != nil {
		return nil, refuse(err)
	}

	if err := flows.Ready(root); err != nil {
		return nil, refuse(err)
	}

	acct := flows.NewAccountant()
	tracker := flows.NewTracker(slog.Default())
	watcher := flows.NewWatcher(acct, tracker, config.DHCPLeaseTime, slog.Default())

	go tracker.Run(ctx, acct)
	go watcher.Run(ctx, interval)

	slog.Info("totalling each job's traffic by destination from the connection tracker",
		"leases", config.DHCPLeaseDir)

	return watcher, nil
}

// EgressMetrics is the node's egress host as metrics: each guest's network attach it
// refused for rules another process left on the interface (#1197), told by the host as
// it refuses. A node that is not Firecracker counts none.
func (n *Node) EgressMetrics() MetricsSource {
	return MetricsSource{
		name: "egress",
		attach: func(reg *metrics.Registry) error {
			o, err := reg.EgressObserver()
			if err != nil {
				return err
			}
			n.egressObserved = o

			return nil
		},
	}
}

// EgressStateDir is where cfg's node keeps each guest's policy for the next process, and
// the state directory its egress host names as the owner of its network namespace's
// tables; empty for a config with no node.
func EgressStateDir(cfg *config.Config) string {
	if cfg == nil || cfg.Node == nil {
		return ""
	}

	return filepath.Join(cfg.Node.StateDir, egressStateDir)
}

// OwnAddresses is cfg's node's own public addresses as its probe answers them
// (node.egress.own_address, #1437), kept under its state directory beside, never in, the
// egress directory, whose every file named like a guest is read as one's record; nil for a
// node that learns none.
func OwnAddresses(cfg *config.Config) *egress.OwnAddresses {
	if cfg == nil || cfg.Node == nil || cfg.Node.OwnAddressProbe() == "" {
		return nil
	}

	return egress.NewOwnAddresses(filepath.Join(cfg.Node.StateDir, ownAddressesFile), cfg.Node.OwnAddressProbe(),
		slog.Default())
}

// ownAddressesFile is where, under the node's state directory, its own addresses are kept.
const ownAddressesFile = "own-addresses.json"

// egressStateDir is where, under the node's state directory, each guest's policy is
// kept for the next node process.
const egressStateDir = "egress"

// nodeEgressOptions readies the host's network policy and returns the runner option
// that reads it, and what stops its resolvers. A provider with none (every backend
// but firecracker) has nothing to ready, and refuses a listed tier.
//
// A HOST THAT IS NOT READY STILL STARTS: this node may never be sent a list, so the
// refusal belongs to the launch that needs one, and it names why. Prepare has said so,
// and so does one that another node's ownership of this namespace's tables refused
// (#1197), which every sweep's recovery asks about again. observed, nil for none, hears
// each attach refused for rules another process left.
func nodeEgressOptions(ctx context.Context, cfg *config.Config, p provider.Provider,
	observed *metrics.EgressObserver,
) ([]node.Option, func()) {
	fc, ok := p.(*firecracker.Provider)
	if !ok || fc.EgressHost() == nil {
		return nil, func() {}
	}

	host := fc.EgressHost()

	if observed != nil {
		host.OnForeignRulesRefused(observed.ForeignRulesRefused)
	}

	host.Prepare(ctx)

	// THE GUEST BRIDGES' WAY OUT BEFORE ANY GUEST (GHSA-7m25), said and refusing nothing.
	fc.KeepBridgeExit(ctx)

	observe := cfg.Node.Monitoring != nil && cfg.Node.Monitoring.Flows

	return []node.Option{node.WithEgress(host, observe)}, host.Close
}

// runOwnAddressProbe starts p's egress host asking its node's own-address probe on a loop of its own
// (#1509), and answers what stops it and waits for it to have returned; a provider with no egress host,
// or a node that learns no address, starts nothing.
func runOwnAddressProbe(ctx context.Context, p provider.Provider) func() {
	return runOwnAddressProbeWith(ctx, p, (*egress.Host).RunOwnAddressProbe)
}

// runOwnAddressProbeWith is runOwnAddressProbe running run, which a test holds past its stop.
func runOwnAddressProbeWith(ctx context.Context, p provider.Provider, run func(*egress.Host, context.Context)) func() {
	fc, ok := p.(*firecracker.Provider)
	if !ok || fc.EgressHost() == nil {
		return func() {}
	}

	host := fc.EgressHost()
	if learns, _ := host.OwnAddress(); !learns {
		return func() {}
	}

	probeCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})

	go func() {
		defer close(done)

		run(host, probeCtx)
	}()

	return func() {
		stop()
		<-done
	}
}

// counterSource is the hardware counter reader node.monitoring.perf asks for.
//
// REFUSED HERE RATHER THAN IN CONFIG, on a platform that has no
// perf_event_open or a host whose group of events never counts, because a
// config is also validated on a machine that will not run it.
func counterSource() (jobusage.CounterSource, error) {
	counters, err := jobusage.HardwareCounters()
	if err != nil {
		return nil, fmt.Errorf("node.monitoring.perf is set, but this node cannot count: %w", err)
	}

	return provenCounters(counters)
}

// provenCounters is counters once they have proved they count on this host.
func provenCounters(counters jobusage.CounterSource) (jobusage.CounterSource, error) {
	if err := jobusage.ProveCounting(counters); err != nil {
		return nil, fmt.Errorf("node.monitoring.perf is set, but this node cannot count: %w", err)
	}
	slog.Info("counting each microVM's vCPU threads with the CPU's hardware counters",
		"events", "cycles, instructions, cache-references, cache-misses, branch-misses, "+
			"stalled-cycles-frontend")

	return counters, nil
}

// A node's interceptor is browsergateway's, which egress names by its shape alone.
var _ egress.Interceptor = (*browsergateway.NodeInterceptor)(nil)
