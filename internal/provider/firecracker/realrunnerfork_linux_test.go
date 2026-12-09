//go:build linux

package firecracker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspacenet"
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
	pool := os.Getenv("BILLET_TEST_WORKSPACE_NETWORK")
	if pool == "" {
		t.Skip("set BILLET_TEST_WORKSPACE_NETWORK to a range for the forks' veths to run this")
	}

	env, ok := requireRealHost(t)
	if !ok {
		return
	}

	cfg := env.cfg
	cfg.WorkspaceNetwork = pool

	host := egress.NewHost(t.TempDir(), slog.Default())
	t.Cleanup(host.Close)
	host.Prepare(t.Context())

	if err := host.Ready(); err != nil {
		t.Fatalf("this host cannot apply a runner's list: %v", err)
	}

	p, err := New(selftestDeployment, cfg, env.disk, WithBootWait(20*time.Second), WithEgress(host))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// THE NODE'S GUEST SERVICE, as node.cache.listen is: on the bridge's own address.
	bridge, err := p.bridgeAddress(cfg.Bridge)
	if err != nil {
		t.Fatalf("the bridge's address: %v", err)
	}

	service := serveSelftestGuestService(t, bridge.Addr())
	p.guestService = service.addr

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
		Name: builder, Image: env.image, VCPU: 2, Memory: 1 * config.GiB,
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
			_, errs[i] = p.Restore(t.Context(), provider.Spec{
				Name: name, Image: env.image, VCPU: 2, Memory: 1 * config.GiB,
				Command: []string{"/bin/bash", "-c", selftestServiceAsker(name)}, JITConfig: "selftest-placeholder",
				Trust: provider.TrustTrusted, Egress: policy, Workload: provider.WorkloadJob, Forked: true,
				CacheEndpoint: endpoint, CacheToken: tokens[i], BuildKitCacheMountLimit: 1 << 30,
			}, snapshot, evidence)
			took[i] = time.Since(began)
		}()
	}

	wg.Wait()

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
}

// serveSelftestGuestService listens on addr at a free port, in this test's namespace.
func serveSelftestGuestService(t *testing.T, addr netip.Addr) *selftestGuestService {
	t.Helper()

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp4", net.JoinHostPort(addr.String(), "0"))
	if err != nil {
		t.Fatalf("listen for the guest service on %s: %v", addr, err)
	}

	s := &selftestGuestService{addr: netip.MustParseAddrPort(ln.Addr().String()), seen: map[string]string{}}

	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			name, ok := strings.CutPrefix(r.URL.Path, "/selftest/")
			token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")

			if !ok || !bearer {
				http.Error(w, "not a selftest request", http.StatusBadRequest)

				return
			}

			s.mu.Lock()
			s.seen[name] = token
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
