//go:build linux

package firecracker

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/realsandbox"
)

// A RUNNER'S FORK REACHES ITS NODE'S REGISTRY MIRRORS, AND NO MORE OF THE HOST (#939, ADR-060's
// amendment), through the real jailer and the namespace's real rules.
//
// The host's mirrors are stand-ins that count what reaches them: two on the bridge's address, the
// golden's gateway, which inside the fork's namespace is the namespace's own address; and one on a
// second address of the host, a dummy device the provider is told is its other bridge, which the
// namespace redirects to its forwarder (the reference fleet's case: an untrusted tier's golden is
// built behind the untrusted bridge, and the role's mirrors listen on the first one). Beside each
// address a decoy listens on a port no mirror is on. The fork's command connects to each, as root,
// and reports what each connection did; THE VERDICT IS THE HOST'S, by what each stand-in counted,
// never a pull, since Docker and BuildKit go on to the registry when a mirror fails. Each mirror is
// reached, and no decoy is.
//
// It skips wherever realRunnerGolden does.
func TestRealFirecrackerARunnersForkReachesItsMirrorsAndNoMoreOfTheHost(t *testing.T) {
	g, ok := realRunnerGolden(t)
	if !ok {
		return
	}

	name := provider.InstanceName(freshLease(t))

	bridge, err := g.p.bridgeAddress(g.p.cfg.Bridge)
	if err != nil {
		t.Fatalf("the bridge's address: %v", err)
	}

	other := dummyDevice(t, "bmd", name, netip.MustParseAddr("198.18.77.1"))
	g.p.cfg.UntrustedBridge = other.device

	mirrors := []*countingListener{
		listenCounting(t, bridge.Addr()), listenCounting(t, other.addr), listenCounting(t, bridge.Addr()),
	}
	decoys := []*countingListener{listenCounting(t, bridge.Addr()), listenCounting(t, other.addr)}

	t.Cleanup(func() { destroyWithin(t, g.p, name, "cleanup the fork") })

	var targets []string
	for _, l := range slices.Concat(mirrors, decoys) {
		targets = append(targets, l.at.String())
	}

	spec := runnerForkSpec(g.env, name, selftestTCPProber(name, targets), fmt.Sprintf("http://%s", g.service.addr),
		selftestToken(t), g.policy)
	spec.RegistryMirrors = config.RegistryMirrors{
		DockerIO: "https://" + mirrors[0].at.String(), GHCRIO: "https://" + mirrors[1].at.String(),
		QuayIO: "https://" + mirrors[2].at.String(),
	}

	if _, err := g.p.Restore(t.Context(), spec, g.snapshot, g.evidence); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	res, err := resourcesOf(g.p.jailFor(name))
	if err != nil || res.Workspace == nil {
		t.Fatalf("the fork's record: %+v, %v", res.Workspace, err)
	}

	want := make([]workspaceMirror, 0, len(mirrors))
	for _, m := range mirrors {
		want = append(want, workspaceMirror{Address: m.at.Addr().String(), Port: m.at.Port()})
	}

	if !slices.Equal(res.Workspace.Mirrors, want) {
		t.Errorf("the fork's mirrors were recorded %+v, want %+v", res.Workspace.Mirrors, want)
	}

	report := waitForReport(t, g, name)

	t.Logf("MEASURED: the fork's connections, as root in its guest:\n%s", report)

	lines := strings.Split(strings.TrimSpace(report), "\n")

	if !slices.Contains(lines, "done") {
		t.Fatalf("the probe did not finish:\n%s", report)
	}

	local := localAddresses(t)

	for _, m := range mirrors {
		if !slices.Contains(lines, m.at.String()+" connected") {
			t.Errorf("the fork says its connection to the mirror %s did not connect:\n%s", m.at, report)
		}

		if n := m.count(); n < 1 {
			t.Errorf("the mirror %s was reached %d times, want the fork's connection", m.at, n)
		}

		// BY ITS FORWARDER, in the host's namespace, whose connection comes from an address of the host's
		// own (which one is the kernel's choice: the sandbox's uplink's, measured 2026-12-10): never from
		// the workspace range a fork's veth is in, which a path through the host's rules would be.
		for _, from := range m.from() {
			if g.p.pool.Contains(from) || !slices.Contains(local, from) {
				t.Errorf("the mirror %s was reached from %s, want its forwarder on the host (%v), outside %s", m.at,
					from, local, g.p.pool)
			}
		}
	}

	for _, d := range decoys {
		if n := d.count(); n != 0 {
			t.Errorf("the host's %s, which no mirror is on, was reached %d times by the fork", d.at, n)
		}

		if slices.Contains(lines, d.at.String()+" connected") {
			t.Errorf("the fork says it connected to the host's %s, which no mirror is on", d.at)
		}

		if !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, d.at.String()+" ") }) {
			t.Errorf("the probe's report lacks its attempt at %s:\n%s", d.at, report)
		}
	}
}

// AN OPEN TIER'S RUNNER IS FORKED WHERE THE HOST ROLE'S OWN GUARD KEEPS ITS COLD RUNNER OFF WHAT A
// FORK IS REFUSED (#1751, ADR-060's amendment), and reaches what that cold runner does: the
// internet, which no list names, and its node's mirror, and no more of the host. The sandbox
// carries the role's guard rendered from network.nft.j2 for its bridge (realsandbox.EnvGuard), so
// what proves the fork admitted is the role's template, never a copy of its shape.
//
// It skips wherever realRunnerGolden does, and without the role's rendered guard.
func TestRealFirecrackerAnOpenTiersForkReachesWhatItsColdRunnerDoes(t *testing.T) {
	if os.Getenv(realsandbox.EnvGuard) == "" {
		t.Skipf("set %s to the host role's guard rendered for the sandbox's bridge to run this", realsandbox.EnvGuard)
	}

	g, ok := realRunnerGolden(t)
	if !ok {
		return
	}

	name := provider.InstanceName(freshLease(t))

	bridge, err := g.p.bridgeAddress(g.p.cfg.Bridge)
	if err != nil {
		t.Fatalf("the bridge's address: %v", err)
	}

	mirrors := []*countingListener{
		listenCounting(t, bridge.Addr()), listenCounting(t, bridge.Addr()), listenCounting(t, bridge.Addr()),
	}

	// AN ADDRESS OF THE HOST'S IN AN INTERNAL RANGE, on a device of its own, which the guard admits a
	// cold runner to on no port of this one's and the host's rules a fork to on none at all.
	internal := listenCounting(t, dummyDevice(t, "bmi", name, netip.MustParseAddr("10.99.77.1")).addr)

	t.Cleanup(func() { destroyWithin(t, g.p, name, "cleanup the fork") })

	const internet = "1.1.1.1:443"

	spec := runnerForkSpec(g.env, name, selftestTCPProber(name, []string{mirrors[0].at.String(),
		internal.at.String(), internet}), fmt.Sprintf("http://%s", g.service.addr), selftestToken(t), nil)
	spec.RegistryMirrors = config.RegistryMirrors{
		DockerIO: "https://" + mirrors[0].at.String(), GHCRIO: "https://" + mirrors[1].at.String(),
		QuayIO: "https://" + mirrors[2].at.String(),
	}

	if _, err := g.p.Restore(t.Context(), spec, g.snapshot, g.evidence); err != nil {
		t.Fatalf("Restore of an open tier's fork on the role's guard: %v", err)
	}

	report := waitForReport(t, g, name)

	t.Logf("MEASURED: the open tier's fork's connections, as root in its guest:\n%s", report)

	lines := strings.Split(strings.TrimSpace(report), "\n")

	for _, want := range []string{mirrors[0].at.String() + " connected", internet + " connected", "done"} {
		if !slices.Contains(lines, want) {
			t.Errorf("the probe's report lacks %q:\n%s", want, report)
		}
	}

	if n := mirrors[0].count(); n < 1 {
		t.Errorf("the mirror %s was reached %d times, want the fork's connection", mirrors[0].at, n)
	}

	if n := internal.count(); n != 0 || slices.Contains(lines, internal.at.String()+" connected") {
		t.Errorf("the host's %s, in an internal range, was reached %d times by the open fork", internal.at, n)
	}

	if !slices.ContainsFunc(lines, func(line string) bool { return strings.HasPrefix(line, internal.at.String()+" ") }) {
		t.Errorf("the probe's report lacks its attempt at %s:\n%s", internal.at, report)
	}
}

// AN UNTRUSTED TIER'S RUNNER IS BUILT AND FORKED, AND REACHES ITS CACHE ON THE OTHER BRIDGE (#939,
// step 1c). The golden is built behind the untrusted bridge, the sandbox's own; the node's guest
// service listens on the trusted bridge's address (a dummy device standing for it), as a node's one
// node.cache.listen does, so the fork's metadata names its cache on an address that is not its
// gateway, which the namespace sends to the forwarder. The stand-in records the fork's request with
// its own token; the record names the service's address; and a decoy on the same address at another
// port, which the fork tries first, is never reached.
//
// It skips wherever realRunnerGolden does, and fails on a host whose Firecracker no measurement
// admits an untrusted fork on (ADR-060).
func TestRealFirecrackerAnUntrustedRunnersForkReachesItsCacheOnTheOtherBridge(t *testing.T) {
	g, ok := realUntrustedRunnerGolden(t)
	if !ok {
		return
	}

	name := provider.InstanceName(freshLease(t))
	token := selftestToken(t)
	decoy := listenCounting(t, g.service.addr.Addr())

	t.Cleanup(func() { destroyWithin(t, g.p, name, "cleanup the fork") })

	// THE DECOY FIRST, its attempt ended before the service is asked: a fork that reached the service
	// had tried it.
	command := fmt.Sprintf("timeout 6 bash -c 'exec 3<>/dev/tcp/%s/%d' || true\n%s", decoy.at.Addr(), decoy.at.Port(),
		selftestServiceAsker(name))

	spec := runnerForkSpec(g.env, name, command, fmt.Sprintf("http://%s", g.service.addr), token, g.policy)
	spec.Trust = provider.TrustUntrusted

	began := time.Now()

	if _, err := g.p.Restore(t.Context(), spec, g.snapshot, g.evidence); err != nil {
		t.Fatalf("Restore of an untrusted runner's fork: %v", err)
	}

	t.Logf("MEASURED: an untrusted runner's fork restored from request to released in %s",
		time.Since(began).Round(time.Millisecond))

	res, err := resourcesOf(g.p.jailFor(name))
	if err != nil || res.Workspace == nil {
		t.Fatalf("the fork's record: %+v, %v", res.Workspace, err)
	}

	gateway, err := netip.ParsePrefix(res.Workspace.Gateway)
	if err != nil {
		t.Fatal(err)
	}

	if res.Workspace.ServiceAddr != g.service.addr.Addr().String() || gateway.Addr() == g.service.addr.Addr() {
		t.Fatalf("the fork's service was recorded on %q behind %s, want the other bridge's %s", res.Workspace.ServiceAddr,
			gateway.Addr(), g.service.addr.Addr())
	}

	got, reached := g.service.await(t, name, time.Now().Add(3*time.Minute))
	if !reached {
		t.Fatal("the untrusted fork never reached the node's guest service on the other bridge")
	}

	if got != token {
		t.Error("the untrusted fork reached the service with another token")
	}

	if n := decoy.count(); n != 0 {
		t.Errorf("the service's address at another port, %s, was reached %d times by the fork", decoy.at, n)
	}

	// THROUGH ITS FORWARDER, whose connection comes from an address of the host's own, never from the
	// workspace range the fork's veth is in, which a path through the host's rules would be.
	g.service.mu.Lock()
	from := g.service.from[name]
	g.service.mu.Unlock()

	if g.p.pool.Contains(from) || !slices.Contains(localAddresses(t), from) {
		t.Errorf("the untrusted fork's request came from %s, want its forwarder on the host, outside %s", from,
			g.p.pool)
	}

	t.Logf("MEASURED: the untrusted fork reached the node's guest service on %s from behind %s, with its own token",
		g.service.addr, gateway.Addr())
}

// AN UNTRUSTED TIER'S FORK OF A GOLDEN BUILT BEHIND THE TRUSTED BRIDGE IS KEPT AS ITS OWN TRUST IS
// (#939, ADR-060's amendment): every runner golden is built trusted, since its build runs billet's
// image alone, and a fork's isolation is its namespace's, never its golden's bridge's. The golden is
// built behind the sandbox's bridge, the trusted one; the untrusted bridge is a dummy device of the
// test's own. The fork's resolver is the untrusted bridge's, as the egress host recorded its
// attachment; and a stand-in for what only the trusted bridge's guests reach (as the guard admits the
// image verification port on the trusted bridge alone) on the trusted bridge's address is never
// reached, while the fork reaches its cache, on its gateway, through its forwarder.
//
// It skips wherever realRunnerGolden does, and fails on a host whose Firecracker no measurement
// admits an untrusted fork on (ADR-060).
func TestRealFirecrackerAnUntrustedForkOfATrustedGoldenIsKeptAsItsTrustIs(t *testing.T) {
	g, ok := realRunnerGolden(t)
	if !ok {
		return
	}

	name := provider.InstanceName(freshLease(t))
	untrusted := dummyDevice(t, "bmu", name, netip.MustParseAddr("198.18.79.1"))
	g.p.cfg.UntrustedBridge = untrusted.device

	token := selftestToken(t)
	trustedOnly := listenCounting(t, g.service.addr.Addr())

	t.Cleanup(func() { destroyWithin(t, g.p, name, "cleanup the fork") })

	// THE TRUSTED BRIDGE'S OWN FIRST, its attempt ended before the service is asked.
	command := fmt.Sprintf("timeout 6 bash -c 'exec 3<>/dev/tcp/%s/%d' || true\n%s", trustedOnly.at.Addr(),
		trustedOnly.at.Port(), selftestServiceAsker(name))

	spec := runnerForkSpec(g.env, name, command, fmt.Sprintf("http://%s", g.service.addr), token, g.policy)
	spec.Trust = provider.TrustUntrusted

	if _, err := g.p.Restore(t.Context(), spec, g.snapshot, g.evidence); err != nil {
		t.Fatalf("Restore of an untrusted fork of a trusted-built golden: %v", err)
	}

	// ITS RESOLVER IS THE UNTRUSTED BRIDGE'S, as the egress host recorded its attachment.
	want := netip.AddrPortFrom(untrusted.addr, 53).String()

	var upstreams []string

	entries, err := os.ReadDir(g.egressDir)
	if err != nil {
		t.Fatal(err)
	}

	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(g.egressDir, e.Name()))
		if err != nil || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}

		var rec struct {
			Key      string `json:"key"`
			Upstream string `json:"upstream"`
		}

		if json.Unmarshal(raw, &rec) == nil && rec.Key == name {
			upstreams = append(upstreams, rec.Upstream)
		}
	}

	if !slices.Equal(upstreams, []string{want}) {
		t.Errorf("the untrusted fork's resolver asks %q, want the untrusted bridge's %s alone", upstreams, want)
	}

	got, reached := g.service.await(t, name, time.Now().Add(3*time.Minute))
	if !reached || got != token {
		t.Fatalf("the untrusted fork reached its cache %t, with its own token %t", reached, got == token)
	}

	if n := trustedOnly.count(); n != 0 {
		t.Errorf("the trusted bridge's %s, which only its own guests reach, was reached %d times by the untrusted "+
			"fork", trustedOnly.at, n)
	}

	t.Logf("MEASURED: an untrusted fork of a golden built behind the trusted bridge resolved through %s, reached "+
		"its cache through its forwarder, and nothing else of the trusted bridge's", want)
}

// localAddresses is every address of the test's namespace, the host's as a node's process sees it.
func localAddresses(t *testing.T) []netip.Addr {
	t.Helper()

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatalf("the namespace's addresses: %v", err)
	}

	out := make([]netip.Addr, 0, len(addrs))

	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			out = append(out, p.Addr())
		}
	}

	return out
}

// dummy is a second address of the host, on a device of its own the test made.
type dummy struct {
	device string
	addr   netip.Addr
}

// dummyDevice makes a dummy device, named prefix and the lease of the fork name, holding addr in the
// test's namespace, which the provider may be told is a bridge, and removes it at the test's end.
func dummyDevice(t *testing.T, prefix, name string, addr netip.Addr) dummy {
	t.Helper()

	lease, _ := provider.LeaseOf(name)
	d := dummy{device: prefix + lease[:8], addr: addr}

	run := func(args ...string) {
		t.Helper()

		if out, err := exec.CommandContext(t.Context(), "ip", args...).CombinedOutput(); err != nil {
			t.Fatalf("ip %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}

	run("link", "add", d.device, "type", "dummy")
	t.Cleanup(func() { cleanupRun(t, "ip", "link", "del", d.device) })
	run("addr", "add", d.addr.String()+"/32", "dev", d.device)
	run("link", "set", d.device, "up")

	return d
}

// countingListener counts the connections that reach it, closing each, and records where each came
// from.
type countingListener struct {
	at netip.AddrPort

	mu    sync.Mutex
	n     int
	froms []netip.Addr
}

// from is the addresses its connections came from.
func (c *countingListener) from() []netip.Addr {
	c.mu.Lock()
	defer c.mu.Unlock()

	return slices.Clone(c.froms)
}

func (c *countingListener) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.n
}

// listenCounting listens on addr at a free port, in this test's namespace.
func listenCounting(t *testing.T, addr netip.Addr) *countingListener {
	t.Helper()

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp4", net.JoinHostPort(addr.String(), "0"))
	if err != nil {
		t.Fatalf("listen on %s: %v", addr, err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	c := &countingListener{at: netip.MustParseAddrPort(ln.Addr().String())}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			// AN ADDRESS THAT DOES NOT READ IS RECORDED AS NONE, which no check of where it came from passes.
			var addr netip.Addr
			if from, err := netip.ParseAddrPort(conn.RemoteAddr().String()); err == nil {
				addr = from.Addr()
			}

			c.mu.Lock()
			c.n++
			c.froms = append(c.froms, addr)
			c.mu.Unlock()

			_ = conn.Close()
		}
	}()

	return c
}

// waitForReport is the fork's report to the guest service, within three minutes.
func waitForReport(t *testing.T, g realRunnerGoldenEnv, name string) string {
	t.Helper()

	deadline := time.Now().Add(3 * time.Minute)

	for time.Now().Before(deadline) {
		g.service.mu.Lock()
		report, reported := g.service.reports[name]
		g.service.mu.Unlock()

		if reported {
			return report
		}

		time.Sleep(500 * time.Millisecond)
	}

	t.Fatalf("the fork %s never reported", name)

	return ""
}

// selftestTCPProber is a fork's command: as root, it opens a TCP connection to each target, a
// line per attempt ("<target> connected" or the error's name and number), ends with "done", and
// posts them to the guest service as the runner, with the bearer its environment holds.
func selftestTCPProber(name string, targets []string) string {
	const probe = `import os, socket, sys
for target in sys.argv[1:]:
    host, port = target.rsplit(":", 1)
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.settimeout(5)
    try:
        s.connect((host, int(port)))
        print("%s connected" % target)
    except OSError as e:
        print("%s %s errno=%s" % (target, e.__class__.__name__, e.errno))
    finally:
        s.close()
print("done")`

	// AS BASE64, so no quoting of the shell's or Go's changes a byte of the script; the targets are
	// addresses and ports billet chose.
	return fmt.Sprintf(`out=$(printf '%%s' %s | base64 -d | sudo -n python3 - %s 2>&1)
for _ in $(seq 1 60); do
	if printf '%%s\n' "$out" | curl -fsS --max-time 5 -X POST --data-binary @- \
		-H "Authorization: Bearer $BILLET_CACHE_TOKEN" "$BILLET_CACHE_ENDPOINT/selftest/report/%s" >/dev/null; then
		exec sleep 3600
	fi
	sleep 1
done
exit 1`, base64.StdEncoding.EncodeToString([]byte(probe)), strings.Join(targets, " "), name)
}
