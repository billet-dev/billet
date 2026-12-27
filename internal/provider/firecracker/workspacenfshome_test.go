package firecracker

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// servedTunnel records each listener it is handed, keeping the last as the one it carries:
// a tunnel's Carry owns what it is given.
type servedTunnel struct {
	mu      sync.Mutex
	served  []net.Addr
	dropped []net.Listener
	each    chan struct{}
	current net.Listener
}

// Carrying says ln is the last listener it was handed and still holds.
func (s *servedTunnel) Carrying(ln net.Listener) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return ln != nil && s.current == ln
}

// Drop closes ln, and carries none when ln is the one it carried.
func (s *servedTunnel) Drop(ln net.Listener) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.dropped = append(s.dropped, ln)
	_ = ln.Close()

	if s.current == ln {
		s.current = nil
	}
}

// drop is its listener closed under it: it carries none.
func (s *servedTunnel) drop() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.current != nil {
		_ = s.current.Close()
	}

	s.current = nil
}

// newServedTunnel is a tunnel whose last listener is closed with the test.
func newServedTunnel(t *testing.T) *servedTunnel {
	t.Helper()

	s := &servedTunnel{each: make(chan struct{}, 16)}
	t.Cleanup(s.drop)

	return s
}

func (s *servedTunnel) Carry(_ context.Context, ln net.Listener) error {
	s.mu.Lock()
	s.served = append(s.served, ln.Addr())
	old := s.current
	s.current = ln
	s.mu.Unlock()

	if old != nil {
		_ = old.Close()
	}

	s.each <- struct{}{}

	return nil
}

// waitServed waits for one more serve, failing the test if none comes.
func (s *servedTunnel) waitServed(t *testing.T) {
	t.Helper()

	select {
	case <-s.each:
	case <-time.After(10 * time.Second):
		t.Fatal("the tunnel was never served")
	}
}

// count is how many listeners it was handed.
func (s *servedTunnel) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.served)
}

func anNFSHome() agentauth.GuestHome {
	return agentauth.GuestHome{Kind: agentauth.HomeKindNFS, NFS: &agentauth.NFSHome{Port: agentauth.NFSPort,
		FileSystem: "fs-0123456789abcdef0", AccessPoint: "fsap-0123456789abcdef0", UID: 1_000_000_001}}
}

// nfsHarness is a checkout's harness whose VMM the kernel says runs in the namespace its
// launch made, each open of it a handle of its own.
func nfsHarness(t *testing.T) (*harness, *fakeNS) {
	t.Helper()

	h, _, _, ns := checkoutHarnessOn(t)
	h.vmmIn(ns)

	return h, ns
}

// vmmIn has the kernel say the harness's VMM runs in ns, each open of it a handle of its own.
func (h *harness) vmmIn(ns *fakeNS) {
	h.p.openNS = func(int) (netNamespace, error) { return &fakeNS{path: "/proc/4242/ns/net", of: ns}, nil }
	h.p.pidOwner = func(int, string) (bool, error) { return true, nil }
}

// anNFSHomeSpec is a checkout's spec carrying an nfs home and its tunnel, its egress
// reaching no storage network.
func anNFSHomeSpec(t *testing.T, tunnel provider.HomeTunnel) provider.Spec {
	t.Helper()

	spec := aCheckoutSpec(t)
	home := anNFSHome()
	spec.Workspace.Deliveries = provider.WorkspaceDeliveries{Home: &home, HomeTunnel: tunnel}

	return spec
}

// AN NFS HOME IS SERVED ON THE GUEST'S GATEWAY AND PUSHED NAMING IT (#1178): its tunnel is
// handed a listener the workspace's namespace made on the guest's tap and gateway, the
// receiver is handed the home with that gateway as its server and no credential, the
// network record says the namespace admits it, and a launch asked again serves the same
// tunnel no second listener.
func TestAnNFSHomeIsServedOnTheGuestsGateway(t *testing.T) {
	t.Parallel()

	h, ns := nfsHarness(t)
	r, launch := receiverOn(t, h)
	tunnel := newServedTunnel(t)

	if _, err := launch(anNFSHomeSpec(t, tunnel)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	tunnel.waitServed(t)

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatal(err)
	}

	gateway := netip.MustParsePrefix(res.Workspace.Gateway).Addr()

	ns.mu.Lock()
	listens := append([]fakeHomeListen(nil), ns.homes...)
	ns.mu.Unlock()

	if len(listens) != 1 || listens[0].device != res.Tap || listens[0].gateway != gateway {
		t.Fatalf("the namespace listened for homes %+v, want once on %s at %s", listens, res.Tap, gateway)
	}

	if tunnel.count() != 1 {
		t.Errorf("the tunnel was served %d listeners, want the one", tunnel.count())
	}

	r.mu.Lock()
	homes := r.homes
	r.mu.Unlock()

	if len(homes) != 1 {
		t.Fatalf("the receiver was handed %d homes", len(homes))
	}

	got, err := agentauth.ParseGuestHome(homes[0])
	if err != nil || got.Kind != agentauth.HomeKindNFS || got.NFS == nil || got.NFS.Server != gateway ||
		got.NFS.AccessPoint != anNFSHome().NFS.AccessPoint {
		t.Errorf("the receiver was handed %v, %v, want the nfs home on %s", got, err, gateway)
	}

	if !res.Workspace.Home {
		t.Error("the network record does not say its namespace admits the guest's home")
	}

	if n, err := res.Workspace.parse(); err != nil || !n.bindingFor(res.Tap).Home {
		t.Errorf("the namespace's binding admits no home: %v", err)
	}

	if _, err := launch(anNFSHomeSpec(t, tunnel)); err != nil {
		t.Fatalf("LaunchWorkspace asked again: %v", err)
	}

	ns.mu.Lock()
	again := len(ns.homes)
	ns.mu.Unlock()

	if again != 1 || tunnel.count() != 1 {
		t.Errorf("a launch asked again listened %d times and served %d, want the tunnel served once", again,
			tunnel.count())
	}
}

// A RUNNING WORKSPACE'S NFS HOME IS SERVED AGAIN WITH A NEW TUNNEL, AND NONE IS SERVED
// TO A FORK THAT WAS NEVER RECORDED MOUNTING ONE, OR NOT FOR THE NAMED WORKSPACE.
func TestARunningWorkspacesNFSHomeIsServedByItsNewTunnel(t *testing.T) {
	t.Parallel()

	h, ns := nfsHarness(t)
	_, launch := receiverOn(t, h)

	first := newServedTunnel(t)

	if _, err := launch(anNFSHomeSpec(t, first)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	first.waitServed(t)

	// THE PROCESS THAT SERVED IT IS GONE, its listener with it, before the next one binds.
	first.drop()

	renewed := newServedTunnel(t)

	if err := h.p.ServeWorkspaceHome(t.Context(), theInstance, theWorkspaceID, anNFSHome(), renewed); err != nil {
		t.Fatalf("ServeWorkspaceHome: %v", err)
	}

	renewed.waitServed(t)

	if renewed.count() != 1 {
		t.Errorf("the new tunnel was served %d listeners", renewed.count())
	}

	if err := h.p.ServeWorkspaceHome(t.Context(), theInstance, theWorkspaceID, anNFSHome(), renewed); err != nil ||
		renewed.count() != 1 {
		t.Errorf("serving the same tunnel again answered %v and served it %d listeners", err, renewed.count())
	}

	// A TUNNEL WHOSE LISTENER WAS CLOSED UNDER IT IS SERVED A NEW ONE.
	renewed.drop()

	if err := h.p.ServeWorkspaceHome(t.Context(), theInstance, theWorkspaceID, anNFSHome(), renewed); err != nil ||
		renewed.count() != 2 {
		t.Errorf("serving a tunnel that lost its listener answered %v and served it %d listeners", err,
			renewed.count())
	}

	other := newServedTunnel(t)

	if err := h.p.ServeWorkspaceHome(t.Context(), theInstance, strings.Repeat("e", 32), anNFSHome(), other); err == nil ||
		!strings.Contains(err.Error(), "not recorded as workspace") || other.count() != 0 {
		t.Errorf("serving another workspace's home answered %v and served %d", err, other.count())
	}

	// A VMM IN ANOTHER NAMESPACE THAN THE ONE HELD IS SERVED NOTHING: its guest is not the
	// one this process gave the home. The stale handle is let go, its DHCP with it, so the
	// next recovery serves the VMM's own.
	stale := h.p.workspaces.get(theInstance)

	stale.homeMu.Lock()
	staleListener := stale.homeListener
	stale.homeMu.Unlock()

	// LIVE BEFORE THE DROP, the one the tunnel carries: a listener already closed would make
	// its closed state below prove nothing.
	if staleListener == nil || !renewed.Carrying(staleListener) {
		t.Fatal("the held handle records no live home listener the tunnel carries, so this proves nothing")
	}

	recovered := &fakeNS{path: "/proc/99/ns/net"}
	h.vmmIn(recovered)

	if err := h.p.ServeWorkspaceHome(t.Context(), theInstance, theWorkspaceID, anNFSHome(), other); err == nil ||
		other.count() != 0 {
		t.Errorf("serving a VMM in another namespace answered %v and served %d", err, other.count())
	}

	if h.p.workspaces.get(theInstance) != nil || stale.serving() {
		t.Fatal("a handle proved another namespace than the VMM's is still held, or still serving its DHCP")
	}

	// AND THE HOME'S LISTENER IN IT IS CLOSED, so the tunnel carries nothing there: proved by
	// the listener's own state, never by dialing its old port, which a parallel test may have
	// bound since (#1357). Still open, its Accept waits out the deadline instead.
	assertListenerClosed(t, staleListener, "the home's listener in a namespace proved stale")

	// LET GO THROUGH ITS TUNNEL, which ends what the listener admitted before it answers.
	if !slices.Equal(renewed.dropped, []net.Listener{staleListener}) {
		t.Errorf("the tunnel was asked to drop %d listeners, want the stale one", len(renewed.dropped))
	}

	// THE RECOVERY THAT FOLLOWS SERVES THE VMM'S NAMESPACE, still the one it was proved in, as
	// the kernel names its pid's, and the home's tunnel is served again there.
	h.p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: theInstance, Running: true}})

	if h.p.workspaces.get(theInstance) == nil {
		t.Fatal("the recovery after a stale handle was let go served nothing")
	}

	before := renewed.count()

	if err := h.p.ServeWorkspaceHome(t.Context(), theInstance, theWorkspaceID, anNFSHome(), renewed); err != nil {
		t.Fatalf("serving the home in the recovered namespace: %v", err)
	}

	renewed.waitServed(t)

	recovered.mu.Lock()
	again := len(recovered.homes)
	recovered.mu.Unlock()

	if again != 1 || renewed.count() != before+1 {
		t.Errorf("the recovered namespace listened %d times and the tunnel was served %d more, want once each",
			again, renewed.count()-before)
	}

	// ANOTHER HOME THAN ITS GUEST WAS RECORDED TO MOUNT IS NEVER CARRIED TO THAT MOUNT.
	elsewhere := anNFSHome()
	elsewhere.NFS.AccessPoint = "fsap-00000000000000000"

	if err := h.p.ServeWorkspaceHome(t.Context(), theInstance, theWorkspaceID, elsewhere, other); err == nil ||
		!strings.Contains(err.Error(), "never recorded to mount this nfs home") || other.count() != 0 {
		t.Errorf("serving another access point's home answered %v and served %d", err, other.count())
	}

	ns.mu.Lock()
	listens := len(ns.homes)
	ns.mu.Unlock()

	if listens != 3 {
		t.Errorf("the namespace listened %d times, want once per tunnel and once for the lost listener", listens)
	}
}

// A LAUNCH ASKED AGAIN WITH ANOTHER HOME THAN ITS GUEST WAS RECORDED TO MOUNT SERVES
// NOTHING: no listener is made for the other home's tunnel, and the start is refused.
func TestALaunchAskedAgainWithAnotherNFSHomeServesNothing(t *testing.T) {
	t.Parallel()

	h, ns := nfsHarness(t)
	_, launch := receiverOn(t, h)

	first := newServedTunnel(t)

	if _, err := launch(anNFSHomeSpec(t, first)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	other := newServedTunnel(t)
	spec := anNFSHomeSpec(t, other)
	spec.Workspace.Deliveries.Home.NFS.AccessPoint = "fsap-00000000000000000"

	if _, err := launch(spec); err == nil {
		t.Fatal("a launch asked again with another home was started")
	}

	ns.mu.Lock()
	listens := len(ns.homes)
	ns.mu.Unlock()

	if listens != 1 || other.count() != 0 {
		t.Errorf("the namespace listened %d times and the other home's tunnel was handed %d, want nothing for it",
			listens, other.count())
	}
}

// A FORK WHOSE GUEST WAS RECORDED MOUNTING A CEPHFS HOME IS SERVED NO NFS HOME.
func TestACephFSHomesForkIsServedNoNFSHome(t *testing.T) {
	t.Parallel()

	h, _, launch := homeHarness(t)

	if _, err := launch(aHomeSpec(t)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	tunnel := newServedTunnel(t)

	if err := h.p.ServeWorkspaceHome(t.Context(), theInstance, theWorkspaceID, anNFSHome(), tunnel); err == nil ||
		!strings.Contains(err.Error(), "never recorded to mount this nfs home") || tunnel.count() != 0 {
		t.Errorf("a cephfs home's fork answered %v and served %d", err, tunnel.count())
	}
}

// A NAMESPACE HANDLE THIS PROCESS REPLACES KEEPS THE TUNNEL IT CARRIES: a workspace whose
// DHCP stopped is served again on a new handle of the same namespace, where the tunnel's
// listener is still bound, and a renewal serving that tunnel asks for no second listener.
func TestAReplacedNamespaceHandleKeepsItsHomesTunnel(t *testing.T) {
	t.Parallel()

	h, ns := nfsHarness(t)
	_, launch := receiverOn(t, h)
	tunnel := newServedTunnel(t)

	if _, err := launch(anNFSHomeSpec(t, tunnel)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	// ITS DHCP STOPS, so the next keep serves it again on a handle of its own.
	held := h.p.workspaces.get(theInstance)
	held.stop()

	h.p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: theInstance, Running: true}})

	if now := h.p.workspaces.get(theInstance); now == held || now == nil {
		t.Fatal("the workspace's namespace handle was not replaced, so this proves nothing")
	}

	if err := h.p.ServeWorkspaceHome(t.Context(), theInstance, theWorkspaceID, anNFSHome(), tunnel); err != nil {
		t.Fatalf("serving the tunnel it carries answered %v", err)
	}

	ns.mu.Lock()
	listens := len(ns.homes)
	ns.mu.Unlock()

	if listens != 1 || tunnel.count() != 1 {
		t.Errorf("the namespace listened %d times and the tunnel was handed %d, want the one listener kept", listens,
			tunnel.count())
	}
}

// A HANDLE HELD AND NEVER MARKED READY (#1070's unwind) IS SERVED ONCE PROVED THE VMM'S,
// and let go once proved another's: nothing else in this process would serve it.
func TestAnUnreadyHandleIsServedOnceProvedTheVMMs(t *testing.T) {
	t.Parallel()

	h, _ := nfsHarness(t)
	_, launch := receiverOn(t, h)

	launched := newServedTunnel(t)

	if _, err := launch(anNFSHomeSpec(t, launched)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	held := h.p.workspaces.get(theInstance)
	held.ready.Store(false)

	// THE LAUNCH'S LISTENER IS LET GO FIRST, as its tunnel's close lets go of it: both would be
	// on the one port of the one gateway.
	launched.drop()

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	proved := newServedTunnel(t)

	if _, err := h.p.serveHomeLocked(t.Context(), j, res, theWorkspaceID, anNFSHome(), proved); err != nil {
		t.Fatalf("an unready handle proved the VMM's was not served: %v", err)
	}

	proved.waitServed(t)

	h.p.openNS = func(int) (netNamespace, error) { return &fakeNS{path: "/proc/66/ns/net"}, nil }

	other := newServedTunnel(t)

	if _, err := h.p.serveHomeLocked(t.Context(), j, res, theWorkspaceID, anNFSHome(), other); err == nil ||
		other.count() != 0 {
		t.Errorf("an unready handle proved another's was served: %v, %d", err, other.count())
	}

	if h.p.workspaces.get(theInstance) != nil {
		t.Error("an unready handle proved another's is still held")
	}
}

// A RECOVERY THAT PROVES THE VMM IN ANOTHER NAMESPACE TAKES THE ONE HELD FOR NOTHING:
// nothing is served or dialled through it again, whatever becomes of the recovery.
func TestAHeldHandleProvedAnotherNamespaceIsNotReady(t *testing.T) {
	t.Parallel()

	h, _ := nfsHarness(t)
	_, launch := receiverOn(t, h)

	if _, err := launch(anNFSHomeSpec(t, newServedTunnel(t))); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	held := h.p.workspaces.get(theInstance)
	held.stop()

	// THE VMM'S NAMESPACE IS ANOTHER, AND ITS RECOVERY FAILS once that is proved: its DHCP
	// cannot be served.
	h.p.openNS = func(int) (netNamespace, error) {
		return &fakeNS{path: "/proc/88/ns/net", listenErr: errors.New("address already in use")}, nil
	}

	h.p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: theInstance, Running: true}})

	if held.ready.Load() {
		t.Error("a handle proved not to be the VMM's namespace is still marked ready")
	}

	if now := h.p.workspaces.get(theInstance); now != nil {
		t.Error("a handle proved not to be the VMM's namespace is still held after its recovery failed")
	}
}

// A NAMESPACE HANDLE THAT CANNOT BE TOLD THE SAME OR ANOTHER LEAVES THE ONE HELD, which
// carries the home: a new handle without the tunnel would leave its listener bound and
// every renewal refused.
func TestAnUnreadableNamespaceHandleLeavesTheHomesTunnelHeld(t *testing.T) {
	t.Parallel()

	h, ns := nfsHarness(t)
	_, launch := receiverOn(t, h)
	tunnel := newServedTunnel(t)

	if _, err := launch(anNFSHomeSpec(t, tunnel)); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	held := h.p.workspaces.get(theInstance)
	held.stop()

	// THE HELD HANDLE'S IDENTITY CANNOT BE READ, and the VMM's new one's can: the comparison
	// of the two is what cannot be told.
	ns.mu.Lock()
	ns.idErr = errors.New("its inode could not be read")
	ns.mu.Unlock()

	h.p.openNS = func(int) (netNamespace, error) { return &fakeNS{path: ns.path}, nil }

	h.p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: theInstance, Running: true}})

	if now := h.p.workspaces.get(theInstance); now != held {
		t.Error("a handle whose namespace could not be told replaced the one that carries the home")
	}

	// NOR IS THE ONE KEPT TAKEN AS THE VMM'S, until a recovery proves it.
	if held.ready.Load() {
		t.Error("a handle no longer proved its VMM's is still marked ready")
	}
}

// A LAUNCH'S NFS HOME IS WHOLE OR REFUSED BEFORE ANYTHING IS RESTORED: carried by a
// tunnel, with no storage network; and a tunnel carries nothing but an nfs home.
func TestAnNFSHomesLaunchIsCheckedWhole(t *testing.T) {
	t.Parallel()

	noTunnel := anNFSHomeSpec(t, nil)

	withStorage := anNFSHomeSpec(t, newServedTunnel(t))

	egress, err := withStorage.Egress.WithStorage([]netip.Prefix{netip.MustParsePrefix("10.20.0.0/24")})
	if err != nil {
		t.Fatal(err)
	}

	withStorage.Egress = egress

	cephWithTunnel := aHomeSpec(t)
	cephWithTunnel.Workspace.Deliveries.HomeTunnel = newServedTunnel(t)

	noHomeWithTunnel := aCheckoutSpec(t)
	noHomeWithTunnel.Workspace.Deliveries.HomeTunnel = newServedTunnel(t)

	for name, spec := range map[string]provider.Spec{
		"an nfs home with no tunnel":         noTunnel,
		"an nfs home with a storage network": withStorage,
		"a cephfs home with a tunnel":        cephWithTunnel,
		"a tunnel with no home":              noHomeWithTunnel,
	} {
		if err := checkWorkspaceLaunch(spec); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}

	if err := checkWorkspaceLaunch(anNFSHomeSpec(t, newServedTunnel(t))); err != nil {
		t.Errorf("a whole nfs home was refused: %v", err)
	}
}

// AN NFS HOME'S IDENTITY AS A JAIL RECORDS IT IS WHAT IT REACHES, never the gateway it is
// served on: the record written before the server is filled is the home pushed after.
func TestAnNFSHomesIdentityIsWhatItReaches(t *testing.T) {
	t.Parallel()

	home := anNFSHome()
	served := anNFSHome()
	served.NFS.Server = netip.MustParseAddr("172.16.0.1")

	if mountedHomeOf(home) != mountedHomeOf(served) {
		t.Errorf("the home's identity changed when its server was filled: %q, %q", mountedHomeOf(home),
			mountedHomeOf(served))
	}

	for name, change := range map[string]func(*agentauth.NFSHome){
		"another access point": func(h *agentauth.NFSHome) { h.AccessPoint = "fsap-00000000000000000" },
		"another file system":  func(h *agentauth.NFSHome) { h.FileSystem = "fs-00000000000000000" },
		"another uid":          func(h *agentauth.NFSHome) { h.UID++ },
	} {
		other := anNFSHome()
		change(other.NFS)

		if mountedHomeOf(other) == mountedHomeOf(home) {
			t.Errorf("a home reaching %s has the same identity", name)
		}
	}

	if strings.HasPrefix(mountedHomeOf(aHome()), agentauth.HomeKindNFS+" ") {
		t.Error("a cephfs home's identity reads as an nfs one's")
	}
}

// THE NAMESPACE ADMITS AN NFS HOME ONLY ONCE THE FORK IS RELEASED, as its binding says.
func TestANamespaceAdmitsItsHomeOnlyOnceReleased(t *testing.T) {
	t.Parallel()

	b := workspacenet.Binding{Guest: "tap0", Gateway: netip.MustParsePrefix("172.16.0.1/30"),
		Resolver: netip.MustParseAddr("10.0.0.1"), Home: true}

	held := b
	held.Held = true

	released, err := workspacenet.NamespaceScript(b)
	if err != nil {
		t.Fatal(err)
	}

	heldScript, err := workspacenet.NamespaceScript(held)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(released, "dport 2049") || strings.Contains(heldScript, "dport 2049") {
		t.Errorf("a released namespace admits its home %v, and a held one %v",
			strings.Contains(released, "dport 2049"), strings.Contains(heldScript, "dport 2049"))
	}
}

// assertListenerClosed fails t unless ln, a TCP listener, is closed now, by its own state:
// setting a closed listener's deadline answers net.ErrClosed at once, before any wait, so a
// close that lands later fails it, and its Accept answers the same. An open one's deadline is
// set, and its Accept would answer the deadline's timeout or a connection.
func assertListenerClosed(t *testing.T, ln net.Listener, what string) {
	t.Helper()

	tcp, ok := ln.(*net.TCPListener)
	if !ok {
		t.Fatalf("%s is a %T, not the TCP listener this check reads", what, ln)
	}

	// CLOSED NOW, not within the deadline: a close the call under test left for later
	// would otherwise land during Accept's wait and answer the same.
	if err := tcp.SetDeadline(time.Now().Add(200 * time.Millisecond)); !errors.Is(err, net.ErrClosed) {
		t.Errorf("%s is not closed: setting its deadline answered %v", what, err)

		return
	}

	c, err := tcp.Accept()
	if c != nil {
		_ = c.Close()
	}

	if !errors.Is(err, net.ErrClosed) {
		t.Errorf("%s is not closed: its Accept answered %v", what, err)
	}
}

// A LAUNCH ASKED AGAIN PROVES THE VMM IN THE NAMESPACE IT HOLDS, READY OR NOT (#1275): one
// whose VMM is proved in another is pushed no home, on either side of its checkout's mark,
// and the stale handle is let go, so the next recovery holds the VMM's own and the launch
// asked once more serves its home there.
func TestALaunchAskedAgainServesNoHomeInAStaleNamespace(t *testing.T) {
	t.Parallel()

	for name, marked := range map[string]bool{"its checkout marked": true, "its checkout not marked": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _ := nfsHarness(t)
			r, launch := receiverOn(t, h)
			tunnel := newServedTunnel(t)

			if _, err := launch(anNFSHomeSpec(t, tunnel)); err != nil {
				t.Fatalf("LaunchWorkspace: %v", err)
			}

			if !marked {
				j := h.p.jailFor(theInstance)

				res, err := resourcesOf(j)
				if err != nil {
					t.Fatal(err)
				}

				res.CheckoutMarked = false

				if err := h.p.writeResources(j, res); err != nil {
					t.Fatal(err)
				}
			}

			held := h.p.workspaces.get(theInstance)
			if held == nil || !held.ready.Load() {
				t.Fatal("the launch left no handle marked ready, so this proves nothing")
			}

			r.mu.Lock()
			pushed := len(r.homes)
			r.mu.Unlock()

			own := &fakeNS{path: "/proc/99/ns/net"}
			h.vmmIn(own)

			credentials := 0
			spec := anNFSHomeSpec(t, tunnel)
			spec.Workspace.Deliveries.HomeServed = func() error { credentials++; return nil }

			if _, err := launch(spec); !errors.Is(err, errHomeUnanswered) || !errors.Is(err, errOtherNamespace) {
				t.Fatalf("a launch asked again over a stale namespace answered %v, want its home unanswered", err)
			}

			r.mu.Lock()
			again := len(r.homes)
			r.mu.Unlock()

			if again != pushed || credentials != 0 || tunnel.count() != 1 {
				t.Errorf("the guest was pushed %d more homes, its tunnel given %d credentials and served %d more, "+
					"want none", again-pushed, credentials, tunnel.count()-1)
			}

			if h.p.workspaces.get(theInstance) != nil {
				t.Error("the stale handle is still held")
			}

			h.p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: theInstance, Running: true}})

			if _, err := launch(spec); err != nil {
				t.Fatalf("the launch asked once more: %v", err)
			}

			own.mu.Lock()
			listens := len(own.homes)
			own.mu.Unlock()

			if listens != 1 || credentials != 1 {
				t.Errorf("the VMM's own namespace listened %d times and the tunnel was given %d credentials, want "+
					"one of each", listens, credentials)
			}
		})
	}
}

// A START'S CREDENTIAL IS GIVEN ONCE ITS TUNNEL IS SERVED AND BEFORE ITS HOME IS PUSHED, so
// the guest mounts under it; one refused is a home not answered, with nothing pushed; and a
// start asked again and refused gives none.
func TestAStartsHomeCredentialIsGivenBetweenServingAndPushing(t *testing.T) {
	t.Parallel()

	h, _ := nfsHarness(t)
	r, launch := receiverOn(t, h)
	tunnel := newServedTunnel(t)

	pushed := func() int {
		r.mu.Lock()
		defer r.mu.Unlock()

		return len(r.homes)
	}

	expired := errors.New("the home's credential expired before it was given")
	spec := anNFSHomeSpec(t, tunnel)
	spec.Workspace.Deliveries.HomeServed = func() error { return expired }

	if _, err := launch(spec); !errors.Is(err, errHomeUnanswered) || !errors.Is(err, expired) {
		t.Fatalf("a start whose credential was refused answered %v, want its home unanswered", err)
	}

	if pushed() != 0 {
		t.Fatal("a home was pushed under a credential that was refused")
	}

	given := 0
	spec.Workspace.Deliveries.HomeServed = func() error {
		given++

		if tunnel.count() != 1 || pushed() != 0 {
			t.Errorf("the credential was given with the tunnel served %d times and %d homes pushed, want 1 and 0",
				tunnel.count(), pushed())
		}

		return nil
	}

	if _, err := launch(spec); err != nil {
		t.Fatalf("the start asked again: %v", err)
	}

	if given != 1 || pushed() != 1 {
		t.Fatalf("the credential was given %d times and %d homes pushed, want one of each", given, pushed())
	}

	another := anNFSHomeSpec(t, tunnel)
	another.Workspace.WorkspaceID = strings.Repeat("e", 32)
	another.Workspace.Volume = "workspace-" + another.Workspace.WorkspaceID
	another.Workspace.Deliveries.HomeServed = func() error { given++; return nil }

	if _, err := launch(another); !errors.Is(err, errNotThisWorkspace) {
		t.Fatalf("a start of another workspace over it answered %v, want it refused", err)
	}

	if given != 1 {
		t.Error("a start its backend refused gave the running guest's tunnel its credential")
	}
}
