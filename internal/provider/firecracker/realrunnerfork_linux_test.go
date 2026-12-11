//go:build linux

package firecracker

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// RUNNERS' FORKS OF ONE GOLDEN, EACH IN A NETWORK NAMESPACE OF ITS OWN, REACHING THE NODE'S
// GUEST SERVICE THROUGH ITS OWN FORWARDER, THROUGH THE REAL JAILER (#939).
//
// A golden is captured from a guest at its hold, with its network recorded from the
// bridge's DHCP, and restored twice at once as runners' forks (Spec.Forked): each resumes
// holding the golden's MAC and address, which on one bridge would be the same guest twice.
// Each fork's command asks the node's guest service, at the endpoint its metadata names on
// the golden's gateway, with its own token: a stand-in for the service listens where
// node.cache.listen does, on the bridge's address, and records which fork asked with which
// token. That each fork's request arrives, with its own token, proves the namespace admits
// it once released and its forwarder carries it to the host's namespace. Each fork's restore
// is timed from request to released, the barrier inside it. Both are then destroyed, and no
// veth is left.
//
// It skips wherever requireRealHost does, and without BILLET_TEST_WORKSPACE_NETWORK, and
// runs in the sandbox requireRealHost gives it (#1254).
func TestRealFirecrackerForksRunnersIntoNamespacesOfTheirOwn(t *testing.T) {
	g, ok := realRunnerGolden(t)
	if !ok {
		return
	}

	p, env, service, snapshot, evidence, record, policy := g.p, g.env, g.service, g.snapshot, g.evidence, g.record,
		g.policy

	names := []string{provider.InstanceName(freshLease(t)), provider.InstanceName(freshLease(t))}
	tokens := []string{selftestToken(t), selftestToken(t)}

	t.Cleanup(func() {
		for _, name := range names {
			destroyWithin(t, p, name, "cleanup the fork")
		}
	})

	errs := make([]error, len(names))
	took := make([]time.Duration, len(names))
	endpoint := fmt.Sprintf("http://%s", service.addr)

	var wg sync.WaitGroup

	for i, name := range names {
		wg.Add(1)

		go func() {
			defer wg.Done()

			began := time.Now()
			_, errs[i] = p.Restore(t.Context(), runnerForkSpec(env, name, selftestServiceAsker(name), endpoint, tokens[i],
				policy), snapshot, evidence)
			took[i] = time.Since(began)
		}()
	}

	wg.Wait()

	assertRunnerForks(t, p, names, errs, took, service, tokens, record)
}

// realRunnerGolden is what a real runner's fork is restored from, in the sandbox
// requireRealHost gives the test: a provider with a workspace range and an egress host, a
// stand-in for the node's guest service on the bridge's own address, and a golden captured
// from a build at its hold, its network recorded on that bridge. Everything it makes goes at
// the test's end, the golden's disk last.
type realRunnerGoldenEnv struct {
	p        *Provider
	env      realHost
	service  *selftestGuestService
	snapshot string
	evidence provider.SnapshotEvidence
	record   compatibility
	policy   *egress.Policy
	// egressDir is where the egress host records each guest's attachment.
	egressDir string
}

func realRunnerGolden(t *testing.T) (realRunnerGoldenEnv, bool) {
	t.Helper()

	env, ok := realRunnerHost(t)
	if !ok {
		return realRunnerGoldenEnv{}, false
	}

	return realRunnerGoldenOn(t, env, false), true
}

// realGoldenDisk is the disk realRunnerGoldenAtADisk builds its golden at: larger than the test image's
// own, so a fork on it proves the build grew it.
const realGoldenDisk = 120 * config.GiB

// realRunnerGoldenAtADisk is realRunnerGolden with its golden's builder launched at realGoldenDisk (#1895):
// its root cloned at that capacity and its filesystem grown before the guest boots, which every fork
// runs on.
func realRunnerGoldenAtADisk(t *testing.T) (realRunnerGoldenEnv, bool) {
	t.Helper()

	env, ok := realRunnerHost(t)
	if !ok {
		return realRunnerGoldenEnv{}, false
	}

	return realRunnerGoldenBuilt(t, env, false, realGoldenDisk), true
}

// realRunnerGoldenServedElsewhere is realRunnerGolden with the node's guest service on another of
// the host's bridges than the one its golden is built behind (every golden is built trusted, and
// only trusted work is captured): a dummy device of the test's own stands for the untrusted bridge,
// where node.cache.listen is, so a fork reaches its cache on an address that is not its gateway.
func realRunnerGoldenServedElsewhere(t *testing.T) (realRunnerGoldenEnv, bool) {
	t.Helper()

	env, ok := realRunnerHost(t)
	if !ok {
		return realRunnerGoldenEnv{}, false
	}

	return realRunnerGoldenOn(t, env, true), true
}

// realRunnerHost is the sandbox a real runner's fork is made in, with the range its veths take
// their addresses from (BILLET_TEST_WORKSPACE_NETWORK).
func realRunnerHost(t *testing.T) (realHost, bool) {
	t.Helper()

	pool := os.Getenv("BILLET_TEST_WORKSPACE_NETWORK")
	if pool == "" {
		t.Skip("set BILLET_TEST_WORKSPACE_NETWORK to a range for the forks' veths to run this")
	}

	env, ok := requireRealHost(t)
	if !ok {
		return realHost{}, false
	}

	env.cfg.WorkspaceNetwork = pool

	return env, true
}

// realRunnerGoldenOn builds a golden, trusted, behind the sandbox's bridge in the sandbox env is,
// the node's guest service on that bridge, or on a dummy device the provider is told is its
// untrusted bridge where elsewhere says so.
func realRunnerGoldenOn(t *testing.T, env realHost, elsewhere bool) realRunnerGoldenEnv {
	t.Helper()

	return realRunnerGoldenBuilt(t, env, elsewhere, 0)
}

// realRunnerGoldenBuilt is realRunnerGoldenOn with its builder launched at disk, zero the image's own size.
func realRunnerGoldenBuilt(t *testing.T, env realHost, elsewhere bool, disk config.ByteSize) realRunnerGoldenEnv {
	t.Helper()

	cfg := env.cfg
	served := cfg.Bridge

	if elsewhere {
		other := dummyDevice(t, "bms", provider.InstanceName(env.lease), netip.MustParseAddr("198.18.78.1"))
		cfg.UntrustedBridge, served = other.device, other.device
	}

	egressDir := t.TempDir()
	host := egress.NewHost(egressDir, slog.Default())
	t.Cleanup(host.Close)
	host.Prepare(t.Context())

	if err := host.Ready(); err != nil {
		t.Fatalf("this host cannot apply a runner's list: %v", err)
	}

	p, err := New(selftestDeployment, cfg, env.disk, WithBootWait(20*time.Second), WithEgress(host))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// THE NODE'S GUEST SERVICE, as node.cache.listen is: on a bridge's own address.
	serving, err := p.bridgeAddress(served)
	if err != nil {
		t.Fatalf("the service's bridge's address: %v", err)
	}

	service := serveSelftestGuestService(t, serving.Addr())
	p.guestService = service.addr

	// AND THE GOLDEN BEHIND THE TRUSTED BRIDGE, the sandbox's own.
	bridge, err := p.bridgeAddress(cfg.Bridge)
	if err != nil {
		t.Fatalf("the golden's bridge's address: %v", err)
	}

	builder := provider.InstanceName(env.lease)
	snapshot := "selftest-rf-" + env.lease[:12]
	published := filepath.Join(p.snapshotsDir(), snapshot)

	// THE GOLDEN'S DISK GOES LAST (cleanups run in reverse).
	t.Cleanup(func() {
		if err := env.disk.removeGolden(context.WithoutCancel(t.Context()), goldenDiskPrefix+env.lease); err != nil {
			t.Errorf("remove the golden's system disk: %v", err)
		}
	})
	t.Cleanup(func() {
		ctx, cancel := teardownContext(t)
		defer cancel()

		if _, err := p.Destroy(ctx, builder); err != nil {
			t.Errorf("cleanup the builder: %v", err)
		}
	})
	t.Cleanup(func() {
		if err := os.RemoveAll(published); err != nil {
			t.Errorf("remove the published snapshot: %v", err)
		}
	})

	if _, err := p.Launch(t.Context(), provider.Spec{
		Name: builder, Image: env.image, VCPU: 2, Memory: 1 * config.GiB, Disk: disk,
		Trust: provider.TrustTrusted, Workload: provider.WorkloadGoldenBuild,
	}); err != nil {
		t.Fatalf("Launch the builder: %v", err)
	}

	evidence, err := p.Capture(t.Context(), builder, snapshot, "runner:selftest")
	if err != nil {
		t.Fatalf("Capture the golden: %v", err)
	}

	record := publishedRecord(t, published)
	if record.Network == nil {
		t.Fatal("the capture recorded no network, so no runner can be forked")
	}

	gateway, err := netip.ParsePrefix(record.Network.Gateway)
	if err != nil || gateway.Addr() != bridge.Addr() {
		t.Fatalf("the golden's gateway is %q (%v), want the bridge's %s", record.Network.Gateway, err, bridge.Addr())
	}

	policy, err := egress.Compile([]string{"example.com"})
	if err != nil {
		t.Fatal(err)
	}

	return realRunnerGoldenEnv{p: p, env: env, service: service, snapshot: snapshot, evidence: evidence,
		record: record, policy: policy, egressDir: egressDir}
}

// runnerForkSpec is a trusted runner's fork of the selftest golden, running command, with its
// own cache token at the guest service's endpoint.
func runnerForkSpec(env realHost, name, command, endpoint, token string, policy *egress.Policy) provider.Spec {
	return provider.Spec{
		Name: name, Image: env.image, VCPU: 2, Memory: 1 * config.GiB,
		Command: []string{"/bin/bash", "-c", command}, JITConfig: "selftest-placeholder",
		Trust: provider.TrustTrusted, Egress: policy, Workload: provider.WorkloadJob, Forked: true,
		CacheEndpoint: endpoint, CacheToken: token, BuildKitCacheMountLimit: 1 << 30,
	}
}

// assertRunnerForks holds the forks names restored to what a runner's fork must be: recorded
// a runner's with the service's port and the golden's network, released and proved, each
// reaching the service with its own token, and gone without a veth once destroyed.
func assertRunnerForks(t *testing.T, p *Provider, names []string, errs []error, took []time.Duration,
	service *selftestGuestService, tokens []string, record compatibility,
) {
	t.Helper()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("Restore of fork %d (%s): %v", i, names[i], err)
		}
	}

	t.Logf("MEASURED: restored 2 runners' forks into namespaces of their own concurrently, each from request to "+
		"released, its barrier inside: %s, %s", took[0].Round(time.Millisecond), took[1].Round(time.Millisecond))

	links := make([]workspacenet.Link, len(names))

	for i, name := range names {
		res, err := resourcesOf(p.jailFor(name))
		if err != nil || res.Workspace == nil {
			t.Fatalf("the record of %s: %+v, %v", name, res.Workspace, err)
		}

		if !res.Workspace.Runner || res.Workspace.Service != service.addr.Port() || res.Workspace.WorkspaceID != "" {
			t.Errorf("%s was recorded %+v, want a runner's fork with the service's port", name, res.Workspace)
		}

		if res.Workspace.Address != record.Network.Address || res.Workspace.MAC != record.Network.MAC {
			t.Errorf("%s holds %s (%s), want the golden's %s (%s)", name, res.Workspace.Address, res.Workspace.MAC,
				record.Network.Address, record.Network.MAC)
		}

		if !res.Released || !res.Unique.proved() {
			t.Errorf("%s is recorded released %t, proved %t", name, res.Released, res.Unique.proved())
		}

		if links[i], err = workspacenet.LinkFor(p.pool, mustTapIndex(t, res.Tap)); err != nil {
			t.Fatal(err)
		}
	}

	// EACH FORK ASKED THE NODE'S SERVICE THROUGH ITS OWN NAMESPACE, WITH ITS OWN TOKEN.
	deadline := time.Now().Add(3 * time.Minute)

	for i, name := range names {
		got, ok := service.await(t, name, deadline)
		if !ok {
			t.Fatalf("fork %s never reached the node's guest service through its forwarder", name)
		}

		if got != tokens[i] {
			t.Errorf("fork %s reached the service with another token", name)
		}
	}

	t.Logf("MEASURED: each fork reached the node's guest service through its forwarder, with its own token")

	// DESTROYED, NOTHING OF THEM IS LEFT: no veth.
	for i, name := range names {
		destroyWithin(t, p, name, "destroy the fork")

		if _, present, err := sysLinkAlias(links[i].Host); err != nil || present {
			t.Errorf("%s's veth %s is still on the host (%v)", name, links[i].Host, err)
		}
	}
}

// selftestGuestService is a stand-in for the node's guest service: it records, for each
// fork's path, the bearer token it was asked with.
type selftestGuestService struct {
	addr netip.AddrPort

	mu   sync.Mutex
	seen map[string]string
	// from is the address each fork's request came from.
	from map[string]netip.Addr
	// reports is each fork's report, the body it posted to /selftest/report/<name>.
	reports map[string]string
}

// serveSelftestGuestService listens on addr at a free port, in this test's namespace.
func serveSelftestGuestService(t *testing.T, addr netip.Addr) *selftestGuestService {
	t.Helper()

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp4", net.JoinHostPort(addr.String(), "0"))
	if err != nil {
		t.Fatalf("listen for the guest service on %s: %v", addr, err)
	}

	s := &selftestGuestService{addr: netip.MustParseAddrPort(ln.Addr().String()), seen: map[string]string{},
		from: map[string]netip.Addr{}, reports: map[string]string{}}

	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			name, ok := strings.CutPrefix(r.URL.Path, "/selftest/")
			token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")

			if !ok || !bearer {
				http.Error(w, "not a selftest request", http.StatusBadRequest)

				return
			}

			// A FORK'S REPORT, bounded: what it measured from inside its guest.
			if reported, isReport := strings.CutPrefix(name, "report/"); isReport && r.Method == http.MethodPost {
				body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
				if err != nil {
					http.Error(w, "unread report", http.StatusBadRequest)

					return
				}

				s.mu.Lock()
				s.reports[reported] = string(body)
				s.mu.Unlock()

				_, _ = fmt.Fprintln(w, "reported")

				return
			}

			// AN ADDRESS THAT DOES NOT READ IS RECORDED AS NONE, which no check of where it came from passes.
			var from netip.Addr
			if peer, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
				from = peer.Addr()
			}

			s.mu.Lock()
			s.seen[name] = token
			s.from[name] = from
			s.mu.Unlock()

			_, _ = fmt.Fprintln(w, "seen")
		})}

	go func() { _ = srv.Serve(ln) }() //nolint:errcheck // ends with ErrServerClosed at the cleanup

	t.Cleanup(func() { _ = srv.Close() })

	return s
}

// await waits until name has asked, or deadline, answering its token.
func (s *selftestGuestService) await(t *testing.T, name string, deadline time.Time) (string, bool) {
	t.Helper()

	for {
		s.mu.Lock()
		token, ok := s.seen[name]
		s.mu.Unlock()

		if ok {
			return token, true
		}

		if time.Now().After(deadline) {
			return "", false
		}

		select {
		case <-t.Context().Done():
			return "", false
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// selftestServiceAsker is a fork's command: it asks the node's guest service, at the endpoint
// and with the token its metadata gave the runner's environment, until answered, then waits
// to be destroyed.
func selftestServiceAsker(name string) string {
	return fmt.Sprintf(`for _ in $(seq 1 180); do
	if curl -fsS --max-time 5 -H "Authorization: Bearer $BILLET_CACHE_TOKEN" \
		"$BILLET_CACHE_ENDPOINT/selftest/%s" >/dev/null; then
		exec sleep 3600
	fi
	sleep 1
done
exit 1`, name)
}

// selftestToken is a fork's own cache token: 32 random bytes in hex, as a session's is.
func selftestToken(t *testing.T) string {
	t.Helper()

	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}

	return hex.EncodeToString(b)
}

// WHAT A RUNNER'S FORK'S VSOCK DEVICE GIVES A JOB THAT IS ROOT IN ITS GUEST (#1752).
//
// A fork carries the vsock device its golden's hold was asked over, where a cold untrusted
// guest has none. This forks a released runner whose command, as root (the runner image's
// passwordless sudo, which a job has), opens a vsock connection to the host's CID on billet's
// ports and others, to its local CID and to its own guest CID, and reports each outcome to
// the stand-in for the node's guest service. Meanwhile the host lists the fork's jail for any
// socket a guest-initiated connection could reach (`vsock.sock_<port>`). Every connection is
// expected refused, and no such socket to exist. What it measures is recorded in #1752.
func TestRealFirecrackerARunnersForkReachesNoHostOverVsock(t *testing.T) {
	g, ok := realRunnerGolden(t)
	if !ok {
		return
	}

	name := provider.InstanceName(freshLease(t))

	t.Cleanup(func() { destroyWithin(t, g.p, name, "cleanup the fork") })

	spec := runnerForkSpec(g.env, name, selftestVsockProber(name), fmt.Sprintf("http://%s", g.service.addr),
		selftestToken(t), g.policy)

	if _, err := g.p.Restore(t.Context(), spec, g.snapshot, g.evidence); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	// THE HOST'S SIDE: every vsock socket in the fork's jail once it is released, while the guest
	// probes, and once it reported; only the jail's own (vsock.sock) may ever be there, and no
	// vsock.sock_<port>, which a guest-initiated connection would reach.
	jailSockets := func() []string {
		t.Helper()

		var found []string

		err := filepath.WalkDir(g.p.jailFor(name).root(), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}

			if strings.HasPrefix(d.Name(), "vsock") {
				found = append(found, strings.TrimPrefix(path, g.p.jailFor(name).root()))
			}

			return nil
		})
		if err != nil {
			t.Fatalf("list the fork's jail: %v", err)
		}

		return found
	}

	released := jailSockets()

	var sockets []string

	deadline := time.Now().Add(3 * time.Minute)

	report, reported := "", false

	for time.Now().Before(deadline) && !reported {
		for _, s := range jailSockets() {
			if !slices.Contains(sockets, s) {
				sockets = append(sockets, s)
			}
		}

		g.service.mu.Lock()
		report, reported = g.service.reports[name]
		g.service.mu.Unlock()

		time.Sleep(500 * time.Millisecond)
	}

	if !reported {
		t.Fatal("the fork never reported what its vsock reached")
	}

	after := jailSockets()

	t.Logf("MEASURED: the fork's vsock, as root in its guest:\n%s", report)
	t.Logf("MEASURED: vsock sockets in the fork's jail once released %v, ever while it probed %v, after %v",
		released, sockets, after)

	// THE LISTING READS WHERE FIRECRACKER PUTS IT: the jail's own socket was seen, and nothing else.
	if !slices.Contains(released, "/"+guestVsockSocket) {
		t.Errorf("the fork's jail was listed without its own socket %s, so the listing proves nothing: %v",
			guestVsockSocket, released)
	}

	for _, s := range append(append(slices.Clone(released), sockets...), after...) {
		if filepath.Base(s) != guestVsockSocket[len("run/"):] {
			t.Errorf("the fork's jail holds a vsock socket other than its own: %s", s)
		}
	}

	lines := strings.Split(strings.TrimSpace(report), "\n")

	for _, want := range []string{"uid=0", "listen 5555 bound", "listen 1009 bound", "listen 1011 bound", "done"} {
		if !slices.Contains(lines, want) {
			t.Errorf("the probe's report lacks %q, so it measured less than a job can do:\n%s", want, report)
		}
	}

	// EVERY ATTEMPT IS THERE, AND EVERY ONE TO THE HOST WAS REFUSED BY FIRECRACKER'S HOST SIDE (a reset,
	// with nothing listening), never could-not-tell: a timeout or an unreachable says nothing of it.
	for _, port := range []int{52, 1008, 1009, 1010, 1011, 1024, 5152, 7718, 9999, 65535} {
		if want := fmt.Sprintf("2:%d ConnectionResetError errno=104", port); !slices.Contains(lines, want) {
			t.Errorf("the probe's report lacks %q:\n%s", want, report)
		}
	}

	for _, attempt := range []string{"1:5152 ", "1:1009 ", "3:5152 "} {
		if !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, attempt) }) {
			t.Errorf("the probe's report lacks its attempt %q:\n%s", strings.TrimSpace(attempt), report)
		}
	}

	for _, line := range lines {
		if strings.HasSuffix(line, " connected") {
			t.Errorf("a vsock connection from the fork reached something: %s", line)
		}
	}

	// AND THE NODE REACHES THE RELEASED FORK ON NO PORT BUT ITS HOLD'S, the probe's own listener's
	// among them.
	if conn, err := g.p.DialGuest(t.Context(), name, 5555); !errors.Is(err, provider.ErrNotWorkspace) {
		if conn != nil {
			_ = conn.Close()
		}

		t.Errorf("the node's dial of the released fork's port 5555 = %v, want it refused", err)
	}
}

// selftestVsockProber is a fork's command: as root, it opens a vsock connection to each of the
// host's (CID 2) ports, its local CID's (1) and its own guest CID's (3, which every VMM's guest
// has, private to that VMM, so no neighbour is addressable by a CID), a line per attempt
// ("<cid>:<port> connected" or the error's name and number), ends with "done", and posts them
// to the guest service as the runner, with the bearer its environment holds.
func selftestVsockProber(name string) string {
	const probe = `import os, socket
print("uid=%d" % os.getuid())
# ITS OWN LISTENERS, on a port of its choosing and on ports billet's guest services use: what
# a job can serve on its vsock, which the host's listing beside this run must show reaches
# nothing on the host.
held = []
for port in (5555, 1009, 1011):
    try:
        s = socket.socket(socket.AF_VSOCK, socket.SOCK_STREAM)
        s.bind((socket.VMADDR_CID_ANY, port))
        s.listen(1)
        held.append(s)
        print("listen %d bound" % port)
    except OSError as e:
        print("listen %d %s errno=%s" % (port, e.__class__.__name__, e.errno))
for cid, ports in ((2, (52, 1008, 1009, 1010, 1011, 1024, 5152, 7718, 9999, 65535)), (1, (5152, 1009)), (3, (5152,))):
    for port in ports:
        s = None
        try:
            s = socket.socket(socket.AF_VSOCK, socket.SOCK_STREAM)
            s.settimeout(3)
            s.connect((cid, port))
            print("%d:%d connected" % (cid, port))
        except OSError as e:
            print("%d:%d %s errno=%s" % (cid, port, e.__class__.__name__, e.errno))
        finally:
            if s is not None:
                s.close()
for s in held:
    s.close()
print("done")`

	// AS BASE64, so no quoting of the shell's or Go's changes a byte of the script.
	return fmt.Sprintf(`out=$(printf '%%s' %s | base64 -d | sudo -n python3 - 2>&1)
for _ in $(seq 1 60); do
	if printf '%%s\n' "$out" | curl -fsS --max-time 5 -X POST --data-binary @- \
		-H "Authorization: Bearer $BILLET_CACHE_TOKEN" "$BILLET_CACHE_ENDPOINT/selftest/report/%s" >/dev/null; then
		exec sleep 3600
	fi
	sleep 1
done
exit 1`, base64.StdEncoding.EncodeToString([]byte(probe)), name)
}

// A RUNNER'S FORK OF A GOLDEN BUILT AT A DISK RUNS ON THAT DISK (#1895), on the real jailer and Ceph: the
// golden's builder is launched at a disk larger than its image, so its root is cloned at that capacity
// and its filesystem grown before its guest boots; the capture snapshots that root, and a fork's clone of
// it carries the grown filesystem, which the fork reports from inside its guest. The test image is
// built at 80 GiB (build-guest-image.sh's SIZE_MB), so a golden left at the image's size would report
// about 65% of the disk and fail.
//
// It skips wherever requireRealHost does, and without BILLET_TEST_WORKSPACE_NETWORK, and runs in the
// sandbox requireRealHost gives it (#1254).
func TestRealFirecrackerARunnersForkOfAGoldenBuiltAtADiskRunsOnIt(t *testing.T) {
	const disk = realGoldenDisk

	g, ok := realRunnerGoldenAtADisk(t)
	if !ok {
		return
	}

	name := provider.InstanceName(freshLease(t))
	token := selftestToken(t)

	t.Cleanup(func() { destroyWithin(t, g.p, name, "cleanup the fork") })

	// THE FORK REPORTS ITS ROOT'S FILESYSTEM, as df sees it from inside its guest, then waits.
	report := fmt.Sprintf(`for _ in $(seq 1 180); do
	if df -B1 --output=size,avail / | tail -1 | curl -fsS --max-time 5 -X POST --data-binary @- \
		-H "Authorization: Bearer $BILLET_CACHE_TOKEN" "$BILLET_CACHE_ENDPOINT/selftest/report/%s" >/dev/null; then
		exec sleep 3600
	fi
	sleep 1
done
exit 1`, name)

	endpoint := fmt.Sprintf("http://%s", g.service.addr)

	if _, err := g.p.Restore(t.Context(), runnerForkSpec(g.env, name, report, endpoint, token, g.policy), g.snapshot,
		g.evidence); err != nil {
		t.Fatalf("Restore the fork: %v", err)
	}

	var said string

	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		g.service.mu.Lock()
		said = g.service.reports[name]
		g.service.mu.Unlock()

		if said != "" {
			break
		}

		time.Sleep(time.Second)
	}

	if said == "" {
		t.Fatal("the fork reported nothing of its root within three minutes")
	}

	fields := strings.Fields(said)
	if len(fields) != 2 {
		t.Fatalf("the fork reported %q, want its root's size and what is free", said)
	}

	size, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		t.Fatalf("the fork's root size %q: %v", fields[0], err)
	}

	// THE FILESYSTEM'S OWN OVERHEAD keeps it a little under the device; it is the disk's, not the image's.
	if size < int64(disk)*95/100 || size > int64(disk) {
		t.Fatalf("the fork's root filesystem is %d bytes, want the golden's disk %d, less ext4's overhead", size, int64(disk))
	}

	t.Logf("the fork's root filesystem: %s bytes, %s free, of a %s disk", fields[0], fields[1], disk)
}
