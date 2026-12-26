package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/guesthold"
	"github.com/billet-dev/billet/internal/provider"
)

// echoService is the node's guest service as a forwarder reaches it: a listener in the
// test's own namespace that sends back whatever it is sent.
func echoService(t *testing.T) netip.AddrPort {
	t.Helper()

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			go func() {
				defer c.Close()

				if _, err := io.Copy(c, c); err != nil {
					return
				}
			}()
		}
	}()

	return netip.MustParseAddrPort(ln.Addr().String())
}

// publishRunnerGolden publishes a runner's golden (provider.RunnerScopePrefix) whose capture
// recorded its network, and answers its evidence.
func publishRunnerGolden(t *testing.T, h *harness) provider.SnapshotEvidence {
	t.Helper()

	dir := publish(t, h, "gold-1", 0o444)

	return writeCompatibility(t, h, dir, func(c *compatibility) {
		c.Network, c.Scope = theGoldenNetwork(), provider.RunnerScopePrefix+"selftest"
	})
}

// aRunnerForkSpec is a runner's fork that should be restored: a trusted job with a list, a
// cache endpoint on the golden's gateway at the guest service's port, and one cache.
func aRunnerForkSpec(t *testing.T, service netip.AddrPort) provider.Spec {
	t.Helper()

	spec := aRestoreSpec()
	spec.Forked = true
	spec.Egress = aList(t)
	spec.CacheEndpoint = fmt.Sprintf("http://172.31.0.1:%d", service.Port())
	spec.CacheToken = strings.Repeat("b", 64)
	spec.BuildKitCacheMountLimit = 4 << 30
	spec.Volumes = []provider.VolumeMount{{Device: "/dev/rbd9", Path: "/var/lib/docker"}}

	return spec
}

// loopbackMirrors is the node's three registry mirrors on the harness's bridge address, at
// the ports given.
func loopbackMirrors(docker, ghcr, quay uint16) config.RegistryMirrors {
	return config.RegistryMirrors{DockerIO: fmt.Sprintf("https://127.0.0.1:%d", docker),
		GHCRIO: fmt.Sprintf("https://127.0.0.1:%d", ghcr), QuayIO: fmt.Sprintf("https://127.0.0.1:%d", quay)}
}

// A RUNNER'S FORK IS A WORKSPACE'S NAMESPACE WITHOUT A WORKSPACE (#939): its network is
// recorded with the guest service's port and no workspace's identity, the forwarder listens
// on the golden's gateway at that port on its tap and carries a connection to the node's
// service, its cache is attached before its release, and it is released.
func TestARunnersForkRunsInANamespaceWithItsForwarder(t *testing.T) {
	t.Parallel()

	h, w, ns := workspaceHarness(t)
	want := publishRunnerGolden(t, h)
	service := echoService(t)
	h.p.guestService = service

	// WHAT THE VMM WAS ASKED BY THE TIME THE FORK PROVED ITSELF, AND BY ITS RELEASE.
	var (
		mu                    sync.Mutex
		vmm                   *fakeVMM
		patchedProof          bool
		patchedRelease        bool
		proofSeen, releaseSaw bool
	)

	patched := func() bool {
		mu.Lock()
		defer mu.Unlock()

		if vmm == nil {
			return false
		}

		vmm.mu.Lock()
		defer vmm.mu.Unlock()

		for _, call := range vmm.puts {
			if call.method == http.MethodPatch && call.path == "/drives/cache0" {
				return true
			}
		}

		return false
	}

	h.hold.mu.Lock()
	h.hold.whileProving = func(string) {
		was := patched()

		mu.Lock()
		patchedProof, proofSeen = was, true
		mu.Unlock()
	}
	h.hold.beforeRelease = func(string) {
		was := patched()

		mu.Lock()
		patchedRelease, releaseSaw = was, true
		mu.Unlock()
	}
	h.hold.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(id string) {
		served := h.serveVMM(t, id)

		mu.Lock()
		vmm = served
		mu.Unlock()
	}
	h.mu.Unlock()

	if _, err := h.p.Restore(t.Context(), aRunnerForkSpec(t, service), "gold-1", want); err != nil {
		t.Fatalf("Restore of a runner's fork: %v", err)
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatal(err)
	}

	if res.Workspace == nil || res.Workspace.Service != service.Port() || res.Workspace.WorkspaceID != "" ||
		res.Workspace.Repository != "" || res.Workspace.Home || len(res.Workspace.PreviewPorts) != 0 {
		t.Fatalf("the fork's network was recorded as %+v", res.Workspace)
	}

	if !res.Released || !res.Unique.proved() {
		t.Errorf("the fork is recorded released %v and proved %v, want both", res.Released, res.Unique.proved())
	}

	// AFTER ITS PROOF, BEFORE ITS RELEASE: no device a fork's golden identity could see.
	mu.Lock()
	early, attached, sawProof, sawRelease := patchedProof, patchedRelease, proofSeen, releaseSaw
	mu.Unlock()

	if !sawProof || !sawRelease {
		t.Fatalf("the guest was seen proving %v and released %v, want both", sawProof, sawRelease)
	}

	if early {
		t.Error("the fork's cache was attached before it proved itself unique")
	}

	if !attached {
		t.Error("the fork's cache was not attached by the time its release was written")
	}

	ns.mu.Lock()
	services := slices.Clone(ns.services)
	ns.mu.Unlock()

	if len(services) != 1 || services[0].device != res.Tap || services[0].port != service.Port() ||
		services[0].gateway != netip.MustParseAddr("172.31.0.1") {
		t.Fatalf("the forwarder listens on %+v, want one on %s at 172.31.0.1:%d", services, res.Tap, service.Port())
	}

	// THE FORWARDER CARRIES A CONNECTION TO THE NODE'S SERVICE, each way.
	c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(t.Context(), "tcp4", services[0].ln.Addr().String())
	if err != nil {
		t.Fatalf("reach the forwarder: %v", err)
	}
	defer c.Close()

	if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.WriteString(c, "ping"); err != nil {
		t.Fatal(err)
	}

	got := make([]byte, 4)
	if _, err := io.ReadFull(c, got); err != nil || string(got) != "ping" {
		t.Fatalf("the forwarder answered %q, %v, want the service's echo", got, err)
	}

	// THE NAMESPACE'S RULES ADMIT THE SERVICE'S PORT ONLY ONCE RELEASED: held first, open last.
	w.mu.Lock()
	scripts := slices.Clone(w.insideScripts)
	w.mu.Unlock()

	admit := fmt.Sprintf("tcp dport %d ct state new accept", service.Port())
	if len(scripts) < 2 || strings.Contains(scripts[0], admit) || !strings.Contains(scripts[len(scripts)-1], admit) {
		t.Errorf("the namespace's rules were applied %d times, admitting the service first %v and last %v",
			len(scripts), len(scripts) > 0 && strings.Contains(scripts[0], admit),
			len(scripts) > 0 && strings.Contains(scripts[len(scripts)-1], admit))
	}

	// THE CACHE'S DEVICE IS IN SLOT 0 ONLY ONCE THE GOLDEN WAS LOADED: no node of it before
	// the jailer, which the restore's placeholder stood in for, and one of it after.
	h.mu.Lock()
	jailed := slices.IndexFunc(h.runs, func(r recordedRun) bool { return r.bin == h.p.cfg.JailerPath })
	nodes := slices.Clone(h.nodes)
	h.mu.Unlock()

	if jailed < 0 {
		t.Fatal("no jailer ran")
	}

	var before, after []string

	for _, n := range nodes {
		if n.device != "/dev/rbd9" {
			continue
		}

		if n.after <= jailed {
			before = append(before, n.path)
		} else if strings.HasPrefix(filepath.Base(n.path), ".cache0-") {
			after = append(after, n.path)
		}
	}

	if len(before) != 0 || len(after) != 1 {
		t.Errorf("the cache's device was placed at %q before the load and %q after it, want slot 0 once, after",
			before, after)
	}

	// LETTING THE NAMESPACE GO CLOSES ITS FORWARDER, and the connections it carries.
	h.p.workspaces.drop(theInstance)

	if _, err := io.ReadFull(c, got); err == nil {
		t.Error("a connection the forwarder carried outlived its namespace's hold")
	}

	if _, err := services[0].ln.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("the forwarder's listener outlived its namespace's hold: %v", err)
	}
}

// A RUNNER'S FORK THIS NODE CANNOT RUN IS REFUSED BEFORE ANYTHING IS CLAIMED, as one never
// released: its job may start cold.
func TestARunnersForkThisNodeCannotRunIsRefusedNeverReleased(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(*testing.T, *harness, *provider.Spec)
		says   string
	}{
		"unclassified work": {func(_ *testing.T, _ *harness, s *provider.Spec) { s.Trust = provider.TrustUnknown },
			"only trusted work"},
		"an open tier on a guard not proved": {func(_ *testing.T, _ *harness, s *provider.Spec) { s.Egress = nil },
			"host's guard is not proved"},
		"no range": {func(_ *testing.T, h *harness, _ *provider.Spec) { h.p.pool = netip.Prefix{} },
			"has no node.firecracker.workspace_network to give its veth an address in"},
		"no guest service": {func(_ *testing.T, h *harness, _ *provider.Spec) { h.p.guestService = netip.AddrPort{} },
			"where the node's guest service listens"},
		"a cache on another host": {func(_ *testing.T, h *harness, s *provider.Spec) {
			s.CacheEndpoint = fmt.Sprintf("http://172.20.0.1:%d", h.p.guestService.Port())
		}, "nor another of this host's bridges"},
		"a cache on the golden's link": {func(_ *testing.T, h *harness, s *provider.Spec) {
			h.p.bridgeAddress = func(string) (netip.Prefix, error) { return netip.MustParsePrefix("172.31.0.9/24"), nil }
			s.CacheEndpoint = fmt.Sprintf("http://172.31.0.9:%d", h.p.guestService.Port())
		}, "nor another of this host's bridges"},
		"a cache on a mapped address": {func(_ *testing.T, h *harness, s *provider.Spec) {
			s.CacheEndpoint = fmt.Sprintf("http://[::ffff:127.0.0.1]:%d", h.p.guestService.Port())
		}, "nor another of this host's bridges"},
		"a cache on a bridge the service is not on": {func(_ *testing.T, h *harness, s *provider.Spec) {
			h.p.cfg.UntrustedBridge = "br1"
			h.p.bridgeAddress = func(name string) (netip.Prefix, error) {
				return map[string]netip.Prefix{"br0": netip.MustParsePrefix("127.0.0.1/8"),
					"br1": netip.MustParsePrefix("127.0.0.2/8")}[name], nil
			}
			s.CacheEndpoint = fmt.Sprintf("http://127.0.0.2:%d", h.p.guestService.Port())
		}, "nor another of this host's bridges"},
		"a cache on bridges that cannot be read": {func(_ *testing.T, h *harness, s *provider.Spec) {
			h.p.bridgeAddress = func(string) (netip.Prefix, error) { return netip.Prefix{}, errors.New("gone") }
			s.CacheEndpoint = fmt.Sprintf("http://127.0.0.1:%d", h.p.guestService.Port())
		}, "is not its golden's gateway"},
		"a cache on another port": {func(_ *testing.T, h *harness, s *provider.Spec) {
			s.CacheEndpoint = fmt.Sprintf("http://172.31.0.1:%d", h.p.guestService.Port()+1)
		}, "the node's guest service listens on"},
		"an open tier with no egress host": {func(_ *testing.T, h *harness, s *provider.Spec) {
			h.p.egress, s.Egress = nil, nil
		}, "no egress host to watch a runner's fork by"},
		"a mirror over http": {func(_ *testing.T, _ *harness, s *provider.Spec) {
			s.RegistryMirrors = config.RegistryMirrors{DockerIO: "http://127.0.0.1:7740",
				GHCRIO: "https://127.0.0.1:7741", QuayIO: "https://127.0.0.1:7742"}
		}, "unusable registry mirrors"},
		"mirrors by name": {func(_ *testing.T, _ *harness, s *provider.Spec) {
			s.RegistryMirrors = config.RegistryMirrors{DockerIO: "https://mirror.example",
				GHCRIO: "https://mirror.example:5001", QuayIO: "https://mirror.example:5002"}
		}, "is not on an address of this host's bridges"},
		"a mirror on another host": {func(_ *testing.T, _ *harness, s *provider.Spec) {
			s.RegistryMirrors = config.RegistryMirrors{DockerIO: "https://127.0.0.1:7740",
				GHCRIO: "https://192.0.2.9:7741", QuayIO: "https://127.0.0.1:7742"}
		}, "is not on an address of this host's bridges"},
		"a bridge whose address does not read": {func(_ *testing.T, h *harness, s *provider.Spec) {
			h.p.bridgeAddress = func(string) (netip.Prefix, error) { return netip.Prefix{}, errors.New("no such device") }
			s.RegistryMirrors = loopbackMirrors(7740, 7741, 7742)
		}, "could not be read"},
		"a mirror on the service's port": {func(_ *testing.T, h *harness, s *provider.Spec) {
			s.RegistryMirrors = loopbackMirrors(7740, h.p.guestService.Port(), 7742)
		}, "a port its gateway already serves"},
		"a mirror on the resolver's port": {func(_ *testing.T, _ *harness, s *provider.Spec) {
			s.RegistryMirrors = loopbackMirrors(53, 7741, 7742)
		}, "a port its gateway already serves"},
		"two mirrors on one port": {func(_ *testing.T, h *harness, s *provider.Spec) {
			h.p.cfg.UntrustedBridge = "br1"
			h.p.bridgeAddress = func(name string) (netip.Prefix, error) {
				return map[string]netip.Prefix{"br0": netip.MustParsePrefix("127.0.0.1/8"),
					"br1": netip.MustParsePrefix("127.0.0.2/8")}[name], nil
			}
			s.RegistryMirrors = config.RegistryMirrors{DockerIO: "https://127.0.0.1:7740",
				GHCRIO: "https://127.0.0.2:7740", QuayIO: "https://127.0.0.1:7742"}
		}, "a port its gateway already serves"},
		"a mirror on the golden's link": {func(_ *testing.T, h *harness, s *provider.Spec) {
			h.p.bridgeAddress = func(string) (netip.Prefix, error) { return netip.MustParsePrefix("172.31.0.9/24"), nil }
			s.RegistryMirrors = config.RegistryMirrors{DockerIO: "https://172.31.0.9:7740",
				GHCRIO: "https://172.31.0.9:7741", QuayIO: "https://172.31.0.9:7742"}
		}, "is on its golden's link"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _, ns := workspaceHarness(t)
			want := publishRunnerGolden(t, h)
			h.p.guestService = echoService(t)

			spec := aRunnerForkSpec(t, h.p.guestService)
			tc.change(t, h, &spec)

			_, err := restoreWorkspace(t, h, spec, want)
			if !errors.Is(err, provider.ErrNeverReleased) || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("Restore = %v, want it refused as never released, saying %q", err, tc.says)
			}

			// BEFORE ANYTHING WAS MADE: no clone, no jail, no forwarder.
			if _, _, cloned := h.disk.goldenCalls(); len(cloned) != 0 {
				t.Errorf("a refused fork cloned %v", cloned)
			}

			if _, err := os.Lstat(h.p.jailFor(theInstance).dir()); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a refused fork claimed a jail: %v", err)
			}

			ns.mu.Lock()
			defer ns.mu.Unlock()

			if len(ns.services) != 0 {
				t.Errorf("a refused fork's forwarder listened: %+v", ns.services)
			}
		})
	}
}

// A FORK NEVER RELEASED AND PROVED GONE IS SAID SO, and one whose release was written, or
// that was released, or that was not proved gone, is not: it may have run its job.
func TestOnlyAForkNeverReleasedMayStartCold(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		arrange func(*testing.T, *harness, *workspaceHost)
		vmm     func(*fakeVMM)
		says    string
		event   string
		begun   bool
		want    bool
	}{
		"never unique": {
			arrange: func(_ *testing.T, h *harness, _ *workspaceHost) {
				h.hold.notUnique = guesthold.RefusedReseed
			},
			says: "unique", want: true,
		},
		"never unique, its unwind unproved": {
			arrange: func(_ *testing.T, h *harness, _ *workspaceHost) {
				h.hold.notUnique = guesthold.RefusedReseed
				h.disk.discardErr = errors.New("rbd: cluster unavailable")
			},
			says: "cluster unavailable", want: false,
		},
		"a guest that says it was released before its proof": {
			arrange: func(_ *testing.T, h *harness, _ *workspaceHost) { h.hold.releasedAtLoad = true },
			says:    "released before it proved itself", begun: true, want: false,
		},
		"its cache refused before its release": {
			arrange: func(*testing.T, *harness, *workspaceHost) {},
			vmm:     func(v *fakeVMM) { v.failDrivePatches = 1 },
			says:    "cache slot 0 before its release", want: true,
		},
		"released, and its namespace not opened": {
			arrange: func(_ *testing.T, _ *harness, w *workspaceHost) {
				// THE FIRST APPLICATION, HELD, IS IN FORCE; the second, which opens it, is not.
				w.onInside = func(string) { w.shortInside = "inet billet_ws input" }
			},
			says: "open " + theInstance + "'s namespace", event: "released " + theInstance, begun: true, want: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, w, _ := workspaceHarness(t)
			want := publishRunnerGolden(t, h)
			h.p.guestService = echoService(t)
			// LONG ENOUGH FOR THE WRITE, which must land before it, and short enough to end an
			// answer that never comes.
			h.p.releaseBound = 2 * time.Second
			h.p.proveBound = time.Minute

			h.hold.mu.Lock()
			w.mu.Lock()
			tc.arrange(t, h, w)
			w.mu.Unlock()
			h.hold.mu.Unlock()

			h.mu.Lock()
			h.onJailer = func(id string) {
				v := h.serveVMM(t, id)

				if tc.vmm != nil {
					v.mu.Lock()
					tc.vmm(v)
					v.mu.Unlock()
				}
			}
			h.mu.Unlock()

			_, err := h.p.Restore(t.Context(), aRunnerForkSpec(t, h.p.guestService), "gold-1", want)
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("Restore = %v, want a failure saying %q", err, tc.says)
			}

			if got := errors.Is(err, provider.ErrNeverReleased); got != tc.want {
				t.Fatalf("Restore = %v: never released %v, want %v", err, got, tc.want)
			}

			if got := errors.Is(err, errReleaseBegun); got != tc.begun {
				t.Errorf("Restore = %v: release begun %v, want %v", err, got, tc.begun)
			}

			events := h.hold.events()

			if tc.event != "" && !slices.Contains(events, tc.event) {
				t.Errorf("the guest was asked %v, want %q among it", events, tc.event)
			}

			// NEVER RELEASED MEANS NEVER ASKED TO, AND GONE.
			if tc.want {
				for _, e := range events {
					if strings.HasPrefix(e, "release") {
						t.Errorf("a fork said never released was asked %q", e)
					}
				}

				if _, err := os.Lstat(h.p.jailFor(theInstance).dir()); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("a fork said never released left its jail: %v", err)
				}
			}
		})
	}
}

// A RUNNER'S FORK WHOSE RELEASE WAS WRITTEN WHOLE AND NEVER ANSWERED RUNS (#1057): its guest read the
// release and listens no more, so it may have registered its runner and started its job, which an
// unwind would kill. It is recorded released and left running; a fork that is not a runner's in the same
// case is still unwound (TestAForkWhoseReleaseIsNeverReceivedIsUnwound).
func TestARunnersForkWhoseReleaseIsNeverAnsweredRuns(t *testing.T) {
	t.Parallel()

	h, _, _ := workspaceHarness(t)
	want := publishRunnerGolden(t, h)
	h.p.guestService = echoService(t)
	// LONG ENOUGH FOR THE WRITE, and short enough to end an answer that never comes.
	h.p.releaseBound = 2 * time.Second

	h.hold.mu.Lock()
	h.hold.vanishOnRelease = true
	h.hold.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(id string) { h.serveVMM(t, id) }
	h.mu.Unlock()

	inst, err := h.p.Restore(t.Context(), aRunnerForkSpec(t, h.p.guestService), "gold-1", want)
	if err != nil {
		t.Fatalf("Restore of a runner's fork whose release was never answered = %v, want it running", err)
	}

	if inst == nil || !inst.Running {
		t.Errorf("Restore answered %+v, want a running instance", inst)
	}

	// THE RELEASE WAS WRITTEN WHOLE AND READ, and nothing answered it.
	if !slices.Contains(h.hold.events(), "release unanswered "+theInstance) {
		t.Errorf("the guest was asked %v, want the release written and read", h.hold.events())
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatalf("the fork's record: %v", err)
	}

	if !res.Released || !res.Unique.proved() {
		t.Errorf("the fork's record says released %v, proved %v, want both", res.Released, res.Unique.proved())
	}

	found, ok, err := h.p.Find(t.Context(), theInstance)
	if err != nil || !ok || !found.Running {
		t.Errorf("Find after the restore = %+v, %v, %v, want the fork running", found, ok, err)
	}
}

// A RUNNER'S FORK WHOSE RELEASE WAS NEVER WRITTEN IS NOT TAKEN AS RELEASED (#1057): a hold that
// listens no more once the fork proved itself was never told, so the fork runs nothing, is unwound,
// and is said never released, so its job starts cold.
func TestARunnersForkWhoseReleaseWasNeverWrittenIsUnwound(t *testing.T) {
	t.Parallel()

	h, _, _ := workspaceHarness(t)
	want := publishRunnerGolden(t, h)
	h.p.guestService = echoService(t)
	h.p.releaseBound = 2 * time.Second

	h.hold.mu.Lock()
	h.hold.whileProving = func(string) {
		h.hold.mu.Lock()
		h.hold.silent = true
		h.hold.mu.Unlock()
	}
	h.hold.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(id string) { h.serveVMM(t, id) }
	h.mu.Unlock()

	_, err := h.p.Restore(t.Context(), aRunnerForkSpec(t, h.p.guestService), "gold-1", want)
	if err == nil {
		t.Fatal("Restore of a runner's fork whose release was never written succeeded")
	}

	// THE RELEASE IS WHAT FAILED, after a proof that held: nothing between the two asks the hold.
	if !slices.Contains(h.hold.events(), "unique "+theInstance) ||
		!strings.Contains(err.Error(), "was not released from its hold") {
		t.Fatalf("Restore = %v after the guest was asked %v, want its release to have failed after its proof",
			err, h.hold.events())
	}

	if errors.Is(err, errReleaseBegun) || errors.Is(err, errReleaseUnconfirmed) {
		t.Errorf("Restore = %v, which says a release that was never written began", err)
	}

	if !errors.Is(err, provider.ErrNeverReleased) {
		t.Errorf("Restore = %v, want it said never released", err)
	}

	if _, err := os.Lstat(h.p.jailFor(theInstance).dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a fork whose release was never written left its jail: %v", err)
	}
}

// A RELEASED FORK'S NAMESPACE IS OPENED THOUGH ITS CALLER GAVE UP ONCE THE RELEASE WAS WRITTEN
// (#1057): the release is carried through on a context of its own, and so is the opening after it, so
// a fork that may be running its job is not unwound for a caller that left.
func TestAReleasedForksNamespaceIsOpenedThoughItsCallerGaveUp(t *testing.T) {
	t.Parallel()

	for name, lose := range map[string]func(*fakeHold){
		"its answer lost, then heard": func(f *fakeHold) { f.loseReleased = true },
		"never answered":              func(f *fakeHold) { f.vanishOnRelease = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _, _ := workspaceHarness(t)
			want := publishRunnerGolden(t, h)
			h.p.guestService = echoService(t)
			h.p.releaseBound = 2 * time.Second

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			h.hold.mu.Lock()
			lose(h.hold)
			h.hold.beforeRelease = func(string) { cancel() }
			h.hold.mu.Unlock()

			h.mu.Lock()
			h.onJailer = func(id string) { h.serveVMM(t, id) }
			h.mu.Unlock()

			if _, err := h.p.Restore(ctx, aRunnerForkSpec(t, h.p.guestService), "gold-1", want); err != nil {
				t.Fatalf("Restore whose caller gave up once its release was written = %v, want it running", err)
			}

			res, err := resourcesOf(h.p.jailFor(theInstance))
			if err != nil {
				t.Fatalf("the fork's record: %v", err)
			}

			if !res.Released {
				t.Error("the fork whose caller gave up after its release is not recorded released")
			}
		})
	}
}

// A RELEASE WRITTEN WHOLE IS BEGUN, AND UNCONFIRMED UNLESS ITS GUEST REFUSED (#1057): a refusal is
// final whenever it is read, and one never written began nothing.
func TestAReleaseIsBegunOnlyOnceWrittenAndUnconfirmedOnlyUnrefused(t *testing.T) {
	t.Parallel()

	timeout := errors.New("no answer within the bound")
	refused := fmt.Errorf("the guest said: %w", guesthold.ErrNotUnique)

	for _, tc := range []struct {
		name               string
		written            bool
		err                error
		begun, unconfirmed bool
	}{
		{name: "never written", err: timeout},
		{name: "written, then refused", written: true, err: refused, begun: true},
		{name: "written, then unanswered", written: true, err: timeout, begun: true, unconfirmed: true},
	} {
		var written atomic.Bool
		written.Store(tc.written)

		got := releaseBegun(&written, tc.err)

		if !errors.Is(got, tc.err) {
			t.Errorf("%s: %v lost its cause", tc.name, got)
		}

		if errors.Is(got, errReleaseBegun) != tc.begun || errors.Is(got, errReleaseUnconfirmed) != tc.unconfirmed {
			t.Errorf("%s: %v: begun %v, unconfirmed %v, want %v, %v", tc.name, got,
				errors.Is(got, errReleaseBegun), errors.Is(got, errReleaseUnconfirmed), tc.begun, tc.unconfirmed)
		}
	}
}

// namedService is a listener answering every connection with name and closing it, so a test can
// tell which of several it reached.
func namedService(t *testing.T, name string) netip.AddrPort {
	t.Helper()

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			// A WRITE THAT FAILED ANSWERS NOTHING, which the reader takes for no name.
			if _, err := io.WriteString(c, name); err != nil {
				_ = c.Close()

				continue
			}

			_ = c.Close()
		}
	}()

	return netip.MustParseAddrPort(ln.Addr().String())
}

// A RUNNER'S FORK REACHES EACH OF THE NODE'S REGISTRY MIRRORS ON THE HOST'S BRIDGE (#939): its
// record names each by its address and port, a forwarder listens on the golden's gateway at
// each mirror's port on its tap and carries a connection to that mirror and no other, and the
// namespace's rules send the guest's connection to a mirror's address to that forwarder and
// admit it only once released.
func TestARunnersForkReachesEachMirrorThroughAForwarderOfItsOwn(t *testing.T) {
	t.Parallel()

	h, w, ns := workspaceHarness(t)
	want := publishRunnerGolden(t, h)
	service := echoService(t)
	h.p.guestService = service

	upstreams := []string{"docker.io", "ghcr.io", "quay.io"}
	mirrors := map[uint16]string{}
	ports := make([]uint16, 0, len(upstreams))

	for _, upstream := range upstreams {
		at := namedService(t, upstream)
		mirrors[at.Port()] = upstream
		ports = append(ports, at.Port())
	}

	spec := aRunnerForkSpec(t, service)
	spec.RegistryMirrors = loopbackMirrors(ports[0], ports[1], ports[2])

	if _, err := restoreWorkspace(t, h, spec, want); err != nil {
		t.Fatalf("Restore of a runner's fork with mirrors: %v", err)
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatal(err)
	}

	wantMirrors := []workspaceMirror{{"127.0.0.1", ports[0]}, {"127.0.0.1", ports[1]}, {"127.0.0.1", ports[2]}}
	if res.Workspace == nil || !slices.Equal(res.Workspace.Mirrors, wantMirrors) ||
		res.Workspace.Service != service.Port() {
		t.Fatalf("the fork's network was recorded as %+v, want the service and the mirrors %v", res.Workspace,
			wantMirrors)
	}

	ns.mu.Lock()
	services := slices.Clone(ns.services)
	ns.mu.Unlock()

	if len(services) != 1+len(upstreams) {
		t.Fatalf("the namespace holds %d listeners, want the service's and one a mirror", len(services))
	}

	for _, l := range services {
		if l.device != res.Tap || l.gateway != netip.MustParseAddr("172.31.0.1") {
			t.Errorf("a forwarder listens on %s at %s, want %s at the golden's gateway", l.device, l.gateway, res.Tap)
		}

		upstream, isMirror := mirrors[l.port]
		if !isMirror {
			continue
		}

		// ITS OWN MIRROR, AND NO OTHER, answers through it.
		c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(t.Context(), "tcp4", l.ln.Addr().String())
		if err != nil {
			t.Fatalf("reach the forwarder on %d: %v", l.port, err)
		}

		if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}

		got, err := io.ReadAll(c)
		_ = c.Close()

		if err != nil || string(got) != upstream {
			t.Errorf("the forwarder on %d answered %q, %v, want %s's mirror", l.port, got, err, upstream)
		}

		delete(mirrors, l.port)
	}

	if len(mirrors) != 0 {
		t.Errorf("no forwarder listens for the mirrors %v", mirrors)
	}

	// THE GUEST'S CONNECTION TO A MIRROR'S ADDRESS GOES TO ITS FORWARDER, which the namespace admits
	// only once released: held first, open last.
	w.mu.Lock()
	scripts := slices.Clone(w.insideScripts)
	w.mu.Unlock()

	if len(scripts) < 2 {
		t.Fatalf("the namespace's rules were applied %d times, want held and then released", len(scripts))
	}

	for _, port := range ports {
		redirect := fmt.Sprintf("ip daddr 127.0.0.1 tcp dport %d dnat ip to 172.31.0.1:%d", port, port)
		admit := fmt.Sprintf("ip daddr 172.31.0.1 tcp dport %d ct state new accept", port)

		if last := scripts[len(scripts)-1]; !strings.Contains(last, redirect) || !strings.Contains(last, admit) {
			t.Errorf("the released fork's rules do not carry its mirror on %d:\n%s", port, last)
		}

		if strings.Contains(scripts[0], admit) {
			t.Errorf("the held fork's rules admit its mirror on %d", port)
		}
	}

	// THE RECORD A RECOVERY READS REFUSES MIRRORS ON A WORKSPACE'S RECORD, AND A MIRROR ITS
	// NAMESPACE COULD NOT CARRY, though the record that holds them reads.
	if _, err := res.Workspace.parse(); err != nil {
		t.Fatalf("the fork's own record does not read: %v", err)
	}

	workspaces := *res.Workspace
	workspaces.Runner, workspaces.Service = false, 0

	if _, err := workspaces.parse(); err == nil || !strings.Contains(err.Error(), "names a runner's mirrors") {
		t.Errorf("a workspace's record naming mirrors read as %v", err)
	}

	resolvers := *res.Workspace
	resolvers.Mirrors = slices.Clone(resolvers.Mirrors)
	resolvers.Mirrors[1].Port = 53

	if _, err := resolvers.parse(); err == nil || !strings.Contains(err.Error(), "the namespace's own") {
		t.Errorf("a record naming a mirror on the resolver's port read as %v", err)
	}
}

// A MIRROR THAT CANNOT BE LISTENED FOR ENDS THE FORWARDERS ALREADY STARTED, so a fork that fails to
// start leaves none listening.
func TestAForwarderThatCannotListenEndsThoseStarted(t *testing.T) {
	t.Parallel()

	h, _, ns := workspaceHarness(t)
	want := publishRunnerGolden(t, h)
	service := echoService(t)
	h.p.guestService = service

	spec := aRunnerForkSpec(t, service)
	spec.RegistryMirrors = loopbackMirrors(7740, 7741, 7742)

	ns.mu.Lock()
	ns.refuseService = 7741
	ns.mu.Unlock()

	if _, err := restoreWorkspace(t, h, spec, want); err == nil {
		t.Fatal("a fork whose mirror could not be listened for was restored")
	}

	ns.mu.Lock()
	started := slices.Clone(ns.services)
	ns.mu.Unlock()

	if len(started) != 2 {
		t.Fatalf("the namespace listened %+v before its refusal, want the service's and the first mirror's", started)
	}

	for _, l := range started {
		c, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(t.Context(), "tcp4", l.ln.Addr().String())
		if err == nil {
			_ = c.Close()

			t.Errorf("the forwarder on %d still listens after its fork failed to start", l.port)
		}
	}
}

// A RESTARTED NODE SERVES A MIRRORS-ONLY FORK'S FORWARDERS AGAIN: a fork whose tier has no cache
// still reaches its mirrors once the node that started it is gone.
func TestARestartedNodeServesAForksMirrorsAgain(t *testing.T) {
	t.Parallel()

	h, _, ns := workspaceHarness(t)
	want := publishRunnerGolden(t, h)
	h.p.guestService = echoService(t)

	spec := aRunnerForkSpec(t, h.p.guestService)
	spec.CacheEndpoint, spec.CacheToken, spec.BuildKitCacheMountLimit = "", "", 0
	spec.RegistryMirrors = loopbackMirrors(7740, 7741, 7742)

	if _, err := restoreWorkspace(t, h, spec, want); err != nil {
		t.Fatalf("Restore of a fork with mirrors and no cache: %v", err)
	}

	inode, err := ns.Inode()
	if err != nil {
		t.Fatal(err)
	}

	// A NODE THAT RESTARTED: nothing of the namespace is held, so its forwarders are served anew.
	h.p.workspaces.drop(theInstance)

	fresh := &fakeNS{path: "/proc/78/ns/net", id: inode}
	h.p.openNS = func(int) (netNamespace, error) { return fresh, nil }
	h.p.pidOwner = func(int, string) (bool, error) { return true, nil }

	h.p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: theInstance, Running: true}})

	fresh.mu.Lock()
	defer fresh.mu.Unlock()

	var ports []uint16
	for _, l := range fresh.services {
		ports = append(ports, l.port)
	}

	slices.Sort(ports)

	if !slices.Equal(ports, []uint16{7740, 7741, 7742}) {
		t.Errorf("a restarted node's recovery listened on %v, want the three mirrors' ports", ports)
	}
}

// A FORK'S FORWARDERS CARRY AT MOST maxForkConnections AT ONCE, TOGETHER: one past the bound is
// closed as soon as it is taken, and never reaches what its forwarder names; one freed lets the next
// through. Every forwarder of the fork shares the one bound.
func TestAForksForwardersCarryABoundedNumberOfConnections(t *testing.T) {
	t.Parallel()

	h, _, _ := workspaceHarness(t)
	want := publishRunnerGolden(t, h)
	service := echoService(t)
	h.p.guestService = service

	upstreams := []netip.AddrPort{namedService(t, "docker.io"), namedService(t, "ghcr.io"), namedService(t, "quay.io")}

	spec := aRunnerForkSpec(t, service)
	spec.RegistryMirrors = loopbackMirrors(upstreams[0].Port(), upstreams[1].Port(), upstreams[2].Port())

	if _, err := restoreWorkspace(t, h, spec, want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	w := h.p.workspaces.get(theInstance)

	w.forwardMu.Lock()
	forwarders := slices.Clone(w.forwarders)
	w.forwardMu.Unlock()

	if len(forwarders) != 4 {
		t.Fatalf("the fork holds %d forwarders, want the service's and three mirrors'", len(forwarders))
	}

	slots := forwarders[0].slots
	for _, f := range forwarders {
		if f.slots != slots || cap(f.slots) != maxForkConnections {
			t.Fatalf("a forwarder's bound is %d and its own, want the fork's one of %d", cap(f.slots),
				maxForkConnections)
		}
	}

	// THE FORK HOLDS ITS BOUND: every slot taken, as by connections in flight.
	for range maxForkConnections {
		slots <- struct{}{}
	}

	mirror := forwarders[1]

	read := func() (string, error) {
		c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(t.Context(), "tcp4", mirror.ln.Addr().String())
		if err != nil {
			return "", err
		}
		defer c.Close()

		if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return "", err
		}

		got, err := io.ReadAll(c)

		return string(got), err
	}

	// CLOSED AT ONCE, its end of file read, never held waiting for a slot (a read's deadline).
	if got, err := read(); got != "" || err != nil {
		t.Errorf("a connection past the fork's bound answered %q, %v, want it closed at once", got, err)
	}

	<-slots

	if got, err := read(); got != "docker.io" {
		t.Errorf("a connection within the fork's bound answered %q, %v, want the mirror's", got, err)
	}

	// AND A CONNECTION THAT ENDED GIVES ITS SLOT BACK.
	deadline := time.Now().Add(5 * time.Second)

	for len(slots) != maxForkConnections-1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	if n := len(slots); n != maxForkConnections-1 {
		t.Errorf("the fork holds %d slots once its one connection ended, want %d", n, maxForkConnections-1)
	}
}

// A TARGET THAT IS DOWN IS SAID ONCE, not once a connection: a job opening connections to a mirror
// that is gone costs the node's journal a line a minute.
func TestAForwardersTargetThatIsDownIsSaidOnce(t *testing.T) {
	t.Parallel()

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	// A PORT NOTHING LISTENS ON: one listened on and closed.
	gone, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	to := netip.MustParseAddrPort(gone.Addr().String())
	_ = gone.Close()

	var logged syncBuffer

	ctx, cancel := context.WithCancel(t.Context())
	f := &forwarder{ln: ln, to: to, what: "a registry mirror", log: slog.New(slog.NewTextHandler(&logged, nil)),
		cancel: cancel, slots: make(chan struct{}, maxForkConnections)}

	f.wg.Add(1)

	go f.serve(ctx)

	t.Cleanup(f.close)

	for range 3 {
		c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(t.Context(), "tcp4", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}

		if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}

		// ENDED BY THE FORWARDER, its target refusing.
		if _, err := io.ReadAll(c); err != nil {
			t.Fatalf("a connection to a target that is down ended with %v, want its close", err)
		}

		_ = c.Close()
	}

	if said := strings.Count(logged.String(), "could not be carried"); said != 1 {
		t.Errorf("a target that is down was said %d times for three connections, want once:\n%s", said,
			logged.String())
	}
}

// A RECOVERY SERVES A RECORDED MIRROR ONLY ON A BRIDGE OF THE HOST AS IT IS NOW: one the bridges no
// longer hold is not dialled, and none is where the bridges cannot be read; the service's
// forwarder is served either way.
func TestARecoveryServesNoMirrorOffTheHostsBridges(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		bridges func(string) (netip.Prefix, error)
		ports   []uint16
	}{
		"the bridges as they were": {func(string) (netip.Prefix, error) { return netip.MustParsePrefix("127.0.0.1/8"), nil },
			[]uint16{7740, 7741, 7742}},
		"a bridge readdressed": {func(string) (netip.Prefix, error) { return netip.MustParsePrefix("127.0.0.2/8"), nil },
			nil},
		"bridges that cannot be read": {func(string) (netip.Prefix, error) { return netip.Prefix{}, errors.New("gone") },
			nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _, ns := workspaceHarness(t)
			want := publishRunnerGolden(t, h)
			service := echoService(t)
			h.p.guestService = service

			spec := aRunnerForkSpec(t, service)
			spec.RegistryMirrors = loopbackMirrors(7740, 7741, 7742)

			if _, err := restoreWorkspace(t, h, spec, want); err != nil {
				t.Fatalf("Restore: %v", err)
			}

			inode, err := ns.Inode()
			if err != nil {
				t.Fatal(err)
			}

			h.p.workspaces.drop(theInstance)

			fresh := &fakeNS{path: "/proc/78/ns/net", id: inode}
			h.p.openNS = func(int) (netNamespace, error) { return fresh, nil }
			h.p.pidOwner = func(int, string) (bool, error) { return true, nil }
			h.p.bridgeAddress = tc.bridges

			h.p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: theInstance, Running: true}})

			fresh.mu.Lock()
			defer fresh.mu.Unlock()

			var ports []uint16
			for _, l := range fresh.services {
				ports = append(ports, l.port)
			}

			slices.Sort(ports)

			if want := append([]uint16{service.Port()}, tc.ports...); !slices.Equal(ports, slices.Sorted(slices.Values(want))) {
				t.Errorf("the recovery listened on %v, want %v", ports, want)
			}
		})
	}
}

// A MIRROR ON THE GOLDEN'S GATEWAY, the trusted bridge's role mirrors and its golden's case, is the
// namespace's own address: its forwarder listens there, and nothing is redirected.
func TestAMirrorOnTheGatewayIsCarriedWithoutARedirect(t *testing.T) {
	t.Parallel()

	h, w, ns := workspaceHarness(t)
	want := publishRunnerGolden(t, h)
	service := echoService(t)
	h.p.guestService = service

	gateway := netip.MustParsePrefix("172.31.0.1/24")
	h.p.bridgeAddress = func(string) (netip.Prefix, error) { return gateway, nil }

	spec := aRunnerForkSpec(t, service)
	spec.RegistryMirrors = config.RegistryMirrors{DockerIO: "https://172.31.0.1:7740",
		GHCRIO: "https://172.31.0.1:7741", QuayIO: "https://172.31.0.1:7742"}

	if _, err := restoreWorkspace(t, h, spec, want); err != nil {
		t.Fatalf("Restore of a fork whose mirrors are on its gateway: %v", err)
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || res.Workspace == nil {
		t.Fatalf("the fork's record: %+v, %v", res.Workspace, err)
	}

	if want := []workspaceMirror{{"172.31.0.1", 7740}, {"172.31.0.1", 7741}, {"172.31.0.1", 7742}}; !slices.Equal(
		res.Workspace.Mirrors, want) {
		t.Errorf("the fork's mirrors were recorded %+v, want %+v", res.Workspace.Mirrors, want)
	}

	ns.mu.Lock()
	listened := len(ns.services)
	ns.mu.Unlock()

	if listened != 4 {
		t.Errorf("the namespace holds %d listeners, want the service's and the three mirrors'", listened)
	}

	w.mu.Lock()
	scripts := slices.Clone(w.insideScripts)
	w.mu.Unlock()

	last := scripts[len(scripts)-1]

	for _, port := range []int{7740, 7741, 7742} {
		if !strings.Contains(last, fmt.Sprintf("ip daddr 172.31.0.1 tcp dport %d ct state new accept", port)) {
			t.Errorf("the released fork's rules do not admit its mirror on %d:\n%s", port, last)
		}
	}

	if strings.Contains(last, "dnat ip to 172.31.0.1:774") {
		t.Errorf("a mirror on the gateway was redirected:\n%s", last)
	}
}

// AN OPEN TIER'S FORK NEEDS A HOST THAT CAN WATCH IT, as a listed one does: on one that cannot, it
// is refused before anything is claimed, and its job starts cold.
func TestAnOpenTiersForkNeedsAHostThatCanWatchIt(t *testing.T) {
	t.Parallel()

	h, w, _ := workspaceHarness(t)
	want := publishRunnerGolden(t, h)
	service := echoService(t)
	h.p.guestService = service

	w.kernel.mu.Lock()
	w.kernel.guardTable = theRolesGuard(theRolesInternalRanges)
	w.kernel.mu.Unlock()

	h.p.egress.Close()

	spec := aRunnerForkSpec(t, service)
	spec.Egress = nil

	if _, err := restoreWorkspace(t, h, spec, want); err == nil || !strings.Contains(err.Error(), "cannot watch one") {
		t.Fatalf("Restore of an open tier's fork on a host that cannot watch it = %v", err)
	}

	if _, err := os.Lstat(h.p.jailFor(theInstance).dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused open tier's fork claimed its jail: %v", err)
	}
}

// theRolesGuard is the host role's guard from its defaults as nft 1.0.9 lists it (measured on
// billet-testenv, 2026-12-10), with internal its set's elements: the table, its forward chain on
// its hook, its internal ranges' set and its drop of a bridge guest's packets to them.
func theRolesGuard(internal string) string {
	return `{"nftables":[{"table":{"family":"inet","name":"billet_guard","handle":3}},` +
		`{"chain":{"family":"inet","table":"billet_guard","name":"forward","handle":1,"type":"filter",` +
		`"hook":"forward","prio":0,"policy":"accept"}},` +
		`{"set":{"family":"inet","name":"guest_ifaces","table":"billet_guard","type":"ifname","handle":3,` +
		`"elem":["br0","br1"]}},` +
		`{"set":{"family":"inet","name":"internal_v4","table":"billet_guard","type":"ipv4_addr","handle":4,` +
		`"flags":["interval"],"elem":[` + internal + `]}},` +
		`{"rule":{"family":"inet","table":"billet_guard","chain":"forward","handle":14,` +
		`"comment":"billet guest -> internal v4","expr":[` +
		`{"match":{"op":"==","left":{"meta":{"key":"iifname"}},"right":"@guest_ifaces"}},` +
		`{"match":{"op":"==","left":{"payload":{"protocol":"ip","field":"daddr"}},"right":"@internal_v4"}},` +
		`{"counter":{"packets":0,"bytes":0}},{"drop":null}]}}]}`
}

// theRolesInternalRanges is the host role's billet_guest_denied_ipv4 as nft lists its set.
const theRolesInternalRanges = `{"prefix":{"addr":"10.0.0.0","len":8}},{"prefix":{"addr":"100.64.0.0","len":10}},` +
	`{"prefix":{"addr":"169.254.0.0","len":16}},{"prefix":{"addr":"172.16.0.0","len":12}},` +
	`{"prefix":{"addr":"192.168.0.0","len":16}}`

// AN OPEN TIER'S RUNNER IS FORKED ONLY WHERE THE HOST ROLE'S GUARD IS PROVED TO KEEP ITS COLD
// RUNNER OFF WHAT A FORK IS REFUSED (#1751), and then watched: its veth's routed guest records its
// names under a policy that refuses nothing. A guard whose internal ranges an operator narrowed,
// or that cannot be read, starts the job cold, before anything is claimed.
func TestAnOpenTiersForkIsWatchedOnlyWhereTheGuardIsProved(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		guard string
		says  string
	}{
		"the role's guard": {guard: theRolesGuard(theRolesInternalRanges)},
		"a guard the operator narrowed": {guard: theRolesGuard(strings.Replace(theRolesInternalRanges,
			`{"prefix":{"addr":"10.0.0.0","len":8}},`, "", 1)), says: "part of 10.0.0.0/8"},
		"a guard with no drop": {guard: strings.Replace(theRolesGuard(theRolesInternalRanges),
			"billet guest -> internal v4", "another", 1), says: "holds no whole drop"},
		"a guard naming another bridge": {guard: strings.Replace(theRolesGuard(theRolesInternalRanges),
			`"elem":["br0","br1"]`, `"elem":["br1"]`, 1), says: "does not name"},
		"a guard that cannot be read": {guard: "-", says: "could not read"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, w, _ := workspaceHarness(t)
			want := publishRunnerGolden(t, h)
			service := echoService(t)
			h.p.guestService = service

			w.kernel.mu.Lock()
			w.kernel.guardTable = tc.guard
			w.kernel.mu.Unlock()

			spec := aRunnerForkSpec(t, service)
			spec.Egress = nil

			_, err := restoreWorkspace(t, h, spec, want)

			if tc.says != "" {
				if err == nil || !strings.Contains(err.Error(), tc.says) || !strings.Contains(err.Error(), "open tier") {
					t.Fatalf("Restore answered %v, want the fork refused for %q", err, tc.says)
				}

				if _, statErr := os.Lstat(h.p.jailFor(theInstance).dir()); !errors.Is(statErr, os.ErrNotExist) {
					t.Errorf("a refused open tier's fork claimed its jail: %v", statErr)
				}

				return
			}

			if err != nil {
				t.Fatalf("Restore of an open tier's fork on the role's guard: %v", err)
			}

			// WATCHED, WITH NO LIST, AND REFUSED THE HOST'S TABLE'S REFUSAL ON ITS OWN (#2093): a routed
			// guest's chain.
			w.kernel.mu.Lock()
			scripts := strings.Join(w.kernel.scripts, "\n")
			w.kernel.mu.Unlock()

			if !strings.Contains(scripts, "add chain inet billet_egress_routed job_"+theInstance) {
				t.Errorf("the open fork's veth was given no routed guest's chain:\n%s", scripts)
			}

			if strings.Contains(scripts, "allow_"+theInstance) || strings.Contains(scripts, "denied_"+theInstance) ||
				strings.Contains(scripts, "deny_"+theInstance) {
				t.Errorf("the open fork's veth was given a list:\n%s", scripts)
			}

			if !strings.Contains(scripts, "10.0.0.0/8") || !strings.Contains(scripts, "goto refuse_"+theInstance) {
				t.Errorf("the open fork's veth was not refused the internal ranges on its own:\n%s", scripts)
			}
		})
	}
}

// A FORK'S CACHE ON ANOTHER OF THE HOST'S BRIDGES (the node's one service address, on the trusted
// bridge, while an untrusted tier's golden is built behind the untrusted one, #939) is recorded by
// its address, the namespace sends the guest's connection to it to the forwarder on the gateway once
// released, and the forwarder carries it to the node's guest service.
func TestARunnersForkReachesItsCacheOnAnotherBridge(t *testing.T) {
	t.Parallel()

	h, w, ns := workspaceHarness(t)
	want := publishRunnerGolden(t, h)
	service := echoService(t)
	h.p.guestService = service

	// AN UNTRUSTED TIER'S, the case this exists for: the service listens on the trusted bridge's
	// 127.0.0.1, the untrusted bridge is on 127.0.0.2, and the golden's gateway is 172.31.0.1. So the
	// service is on neither the gateway nor the fork's own trust's bridge.
	h.p.cfg.UntrustedBridge = "bru0"
	answerVMMVersion(h, "Firecracker v1.16.2\n")

	address := h.p.bridgeAddress
	h.p.bridgeAddress = func(name string) (netip.Prefix, error) {
		if name == "bru0" {
			return netip.MustParsePrefix("127.0.0.2/8"), nil
		}

		return address(name)
	}

	h.hold.mu.Lock()
	h.hold.whileProving = func(instance string) {
		own := filepath.Join(h.p.jailFor(instance).root(), guestVsockSocket)
		if err := os.WriteFile(own, nil, 0o600); err != nil {
			t.Errorf("plant the jail's own socket: %v", err)
		}
	}
	h.hold.mu.Unlock()

	spec := aRunnerForkSpec(t, service)
	spec.Trust = provider.TrustUntrusted
	spec.CacheEndpoint = fmt.Sprintf("http://127.0.0.1:%d", service.Port())

	if _, err := restoreWorkspace(t, h, spec, want); err != nil {
		t.Fatalf("Restore of an untrusted fork whose cache is on the trusted bridge: %v", err)
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || res.Workspace == nil {
		t.Fatalf("the fork's record: %+v, %v", res.Workspace, err)
	}

	if res.Workspace.Service != service.Port() || res.Workspace.ServiceAddr != "127.0.0.1" {
		t.Fatalf("the fork's service was recorded %d on %q, want %d on 127.0.0.1", res.Workspace.Service,
			res.Workspace.ServiceAddr, service.Port())
	}

	w.mu.Lock()
	scripts := slices.Clone(w.insideScripts)
	w.mu.Unlock()

	redirect := fmt.Sprintf("ip daddr 127.0.0.1 tcp dport %d dnat ip to 172.31.0.1:%d", service.Port(), service.Port())
	admit := fmt.Sprintf("ip daddr 172.31.0.1 tcp dport %d ct state new accept", service.Port())

	if len(scripts) < 2 {
		t.Fatalf("the namespace's rules were applied %d times, want held and then released", len(scripts))
	}

	if last := scripts[len(scripts)-1]; !strings.Contains(last, redirect) || !strings.Contains(last, admit) {
		t.Errorf("the released fork's rules do not carry its cache on another bridge:\n%s", last)
	}

	if strings.Contains(scripts[0], admit) {
		t.Error("the held fork's rules admit its cache")
	}

	// THE REDIRECT STANDS HELD OR NOT: the input chain decides.
	if !strings.Contains(scripts[0], redirect) {
		t.Errorf("the held fork's rules do not carry its cache's redirect:\n%s", scripts[0])
	}

	ns.mu.Lock()
	services := slices.Clone(ns.services)
	ns.mu.Unlock()

	if len(services) != 1 || services[0].port != service.Port() ||
		services[0].gateway != netip.MustParseAddr("172.31.0.1") {
		t.Fatalf("the forwarder listens on %+v, want one at 172.31.0.1:%d", services, service.Port())
	}

	c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(t.Context(), "tcp4", services[0].ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.WriteString(c, "ping"); err != nil {
		t.Fatal(err)
	}

	got := make([]byte, 4)
	if _, err := io.ReadFull(c, got); err != nil || string(got) != "ping" {
		t.Errorf("the forwarder answered %q, %v, want the service's echo", got, err)
	}

	// THE RECORD A RECOVERY READS REFUSES A SERVICE'S ADDRESS WITH NO RUNNER'S SERVICE.
	alone := *res.Workspace
	alone.Service = 0

	if _, err := alone.parse(); err == nil || !strings.Contains(err.Error(), "names a service's address") {
		t.Errorf("a record naming a service's address with no service read as %v", err)
	}

	unread := *res.Workspace
	unread.ServiceAddr = "not an address"

	if _, err := unread.parse(); err == nil || !strings.Contains(err.Error(), "does not read") {
		t.Errorf("a record naming a service's address that does not read read as %v", err)
	}

	linked := *res.Workspace
	linked.ServiceAddr = "172.31.0.9"

	if _, err := linked.parse(); err == nil || !strings.Contains(err.Error(), "on its own link") {
		t.Errorf("a record naming a service on the golden's link read as %v", err)
	}
}

// A RECOVERY KEEPS A RUNNING FORK'S FORWARDER: one whose DHCP stopped in this process has
// its forwarder moved to the namespace it holds anew, so a connection the job has open lives
// on; a node that restarted holds none, and serves a new one.
func TestARecoveryKeepsARunnersForwarder(t *testing.T) {
	t.Parallel()

	h, _, ns := workspaceHarness(t)
	want := publishRunnerGolden(t, h)
	service := echoService(t)
	h.p.guestService = service

	if _, err := restoreWorkspace(t, h, aRunnerForkSpec(t, service), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	old := h.p.workspaces.get(theInstance)

	old.forwardMu.Lock()
	held := slices.Clone(old.forwarders)
	old.forwardMu.Unlock()

	if len(held) != 1 {
		t.Fatalf("the restored fork holds %d forwarders, want its service's alone", len(held))
	}

	f := held[0]

	c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(t.Context(), "tcp4", f.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// ITS DHCP STOPS, AS ONE DOES WHEN SOMETHING TAKES ITS DEVICE.
	_, _, _, conns := ns.state()
	_ = conns[0].Close()

	select {
	case <-old.done:
	case <-time.After(10 * time.Second):
		t.Fatal("serving did not stop within 10s of its socket failing")
	}

	inode, err := ns.Inode()
	if err != nil {
		t.Fatal(err)
	}

	// THE VMM'S NAMESPACE, OPENED AGAIN: another handle on the same one.
	same := &fakeNS{path: "/proc/77/ns/net", id: inode}
	h.p.openNS = func(int) (netNamespace, error) { return same, nil }
	h.p.pidOwner = func(int, string) (bool, error) { return true, nil }

	h.p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: theInstance, Running: true}})

	again := h.p.workspaces.get(theInstance)
	if again == nil || again == old {
		t.Fatal("the recovery holds no new namespace")
	}

	again.forwardMu.Lock()
	moved := slices.Clone(again.forwarders)
	again.forwardMu.Unlock()

	if len(moved) != 1 || moved[0] != f {
		t.Fatal("the recovery made a new forwarder in place of the one it held")
	}

	if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.WriteString(c, "pong"); err != nil {
		t.Fatal(err)
	}

	got := make([]byte, 4)
	if _, err := io.ReadFull(c, got); err != nil || string(got) != "pong" {
		t.Fatalf("a connection opened before the recovery answered %q, %v, want it carried on", got, err)
	}

	// A NODE THAT RESTARTED: nothing of the namespace is held, so a forwarder is served anew.
	h.p.workspaces.drop(theInstance)

	fresh := &fakeNS{path: "/proc/78/ns/net", id: inode}
	h.p.openNS = func(int) (netNamespace, error) { return fresh, nil }

	h.p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: theInstance, Running: true}})

	fresh.mu.Lock()
	defer fresh.mu.Unlock()

	if len(fresh.services) != 1 || fresh.services[0].port != service.Port() {
		t.Errorf("a restarted node's recovery listened %+v, want one forwarder on %d", fresh.services, service.Port())
	}
}

// WHAT A RUNNER'S FORK IS REFUSED, each before anything is claimed: one asked of another
// workload, a golden that recorded no network, and a cache endpoint that is not the
// gateway's http origin on the service's port; and a fork with no cache gets no forwarder.
func TestARunnersForkIsRefusedWhatItCannotUse(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(*testing.T, *harness, *provider.Spec)
		golden func(*compatibility)
		says   string
	}{
		"a workspace's workload": {change: func(_ *testing.T, _ *harness, s *provider.Spec) {
			s.Workload, s.JITConfig, s.Volumes = provider.WorkloadWorkspace, "", nil
		}, says: "asks for a runner's fork but runs"},
		"a golden with no network": {golden: func(c *compatibility) { c.Network = nil },
			says: "records no network"},
		"an application's golden": {golden: func(c *compatibility) { c.Scope = "acme/widgets" },
			says: "is no runner's golden"},
		"a workspace's base golden": {golden: func(c *compatibility) { c.Scope = "base:ubuntu-2404-x64" },
			says: "is no runner's golden"},
		"a tier that may be attached to": {change: func(_ *testing.T, _ *harness, s *provider.Spec) {
			s.GuestAttach = true
		}, says: "may be attached to"},
		"an https endpoint": {change: func(_ *testing.T, h *harness, s *provider.Spec) {
			s.CacheEndpoint = fmt.Sprintf("https://172.31.0.1:%d", h.p.guestService.Port())
		}, says: "not an http origin with a port"},
		"an endpoint with no port": {change: func(_ *testing.T, _ *harness, s *provider.Spec) {
			s.CacheEndpoint = "http://172.31.0.1"
		}, says: "not an http origin with a port"},
		"an endpoint on a name": {change: func(_ *testing.T, h *harness, s *provider.Spec) {
			s.CacheEndpoint = fmt.Sprintf("http://gateway:%d", h.p.guestService.Port())
		}, says: "names no address"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _, _ := workspaceHarness(t)
			h.p.guestService = echoService(t)

			dir := publish(t, h, "gold-1", 0o444)
			want := writeCompatibility(t, h, dir, func(c *compatibility) {
				c.Network, c.Scope = theGoldenNetwork(), provider.RunnerScopePrefix+"selftest"
				if tc.golden != nil {
					tc.golden(c)
				}
			})

			spec := aRunnerForkSpec(t, h.p.guestService)
			if tc.change != nil {
				tc.change(t, h, &spec)
			}

			_, err := restoreWorkspace(t, h, spec, want)
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("Restore = %v, want a refusal saying %q", err, tc.says)
			}

			if _, _, cloned := h.disk.goldenCalls(); len(cloned) != 0 {
				t.Errorf("a refused fork cloned %v", cloned)
			}
		})
	}
}

// A RUNNER'S FORK WITH NO CACHE has no service port recorded, no forwarder and no rule for one.
func TestARunnersForkWithNoCacheHasNoForwarder(t *testing.T) {
	t.Parallel()

	h, w, ns := workspaceHarness(t)
	want := publishRunnerGolden(t, h)
	h.p.guestService = echoService(t)

	spec := aRunnerForkSpec(t, h.p.guestService)
	spec.CacheEndpoint, spec.CacheToken, spec.BuildKitCacheMountLimit = "", "", 0

	if _, err := restoreWorkspace(t, h, spec, want); err != nil {
		t.Fatalf("Restore of a fork with no cache: %v", err)
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatal(err)
	}

	if res.Workspace == nil || res.Workspace.Service != 0 {
		t.Errorf("a fork with no cache was recorded %+v, want no service port", res.Workspace)
	}

	ns.mu.Lock()
	listened := len(ns.services)
	ns.mu.Unlock()

	if listened != 0 {
		t.Errorf("a fork with no cache had %d forwarders", listened)
	}

	w.mu.Lock()
	scripts := slices.Clone(w.insideScripts)
	w.mu.Unlock()

	for _, script := range scripts {
		if strings.Contains(script, fmt.Sprintf("tcp dport %d", h.p.guestService.Port())) {
			t.Error("a fork with no cache had its namespace admit a service port")
		}
	}
}

// A NETWORK RECORD NAMING A RUNNER'S SERVICE BESIDE A WORKSPACE'S FIELDS DOES NOT READ: a
// runner's fork has no workspace's identity, preview or home, and no service on a home's port.
func TestARunnersRecordBesideAWorkspacesDoesNotRead(t *testing.T) {
	t.Parallel()

	base := workspaceRecord{
		Link: "bw-0", HostAddr: "127.0.0.1/30", NamespaceAddr: "127.0.0.2/30", Address: "172.31.0.57",
		MAC: "02:00:00:00:00:07", Gateway: "172.31.0.1/24", GatewayMAC: "5a:91:3c:00:00:01", Runner: true,
		Service: 7718,
	}

	if _, err := base.parse(); err != nil {
		t.Fatalf("a runner's record does not read: %v", err)
	}

	for name, change := range map[string]func(*workspaceRecord){
		"a workspace's id":         func(r *workspaceRecord) { r.WorkspaceID = theWorkspaceID },
		"a repository":             func(r *workspaceRecord) { r.Repository = "acme/widgets" },
		"an owner":                 func(r *workspaceRecord) { r.OwnerID = 7 },
		"a preview port":           func(r *workspaceRecord) { r.PreviewPorts = []uint16{8080} },
		"a home":                   func(r *workspaceRecord) { r.Home = true },
		"a home's port":            func(r *workspaceRecord) { r.Service = 2049 },
		"the namespace's DNS port": func(r *workspaceRecord) { r.Service = 53 },
		"its DHCP port":            func(r *workspaceRecord) { r.Service = 67 },
		"a service on a workspace": func(r *workspaceRecord) { r.Runner = false },
	} {
		r := base
		change(&r)

		if _, err := r.parse(); err == nil || !strings.Contains(err.Error(), "runner's service") {
			t.Errorf("%s: the record read: %v", name, err)
		}
	}
}

// A RUNNER'S FORK IS NO WORKSPACE'S OWN, even with no cache and so nothing in its record
// but its kind: a workspace's paths refuse it, as they do a browser session's.
func TestARunnersForkIsNoWorkspacesOwn(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		res  resources
		want bool
	}{
		"a workspace's":         {resources{Workspace: &workspaceRecord{WorkspaceID: theWorkspaceID}}, true},
		"a legacy workspace's":  {resources{Workspace: &workspaceRecord{}}, true},
		"a runner's fork's":     {resources{Workspace: &workspaceRecord{Runner: true}}, false},
		"a browser session's":   {resources{Workspace: &workspaceRecord{}, Browser: "s-1"}, false},
		"a job's on the bridge": {resources{}, false},
	} {
		if got := tc.res.workspacesOwn(); got != tc.want {
			t.Errorf("%s: workspacesOwn = %v, want %v", name, got, tc.want)
		}
	}

	// AND A WORKSPACE'S LAUNCH NAMING A RUNNER'S FORK'S JAIL IS REFUSED, its record the host's.
	h, _, _ := workspaceHarness(t)
	want := publishRunnerGolden(t, h)
	h.p.guestService = echoService(t)

	spec := aRunnerForkSpec(t, h.p.guestService)
	spec.CacheEndpoint, spec.CacheToken, spec.BuildKitCacheMountLimit = "", "", 0

	if _, err := restoreWorkspace(t, h, spec, want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if err := h.p.ownedByWorkspace(theInstance, theWorkspaceID); !errors.Is(err, errNotThisWorkspace) {
		t.Errorf("a workspace's launch over a runner's fork = %v, want it refused", err)
	}
}

// THE NEVER-RELEASED JUDGEMENT SEES WHAT IS ON THE HOST, under the lease's lock: only a
// failure whose release never began, with no jail of the lease under any executable's
// directory and no cgroup at its jail's path, is marked; a lock it cannot take, a refusal
// naming a jail, or anything found says nothing.
func TestTheNeverReleasedJudgementSeesWhatIsOnTheHost(t *testing.T) {
	t.Parallel()

	failed := errors.New("the restore failed")

	olderCgroup := func(events string) func(*testing.T, *harness) func() {
		return func(t *testing.T, h *harness) func() {
			t.Helper()

			h.p.cgroupStateFn = h.p.cgroupStateOf
			cgroupSaying(t, filepath.Join(cgroupBaseOf(t, h), "firecracker-v0.0.1", theInstance), events)

			return func() {}
		}
	}

	for name, tc := range map[string]struct {
		arrange func(*testing.T, *harness) func()
		err     error
		held    bool
		want    bool
	}{
		"nothing of it on the host":      {err: failed, want: true},
		"nothing of it, the lock held":   {err: failed, held: true, want: true},
		"a release begun":                {err: errors.Join(errReleaseBegun, failed)},
		"a refusal that names a jail":    {err: fmt.Errorf("%w: claimed", ErrJailExists)},
		"its jail under another version": {err: failed, arrange: jailUnder("firecracker-v0.0.1")},
		"its jail under this version":    {err: failed, arrange: jailUnder("")},
		"a cgroup at its path": {err: failed, arrange: func(_ *testing.T, h *harness) func() {
			h.mu.Lock()
			h.cgroups[theInstance] = &fakeCgroup{populated: true}
			h.mu.Unlock()

			return func() {}
		}},
		"a cgroup that cannot be read": {err: failed, arrange: func(_ *testing.T, h *harness) func() {
			h.mu.Lock()
			h.cgroups[theInstance] = &fakeCgroup{readErr: errors.New("EACCES")}
			h.mu.Unlock()

			return func() {}
		}},
		// ITS JAIL TAKEN FROM UNDER IT (#1212), so only the hierarchy still names it.
		"a process under another version's cgroup": {err: failed, arrange: olderCgroup("populated 1\n")},
		"another version's emptied cgroup":         {err: failed, want: true, arrange: olderCgroup("populated 0\n")},
		"a lock someone else holds": {err: failed, arrange: func(t *testing.T, h *harness) func() {
			t.Helper()

			unlock, err := h.p.lockLease(t.Context(), theInstance)
			if err != nil {
				t.Fatal(err)
			}

			return unlock
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)

			h.mu.Lock()
			if h.cgroups == nil {
				h.cgroups = map[string]*fakeCgroup{}
			}
			h.mu.Unlock()

			if tc.arrange != nil {
				defer tc.arrange(t, h)()
			}

			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()

			err := h.p.neverReleased(ctx, theInstance, tc.held, tc.err)

			if got := errors.Is(err, provider.ErrNeverReleased); got != tc.want {
				t.Errorf("neverReleased = %v: marked %v, want %v", err, got, tc.want)
			}

			if !errors.Is(err, tc.err) {
				t.Errorf("neverReleased = %v, which lost %v", err, tc.err)
			}
		})
	}
}

// A RESTORE REFUSED BEFORE ANYTHING IS CLAIMED, BESIDE A LIVE JAIL OF ITS LEASE, SAYS
// NOTHING: the jail is an earlier fork's, which may be running the job.
func TestARestoreRefusalBesideALiveJailSaysNothing(t *testing.T) {
	t.Parallel()

	h, _, _ := workspaceHarness(t)
	want := publishRunnerGolden(t, h)
	h.p.guestService = echoService(t)

	defer jailUnder("firecracker-v0.0.1")(t, h)()

	spec := aRunnerForkSpec(t, h.p.guestService)
	spec.Trust = provider.TrustUnknown

	_, err := restoreWorkspace(t, h, spec, want)
	if err == nil || !strings.Contains(err.Error(), "only trusted work") {
		t.Fatalf("Restore = %v, want it refused for its trust", err)
	}

	if errors.Is(err, provider.ErrNeverReleased) {
		t.Errorf("a refusal beside a live jail of its lease was said never released: %v", err)
	}
}

// THE JUDGEMENT SAYS NOTHING OF A NAME THAT IS NO LEASE'S, and judges a caller whose own
// deadline has passed on a bound of its own.
func TestTheNeverReleasedJudgementNeedsALeaseAndNotItsCallersTime(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	failed := errors.New("the restore failed")

	for _, name := range []string{"", "not-a-lease", "../" + theInstance} {
		if err := h.p.neverReleased(t.Context(), name, false, failed); errors.Is(err, provider.ErrNeverReleased) {
			t.Errorf("a refusal of %q was marked never released", name)
		}
	}

	ended, cancel := context.WithCancel(t.Context())
	cancel()

	if err := h.p.neverReleased(ended, theInstance, false, failed); !errors.Is(err, provider.ErrNeverReleased) {
		t.Errorf("a refusal whose caller's context had ended = %v, want it judged never released", err)
	}
}

// jailUnder makes a jail directory of the lease under the chroot base's executable directory
// exec, this provider's own when empty.
func jailUnder(exec string) func(*testing.T, *harness) func() {
	return func(t *testing.T, h *harness) func() {
		t.Helper()

		j := h.p.jailFor(theInstance)
		if exec != "" {
			j = jail{base: h.p.cfg.ChrootBase, execName: exec, id: theInstance}
		}

		if err := os.MkdirAll(j.dir(), 0o700); err != nil {
			t.Fatal(err)
		}

		return func() {}
	}
}

// flakyListener refuses its first Accept as a descriptor limit would, then accepts.
type flakyListener struct {
	net.Listener
	mu    sync.Mutex
	fails int
}

func (l *flakyListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	fail := l.fails > 0
	if fail {
		l.fails--
	}
	l.mu.Unlock()

	if fail {
		return nil, syscall.EMFILE
	}

	return l.Listener.Accept()
}

// A FORWARDER WHOSE ACCEPT IS REFUSED ASKS AGAIN, and carries the next connection: only its
// close ends it.
func TestAForwarderOutlivesARefusedAccept(t *testing.T) {
	t.Parallel()

	service := echoService(t)

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	flaky := &flakyListener{Listener: ln, fails: 2}
	ctx, cancel := context.WithCancel(t.Context())
	logged := &lockedBuffer{}
	f := &forwarder{ln: flaky, to: service, log: slog.New(slog.NewTextHandler(logged, nil)).With("runner", theInstance),
		cancel: cancel, slots: make(chan struct{}, maxForkConnections)}

	f.wg.Add(1)

	go f.serve(ctx)

	t.Cleanup(f.close)

	c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(t.Context(), "tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.WriteString(c, "ping"); err != nil {
		t.Fatal(err)
	}

	got := make([]byte, 4)
	if _, err := io.ReadFull(c, got); err != nil || string(got) != "ping" {
		t.Fatalf("after two refused accepts the forwarder answered %q, %v, want the service's echo", got, err)
	}

	// TWO REFUSALS IN QUICK SUCCESSION ARE SAID ONCE, NAMING THE FORK.
	said := strings.Count(logged.String(), "could not take a connection")
	if said != 1 || !strings.Contains(logged.String(), theInstance) {
		t.Errorf("two quick refusals were said %d times, naming the fork %v:\n%s", said,
			strings.Contains(logged.String(), theInstance), logged.String())
	}
}

// AN UNTRUSTED TIER'S RUNNER IS FORKED (ADR-060), beside its jail's own vsock socket, and the node
// then reaches it at no port but its hold's; an untrusted workspace is refused before anything
// is claimed. (Admitting every untrusted restore is caught here; a plain untrusted job is held
// to its refusal by TestARestoreTakesOnlyTrustedJobs.)
func TestAnUntrustedTiersRunnerIsForked(t *testing.T) {
	t.Parallel()

	records := t.TempDir()
	h, _, _ := workspaceHarnessIn(t, records)
	want := publishRunnerGolden(t, h)
	h.p.guestService = echoService(t)
	h.p.cfg.UntrustedBridge = "bru0"
	answerVMMVersion(h, "Firecracker v1.16.2\n")

	// THE UNTRUSTED BRIDGE ON AN ADDRESS OF ITS OWN, so the resolver its fork's DNS is sent to says
	// which bridge it is.
	address := h.p.bridgeAddress
	h.p.bridgeAddress = func(name string) (netip.Prefix, error) {
		if name == "bru0" {
			return netip.MustParsePrefix("127.0.0.2/8"), nil
		}

		return address(name)
	}

	// THE JAIL'S OWN SOCKET, which a real VMM makes and a fake does not: no listener's.
	h.hold.mu.Lock()
	h.hold.whileProving = func(instance string) {
		own := filepath.Join(h.p.jailFor(instance).root(), guestVsockSocket)
		if err := os.WriteFile(own, nil, 0o600); err != nil {
			t.Errorf("plant the jail's own socket: %v", err)
		}
	}
	h.hold.mu.Unlock()

	spec := aRunnerForkSpec(t, h.p.guestService)
	spec.Trust = provider.TrustUntrusted

	if _, err := restoreWorkspace(t, h, spec, want); err != nil {
		t.Fatalf("Restore of an untrusted tier's runner: %v", err)
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || res.Workspace == nil || !res.Workspace.Runner || !res.Released {
		t.Fatalf("the untrusted fork was recorded %+v (%v), want a released runner's fork", res.Workspace, err)
	}

	// ITS DNS GOES TO THE UNTRUSTED BRIDGE'S RESOLVER, as the attachment the egress host recorded says,
	// and a trusted spec's to the trusted bridge's.
	entries, err := os.ReadDir(records)
	if err != nil {
		t.Fatal(err)
	}

	var upstreams []string

	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(records, e.Name()))
		if err != nil || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}

		var rec struct {
			Upstream string `json:"upstream"`
		}

		if json.Unmarshal(raw, &rec) == nil && rec.Upstream != "" {
			upstreams = append(upstreams, rec.Upstream)
		}
	}

	if !slices.Equal(upstreams, []string{"127.0.0.2:53"}) {
		t.Errorf("the untrusted fork's resolver asks %q, want the untrusted bridge's 127.0.0.2:53 alone", upstreams)
	}

	trusted := spec
	trusted.Trust = provider.TrustTrusted

	if got := h.p.resolverBridge(trusted); got != h.p.cfg.Bridge {
		t.Errorf("a trusted fork's resolver is %q's, want the trusted bridge %q's", got, h.p.cfg.Bridge)
	}

	// THROUGH THE DIAL'S OWN CALLER, not the rule alone.
	if conn, err := h.p.DialGuest(t.Context(), theInstance, 7022); !errors.Is(err, provider.ErrNotWorkspace) {
		if conn != nil {
			_ = conn.Close()
		}

		t.Errorf("the node's dial of the released untrusted fork's port 7022 = %v, want it refused", err)
	}

	other, _, _ := workspaceHarness(t)
	otherWant := publishWorkspaceGolden(t, other)
	other.p.cfg.UntrustedBridge = "bru0"

	ws := aWorkspaceSpec(t)
	ws.Trust = provider.TrustUntrusted

	if _, err := restoreWorkspace(t, other, ws, otherWant); err == nil || !strings.Contains(err.Error(), "only trusted work") {
		t.Errorf("an untrusted workspace's restore = %v, want it refused for its trust", err)
	}
}

// AN UNTRUSTED TIER'S RUNNER IS FORKED ONLY ON A FIRECRACKER ADR-060 WAS MEASURED ON: a later
// release, a prerelease of the measured one, an older one, and an answer that cannot be read are
// each refused before anything is claimed, so the job starts cold; a trusted tier's is forked
// whatever the release.
func TestAnUntrustedForkNeedsAMeasuredFirecracker(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		version string
		trust   provider.TrustClass
		ok      bool
	}{
		"the measured release":         {"Firecracker v1.16.2\n", provider.TrustUntrusted, true},
		"a later release":              {"Firecracker v1.17.0\n", provider.TrustUntrusted, false},
		"a prerelease of the measured": {"Firecracker v1.16.2-rc.1\n", provider.TrustUntrusted, false},
		"an older release":             {"Firecracker v1.16.1\n", provider.TrustUntrusted, false},
		"an unread answer":             {"something else\n", provider.TrustUntrusted, false},
		"a trusted tier's, later":      {"Firecracker v1.17.0\n", provider.TrustTrusted, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _, _ := workspaceHarness(t)
			want := publishRunnerGolden(t, h)
			h.p.guestService = echoService(t)
			h.p.cfg.UntrustedBridge = "bru0"
			answerVMMVersion(h, tc.version)

			spec := aRunnerForkSpec(t, h.p.guestService)
			spec.Trust = tc.trust

			_, err := restoreWorkspace(t, h, spec, want)

			switch {
			case tc.ok && err != nil:
				t.Fatalf("Restore on %q = %v, want it forked", tc.version, err)
			case !tc.ok && (err == nil || !errors.Is(err, provider.ErrNeverReleased)):
				t.Fatalf("Restore on %q = %v, want it refused as never released", tc.version, err)
			case !tc.ok && !strings.Contains(err.Error(), "ADR-060") && !strings.Contains(err.Error(), "could not be told"):
				t.Fatalf("Restore on %q = %v, want it refused for its Firecracker", tc.version, err)
			}

			if !tc.ok {
				if _, _, cloned := h.disk.goldenCalls(); len(cloned) != 0 {
					t.Errorf("a refused fork cloned %v", cloned)
				}
			}
		})
	}
}

// THE HOST ROLE'S FIRECRACKER IS ONE AN UNTRUSTED FORK WAS MEASURED ON (ADR-060), so a bump of
// it fails here until TestRealFirecrackerARunnersForkReachesNoHostOverVsock has passed on the new
// release and it is added to untrustedForkMeasured with its measurement in the record. Without
// that, every host the role converges onto it starts every untrusted job cold.
func TestTheRolesFirecrackerIsOneAnUntrustedForkWasMeasuredOn(t *testing.T) {
	t.Parallel()

	defaults := filepath.Join("..", "..", "..", "ansible_collections", "billet_dev", "billet", "roles", "host",
		"defaults", "main.yml")

	raw, err := os.ReadFile(defaults)
	if err != nil {
		t.Fatalf("read the host role's defaults: %v", err)
	}

	m := regexp.MustCompile(`(?m)^billet_firecracker_version: v(\d+)\.(\d+)\.(\d+)\s*$`).FindSubmatch(raw)
	if m == nil {
		t.Fatalf("%s names no billet_firecracker_version a release's number reads from", defaults)
	}

	var pinned [3]int
	for i := range pinned {
		if pinned[i], err = strconv.Atoi(string(m[i+1])); err != nil {
			t.Fatal(err)
		}
	}

	if !slices.Contains(untrustedForkMeasured, pinned) {
		t.Errorf("the host role pins Firecracker v%d.%d.%d, which no untrusted fork was measured on: run "+
			"TestRealFirecrackerARunnersForkReachesNoHostOverVsock on it, record the measurement in ADR-060, "+
			"and add it to untrustedForkMeasured; until then every untrusted job on it starts cold",
			pinned[0], pinned[1], pinned[2])
	}
}

// answerVMMVersion has the harness's VMM binary answer --version with version, and run
// everything else as before.
func answerVMMVersion(h *harness, version string) {
	ran := h.p.run
	h.p.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if bin == h.p.execPath && len(args) == 1 && args[0] == "--version" {
			return []byte(version), nil
		}

		return ran(ctx, bin, args)
	}
}

// A RUNNER'S FORK IS DIALLED AT ITS HOLD ALONE (ADR-060), before its release and after; a
// workspace's released fork is reached on its other ports, as it always was.
func TestARunnersForkIsDialledAtItsHoldAlone(t *testing.T) {
	t.Parallel()

	id := provedIdentity(theInstance)
	runner := resources{Workspace: &workspaceRecord{Runner: true}, Released: true,
		Unique: &uniqueRecord{MachineID: id.MachineID, HostKeys: id.HostKeys, Hostname: id.Hostname, Docker: id.Docker,
			Barrier: guesthold.BarrierRevision}}
	workspace := runner
	workspace.Workspace = &workspaceRecord{WorkspaceID: theWorkspaceID}

	if !runner.Unique.proved() {
		t.Fatal("the test's proof is not a whole proof")
	}

	if err := reachable(runner, guesthold.Port); err != nil {
		t.Errorf("a runner's fork's hold is refused: %v", err)
	}

	for _, port := range []int{1008, 1009, 1011, 5555} {
		if err := reachable(runner, port); !errors.Is(err, provider.ErrNotWorkspace) {
			t.Errorf("a released runner's fork on port %d = %v, want it refused as no workspace's", port, err)
		}

		if err := reachable(workspace, port); err != nil {
			t.Errorf("a released workspace's fork is refused port %d: %v", port, err)
		}
	}
}

// AN APPLICATION'S BUILD IS NEVER PUBLISHED AS A RUNNER'S GOLDEN (ADR-060), refused before anything
// of the build is asked: its build ran a repository's code and held its token, and a runner's
// golden's memory is every fork's.
func TestAnApplicationsBuildIsNeverARunnersGolden(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	_, err := h.p.CaptureApplication(t.Context(), theInstance, "gold-1", provider.RunnerScopePrefix+"selftest",
		theApplication(), nil)
	if err == nil || !strings.Contains(err.Error(), "never published as a runner's golden") {
		t.Fatalf("CaptureApplication under a runner's scope = %v, want it refused", err)
	}

	if !provider.RunnerScope(provider.RunnerScopePrefix+"x") || provider.RunnerScope("acme/widgets") ||
		provider.RunnerScope("base:ubuntu-2404-x64") {
		t.Error("RunnerScope does not tell a runner's scope from a repository's or a base's")
	}
}

// A JAIL WHOSE VSOCK'S DIRECTORY CANNOT BE LISTED IS REFUSED, could-not-tell never taken for no
// listener; one holding only the jail's own socket is not.
func TestAnUnlistedVsockDirectoryIsRefused(t *testing.T) {
	t.Parallel()

	j := jail{base: t.TempDir(), execName: "firecracker", id: theInstance}

	if err := refuseVsockListeners(j); err == nil || !strings.Contains(err.Error(), "could not be told") {
		t.Errorf("a jail with no run directory = %v, want it refused as could-not-tell", err)
	}

	run := filepath.Dir(filepath.Join(j.root(), guestVsockSocket))
	if err := os.MkdirAll(run, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(j.root(), guestVsockSocket), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := refuseVsockListeners(j); err != nil {
		t.Errorf("a jail holding only its own socket = %v, want it let be", err)
	}
}

// A RUNNER'S FORK BESIDE A LISTENER ON ITS VSOCK IS NEVER RELEASED (ADR-060): a socket named for
// a port in its jail is what a connection from its guest would reach.
func TestARunnersForkBesideAVsockListenerIsNeverReleased(t *testing.T) {
	t.Parallel()

	h, _, _ := workspaceHarness(t)
	want := publishRunnerGolden(t, h)
	h.p.guestService = echoService(t)

	// PLANTED WHILE THE FORK PROVES ITSELF, after its jail and VMM are there and before its release.
	h.hold.mu.Lock()
	h.hold.whileProving = func(instance string) {
		listener := filepath.Join(h.p.jailFor(instance).root(), guestVsockSocket+"_9999")
		if err := os.WriteFile(listener, nil, 0o600); err != nil {
			t.Errorf("plant a listener: %v", err)
		}
	}
	h.hold.mu.Unlock()

	_, err := restoreWorkspace(t, h, aRunnerForkSpec(t, h.p.guestService), want)
	if err == nil || !strings.Contains(err.Error(), "a listener its guest's vsock reaches") {
		t.Fatalf("Restore = %v, want it refused for the listener", err)
	}

	for _, e := range h.hold.events() {
		if strings.HasPrefix(e, "release") {
			t.Errorf("a fork beside a listener was asked %q", e)
		}
	}

	if !errors.Is(err, provider.ErrNeverReleased) {
		t.Errorf("Restore = %v, want it said never released, its fork gone", err)
	}
}

// A RUNNER'S FORK OF A GOLDEN THIS HOST CANNOT RESTORE IS REFUSED NEVER RELEASED (#939), so its job
// boots cold: a golden removed after its launch named it, or one that is not the golden its evidence
// names, makes nothing, and says which.
func TestARunnersForkOfAGoldenItCannotRestoreIsNeverReleased(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		snapshot string
		evidence func(provider.SnapshotEvidence) provider.SnapshotEvidence
		is       error
	}{
		"absent": {
			snapshot: "gold-2",
			evidence: func(e provider.SnapshotEvidence) provider.SnapshotEvidence { return e },
			is:       provider.ErrGoldenAbsent,
		},
		"not the golden its evidence names": {
			snapshot: "gold-1",
			evidence: func(e provider.SnapshotEvidence) provider.SnapshotEvidence {
				e.Fingerprint = "sha256:another"

				return e
			},
			is: provider.ErrGoldenNotExpected,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _, _ := workspaceHarness(t)
			want := publishRunnerGolden(t, h)
			h.p.guestService = echoService(t)

			_, err := h.p.Restore(t.Context(), aRunnerForkSpec(t, h.p.guestService), tc.snapshot, tc.evidence(want))
			if !errors.Is(err, provider.ErrNeverReleased) || !errors.Is(err, tc.is) {
				t.Fatalf("Restore = %v, want never released and %v", err, tc.is)
			}
		})
	}
}

// A RUNNER'S FORK OF AN ALIAS IMAGE IS REFUSED STALE WHERE ITS GOLDEN IS OF ANOTHER GENERATION THAN THE
// ALIAS RESOLVES TO HERE NOW (#939), never released so its job boots cold; of the same generation it is
// not stale; and where the alias cannot be resolved, it says it could not tell, which is no staleness.
func TestARunnersForkOfAnAliasIsRefusedStaleOnlyWhereItsGenerationMoved(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		image      string
		resolved   string
		resolveErr error
		// otherPool and poolErr are what the store says of the golden's own image pool (#2412).
		otherPool bool
		poolErr   error
		stale     bool
	}{
		"another pool's of the name":       {image: "ubuntu-2404-x64@verified", resolved: "ubuntu-2404-x64@g1", otherPool: true, stale: true},
		"another pool's, pinned":           {image: "ubuntu-2404-x64@g1", otherPool: true, stale: true},
		"of a pool that could not be told": {image: "ubuntu-2404-x64@g1", poolErr: errors.New("rbd: timed out")},
		"moved":                            {image: "ubuntu-2404-x64@verified", resolved: "ubuntu-2404-x64@g2", stale: true},
		"the same":                         {image: "ubuntu-2404-x64@verified", resolved: "ubuntu-2404-x64@g1"},
		"could not tell":                   {image: "ubuntu-2404-x64@verified", resolveErr: errors.New("rbd: cluster unavailable")},
		// A PINNED IMAGE OF THIS POOL IS NEVER STALE, whatever its name would resolve to: the golden is of the
		// generation it names.
		"pinned": {image: "ubuntu-2404-x64@g1", resolved: "ubuntu-2404-x64@g2"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _, _ := workspaceHarness(t)
			want := publishRunnerGolden(t, h)
			h.p.guestService = echoService(t)
			h.p.releaseBound = 2 * time.Second
			h.p.proveBound = time.Minute

			h.disk.mu.Lock()
			h.disk.resolved, h.disk.resolveErr = tc.resolved, tc.resolveErr
			h.disk.otherPool, h.disk.poolErr = tc.otherPool, tc.poolErr
			h.disk.mu.Unlock()

			spec := aRunnerForkSpec(t, h.p.guestService)
			spec.Image = tc.image

			// A RESTORE PAST THE CHECK GOES ON TO A VMM THIS HARNESS DOES NOT SERVE: bounded, since only
			// whether it was refused stale is asked of it.
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()

			_, err := h.p.Restore(ctx, spec, "gold-1", want)
			if got := errors.Is(err, provider.ErrGoldenStale); got != tc.stale {
				t.Fatalf("Restore = %v, stale %v, want %v", err, got, tc.stale)
			}

			if tc.stale && !errors.Is(err, provider.ErrNeverReleased) {
				t.Fatalf("a stale golden's fork = %v, want it never released", err)
			}

			if tc.resolveErr != nil && (!errors.Is(err, tc.resolveErr) || !errors.Is(err, provider.ErrNeverReleased)) {
				t.Fatalf("a fork whose alias could not be resolved = %v, want that error, never released", err)
			}

			if tc.poolErr != nil && (!errors.Is(err, tc.poolErr) || !errors.Is(err, provider.ErrNeverReleased)) {
				t.Fatalf("a fork whose golden's pool could not be told = %v, want that error, never released", err)
			}

			// THE GOLDEN'S OWN DISK IS ASKED ABOUT, in the store its clone is made in, a pinned image's too (#2412).
			h.disk.mu.Lock()
			asks := slices.Clone(h.disk.sourceAsked)
			h.disk.mu.Unlock()

			if reached := tc.resolveErr == nil && name != "moved"; reached && (len(asks) == 0 ||
				!strings.HasPrefix(asks[0], want.Disk+" in ") || strings.HasSuffix(asks[0], " in ")) {
				t.Errorf("which pool the golden is of was asked as %q, want of %s, bound", asks, want.Disk)
			}

			// RESOLVED BOUND TO THE STORE THE FORK'S CLONE IS MADE IN (#2397).
			h.disk.mu.Lock()
			resolves := slices.Clone(h.disk.resolveStores)
			h.disk.mu.Unlock()

			if isAlias(tc.image) && (len(resolves) == 0 || resolves[0] == "") {
				t.Errorf("the fork's alias was resolved bound to %v, want its first resolve bound", resolves)
			}

			// THE ALIAS ITSELF IS RESOLVED, under this billet's guest contract, as a cold launch of the tier
			// resolves it, so the check was reached and asked the right question.
			h.disk.mu.Lock()
			asked, contract := slices.Clone(h.disk.resolvedImages), h.disk.resolvedContract
			h.disk.mu.Unlock()

			if tc.image != "ubuntu-2404-x64@verified" {
				return
			}

			if len(asked) == 0 || asked[0] != tc.image || contract != GuestContract {
				t.Fatalf("resolved %v under contract %q, want %s first under %q", asked, contract, tc.image,
					GuestContract)
			}
		})
	}
}
