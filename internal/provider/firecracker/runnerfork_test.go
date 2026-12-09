package firecracker

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/provider"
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

// A RUNNER'S FORK IS A WORKSPACE'S NAMESPACE WITHOUT A WORKSPACE (#939): its network is
// recorded with the guest service's port and no workspace's identity, the forwarder listens
// on the golden's gateway at that port on its tap and carries a connection to the node's
// service, its cache is attached before its release, and it is released.
func TestARunnersForkRunsInANamespaceWithItsForwarder(t *testing.T) {
	t.Parallel()

	h, w, ns := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)
	service := echoService(t)
	h.p.guestService = service

	// WHAT THE VMM WAS ASKED BY THE TIME THE RELEASE IS WRITTEN.
	var (
		mu             sync.Mutex
		vmm            *fakeVMM
		patchedRelease bool
	)

	h.hold.mu.Lock()
	h.hold.beforeRelease = func(string) {
		mu.Lock()
		defer mu.Unlock()

		if vmm == nil {
			return
		}

		vmm.mu.Lock()
		defer vmm.mu.Unlock()

		for _, call := range vmm.puts {
			if call.method == http.MethodPatch && call.path == "/drives/cache0" {
				patchedRelease = true
			}
		}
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

	mu.Lock()
	attached := patchedRelease
	mu.Unlock()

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
}

// A RUNNER'S FORK THIS NODE CANNOT RUN IS REFUSED BEFORE ANYTHING IS CLAIMED, as one never
// released: its job may start cold.
func TestARunnersForkThisNodeCannotRunIsRefusedNeverReleased(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(*testing.T, *harness, *provider.Spec)
		says   string
	}{
		"an untrusted tier": {func(_ *testing.T, _ *harness, s *provider.Spec) { s.Trust = provider.TrustUntrusted },
			"only trusted work"},
		"no list": {func(_ *testing.T, _ *harness, s *provider.Spec) { s.Egress = nil }, "no network allowlist"},
		"no range": {func(_ *testing.T, h *harness, _ *provider.Spec) { h.p.pool = netip.Prefix{} },
			"workspace_network"},
		"no guest service": {func(_ *testing.T, h *harness, _ *provider.Spec) { h.p.guestService = netip.AddrPort{} },
			"where the node's guest service listens"},
		"a cache on another address": {func(_ *testing.T, h *harness, s *provider.Spec) {
			s.CacheEndpoint = fmt.Sprintf("http://172.20.0.1:%d", h.p.guestService.Port())
		}, "another bridge"},
		"a cache on another port": {func(_ *testing.T, h *harness, s *provider.Spec) {
			s.CacheEndpoint = fmt.Sprintf("http://172.31.0.1:%d", h.p.guestService.Port()+1)
		}, "the node's guest service listens on"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _, ns := workspaceHarness(t)
			want := publishWorkspaceGolden(t, h)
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

// A FORK NEVER RELEASED AND PROVED GONE IS SAID SO, and one whose release was written is
// not, whatever became of it: the release may have reached its guest.
func TestOnlyAForkNeverReleasedMayStartCold(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		hold func(*fakeHold)
		want bool
	}{
		"never unique":                         {func(f *fakeHold) { f.notUnique = guesthold.RefusedReseed }, true},
		"a release written and never answered": {func(f *fakeHold) { f.vanishOnRelease = true }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _, _ := workspaceHarness(t)
			want := publishWorkspaceGolden(t, h)
			h.p.guestService = echoService(t)
			h.p.releaseBound = 300 * time.Millisecond
			h.p.proveBound = time.Minute

			h.hold.mu.Lock()
			tc.hold(h.hold)
			h.hold.mu.Unlock()

			_, err := restoreWorkspace(t, h, aRunnerForkSpec(t, h.p.guestService), want)
			if err == nil {
				t.Fatal("Restore succeeded")
			}

			if got := errors.Is(err, provider.ErrNeverReleased); got != tc.want {
				t.Fatalf("Restore = %v: never released %v, want %v", err, got, tc.want)
			}
		})
	}
}

// A RECOVERY MOVES A RUNNING FORK'S FORWARDER TO THE NAMESPACE IT HOLDS ANEW, so a
// connection the job has open lives on; a recovery that holds none serves a new one.
func TestARecoveryKeepsARunnersForwarder(t *testing.T) {
	t.Parallel()

	h, _, ns := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)
	service := echoService(t)
	h.p.guestService = service

	if _, err := restoreWorkspace(t, h, aRunnerForkSpec(t, service), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	_, res, n, err := h.p.workspaceJail(theInstance)
	if err != nil {
		t.Fatal(err)
	}

	old := h.p.workspaces.get(theInstance)

	old.serviceMu.Lock()
	f := old.service
	old.serviceMu.Unlock()

	if f == nil {
		t.Fatal("the restored fork holds no forwarder")
	}

	c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(t.Context(), "tcp4", f.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// THE SAME NAMESPACE, HELD ANEW: the forwarder is moved, not made again.
	again := &workspaceNet{ns: ns}

	if err := h.p.keepGuestService(t.Context(), theInstance, again, res.Tap, n); err != nil {
		t.Fatalf("keepGuestService: %v", err)
	}

	h.p.workspaces.put(theInstance, again)

	again.serviceMu.Lock()
	moved := again.service
	again.serviceMu.Unlock()

	if moved != f {
		t.Fatal("the recovery made a new forwarder in place of the one it holds")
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

	// A NAMESPACE THIS PROCESS NEVER HELD gets a forwarder of its own.
	other := &fakeNS{path: "/proc/4242/fd/11", id: 99}
	fresh := &workspaceNet{ns: other}

	if err := h.p.keepGuestService(t.Context(), theInstance, fresh, res.Tap, n); err != nil {
		t.Fatalf("keepGuestService in another namespace: %v", err)
	}

	t.Cleanup(fresh.close)

	other.mu.Lock()
	defer other.mu.Unlock()

	if len(other.services) != 1 || other.services[0].port != service.Port() {
		t.Errorf("a recovery in another namespace listened %+v, want one forwarder", other.services)
	}
}
