package egress

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// recordingInterceptor serves an intercept listener by recording the guest it was asked to hold
// it to, and closing it once stopped.
type recordingInterceptor struct {
	mu      sync.Mutex
	served  []interceptedGuest
	ports   []uint16
	stopped int
}

// interceptedGuest is what an interceptor was asked to hold a guest to.
type interceptedGuest struct {
	Key      string
	Hosts    []string
	Upstream netip.AddrPort
	Refused  func(netip.Addr) bool
}

func (r *recordingInterceptor) Serve(_ context.Context, key string, hosts []string, upstream netip.AddrPort,
	refused func(netip.Addr) bool, l net.Listener,
) func() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.served = append(r.served, interceptedGuest{Key: key, Hosts: hosts, Upstream: upstream, Refused: refused})

	if a, ok := l.Addr().(*net.TCPAddr); ok {
		r.ports = append(r.ports, a.AddrPort().Port())
	}

	return func() {
		_ = l.Close()

		r.mu.Lock()
		r.stopped++
		r.mu.Unlock()
	}
}

// A LISTED BROWSER GUEST'S TCP GOES TO ITS GATEWAY, NAMED BY ITS HOST (#1641): its admitted TCP is
// marked as its DNS is and redirected, in its own redirect chain, to the port its interceptor is
// served on, its connection stamped with its owner; that interceptor is held to its list, the
// resolver its names were answered by, and what its rules refuse whatever its list; and its detach
// stops it.
func TestAListedBrowserGuestsTCPGoesToItsGateway(t *testing.T) {
	t.Parallel()

	icpt := &recordingInterceptor{}
	locals := &mutableLocals{}
	locals.set("10.9.0.5/24")

	f := newFakeNft()
	h := aHost(t, f, WithInterceptor(icpt))
	h.locals = locals.read
	h.Prepare(t.Context())

	if err := h.Ready(); err != nil {
		t.Fatal(err)
	}

	policy, err := mustHosts(t, "example.com").WithDeny([]netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")})
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Attach(t.Context(), aWorkspace(), policy); err != nil {
		t.Fatal(err)
	}

	icpt.mu.Lock()
	served, ports := slices.Clone(icpt.served), slices.Clone(icpt.ports)
	icpt.mu.Unlock()

	if len(served) != 1 || len(ports) != 1 {
		t.Fatalf("the interceptor was served %d times, want once", len(served))
	}

	g := served[0]
	if g.Key != guestKey || !slices.Equal(g.Hosts, []string{"example.com"}) ||
		g.Upstream != netip.MustParseAddrPort("127.0.0.1:5353") {
		t.Errorf("the interceptor was held to %+v, want the guest's list and upstream", g)
	}

	// ITS REFUSALS ARE ITS RULES', and asked live: the deny list and the internal ranges, and a public
	// network the host is on once a sweep finds the host there.
	for _, a := range []string{"198.51.100.7", "10.1.2.3"} {
		if !g.Refused(netip.MustParseAddr(a)) {
			t.Errorf("the guest's gateway is not refused %s", a)
		}
	}

	if g.Refused(netip.MustParseAddr("45.12.7.140")) {
		t.Fatal("the guest's gateway is refused a public address before the host is on its network")
	}

	// ITS RULES HELD AS WRITTEN, so a sweep judges only whether the host's networks moved.
	local, err := h.networks()
	if err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.tableListing = workspaceListing(h.live[guestKey].binding(local))
	f.mu.Unlock()

	locals.set("10.9.0.5/24", "45.12.7.130/26")
	h.verify(t.Context())

	if !g.Refused(netip.MustParseAddr("45.12.7.140")) {
		t.Error("the guest's gateway is not refused a network the host joined, once a sweep rewrote its rules")
	}

	// CLOSED, ITS GATEWAY REFUSES ALL: what its rules refused is what the close found does not hold.
	if g.Refused(netip.MustParseAddr("9.9.9.9")) {
		t.Fatal("the guest's gateway is refused a public address while its rules hold")
	}

	h.closeLive(t.Context(), h.live[guestKey], errors.New("its rules cannot be proved"), false)

	if !g.Refused(netip.MustParseAddr("9.9.9.9")) {
		t.Error("a closed guest's gateway is not refused a public address")
	}

	script := scriptWith(t, f, "job_"+guestKey)

	mark := regexp.MustCompile(`ip daddr @allow_` + guestKey + ` meta l4proto tcp meta mark set (0x[0-9a-f]+) accept`).
		FindStringSubmatch(script)
	if mark == nil {
		t.Fatalf("the guest's admitted TCP is not marked for its redirect:\n%s", script)
	}

	redirect := fmt.Sprintf("add rule ip billet_egress_nat dns_%s tcp dport != 53 ct mark set %s redirect to :%d",
		guestKey, mark[1], ports[0])
	if !strings.Contains(script, redirect) {
		t.Errorf("the guest's TCP is not redirected to its interceptor's port %s:\n%s", strconv.Itoa(int(ports[0])), script)
	}

	h.Detach(t.Context(), guestKey)

	icpt.mu.Lock()
	stopped := icpt.stopped
	icpt.mu.Unlock()

	if stopped != 1 {
		t.Errorf("the detached guest's interceptor was stopped %d times, want once", stopped)
	}
}

// A HOST THAT SERVES NO GATEWAY ATTACHES NO LISTED BROWSER GUEST (#1641): its list would hold only by
// the address a connection was opened to.
func TestAHostThatServesNoGatewayAttachesNoListedBrowserGuest(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := aHost(t, f)
	h.intercept = nil
	h.Prepare(t.Context())

	if err := h.Ready(); err != nil {
		t.Fatal(err)
	}

	if err := h.Attach(t.Context(), aWorkspace(), mustHosts(t, "example.com")); err == nil ||
		!strings.Contains(err.Error(), "serves no gateway") {
		t.Errorf("a listed browser guest on a host with no gateway: %v, want refused", err)
	}
}

// A RESTORED LISTED BROWSER GUEST'S GATEWAY IS SERVED AGAIN (#1641): the node's next process, from
// the guest's record, binds it a new listener, serves its interceptor again with its list, and
// redirects its TCP to that new listener's port.
func TestARestoredListedBrowserGuestsGatewayIsServedAgain(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	f.routedGuests = `{"nftables":[{"map":{"elem":[["bw-7",{"jump":{"target":"job_` + guestKey + `"}}]]}}]}`
	f.jobs = `{"nftables":[{"map":{"elem":[[2984706057,{"jump":{"target":"dns_` + guestKey + `"}}]]}}]}`

	next := &recordingInterceptor{}
	h := aHost(t, f, WithInterceptor(next))
	keepFile(t, h, aWorkspace(), mustHosts(t, "example.com"))
	h.Prepare(t.Context())

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || a.fwd == nil || a.fwd.icptL == nil {
		t.Fatalf("the listed browser guest was not served again with a gateway: %+v", a)
	}

	next.mu.Lock()
	served, ports := slices.Clone(next.served), slices.Clone(next.ports)
	next.mu.Unlock()

	if len(served) != 1 || !slices.Equal(served[0].Hosts, []string{"example.com"}) || len(ports) != 1 {
		t.Fatalf("the restored guest's interceptor was served %+v, want once with its list", served)
	}

	script := scriptWith(t, f, "add chain inet billet_egress_routed job_"+guestKey)
	if !strings.Contains(script, fmt.Sprintf("redirect to :%d", ports[0])) {
		t.Errorf("the restored guest's TCP is not redirected to its new listener's port %d:\n%s", ports[0], script)
	}

	// ITS REFUSALS ARE ITS RESTORED RULES': the internal ranges refused, and a public address not,
	// which a gateway with none written would refuse too.
	if !served[0].Refused(netip.MustParseAddr("10.1.2.3")) || served[0].Refused(netip.MustParseAddr("9.9.9.9")) {
		t.Error("the restored guest's gateway is not held to its restored rules' refusals")
	}
}

// A LIST WITH NO GATEWAY'S PORT IS NO BINDING (#1641): rules written from it would hold its TCP by
// address alone, so a binding of a listed browser guest whose forwarder bound no intercept listener
// carries the refusal install refuses on.
func TestAListWithNoGatewaysPortIsNoBinding(t *testing.T) {
	t.Parallel()

	p := mustHosts(t, "example.com")
	a := &attached{Attachment: aWorkspace(), listed: true, policy: p, gateway: aWorkspace().Gateway,
		mark: markBase | 1, fwd: &forwarder{port: 53}}

	if b := a.binding(hostNets{}); !errors.Is(b.err, errNoInterceptor) {
		t.Errorf("a list's binding with no gateway's port carries %v, want errNoInterceptor", b.err)
	}

	a.fwd.icptPort = 4242

	if b := a.binding(hostNets{}); errors.Is(b.err, errNoInterceptor) {
		t.Error("a list's binding with its gateway's port is refused as having none")
	}
}

// A GATEWAY REFUSES WHAT EITHER RULES REFUSE WHILE ITS GUEST'S ARE UNKNOWN (#1641): a write of its
// rules that nft failed may or may not be in force, so until one succeeds its gateway refuses what the
// old rules and the new both refuse, a public address neither names still carried; and the next
// write that succeeds holds it to that write's alone.
func TestAGatewayRefusesWhatEitherRulesRefuseWhileItsGuestsAreUnknown(t *testing.T) {
	t.Parallel()

	icpt := &recordingInterceptor{}
	locals := &mutableLocals{}
	locals.set("10.9.0.5/24")

	f := newFakeNft()
	h := aHost(t, f, WithInterceptor(icpt))
	h.locals = locals.read
	h.Prepare(t.Context())

	if err := h.Attach(t.Context(), aWorkspace(), mustHosts(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	local, err := h.networks()
	if err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.tableListing = workspaceListing(h.live[guestKey].binding(local))
	f.mu.Unlock()

	icpt.mu.Lock()
	g := icpt.served[0]
	icpt.mu.Unlock()

	if g.Refused(netip.MustParseAddr("9.9.9.9")) {
		t.Fatal("the guest's gateway is refused a public address while its rules hold")
	}

	// ITS NEXT WRITE FAILS, after the host joined a network.
	f.mu.Lock()
	f.refuse = func(script string, _ []string) error {
		if strings.Contains(script, "job_"+guestKey) {
			return errors.New("nft: the kernel said nothing")
		}

		return nil
	}
	f.mu.Unlock()

	locals.set("10.9.0.5/24", "45.12.7.130/26")
	h.verify(t.Context())

	if !g.Refused(netip.MustParseAddr("45.12.7.140")) {
		t.Error("the guest's gateway is not refused the network its unknown rules would refuse")
	}

	if g.Refused(netip.MustParseAddr("9.9.9.9")) {
		t.Error("the guest's gateway is refused a public address neither rules name while their write is unknown")
	}

	// THE NEXT WRITE SUCCEEDS, and holds it to that write's refusals.
	f.mu.Lock()
	f.refuse = nil
	f.mu.Unlock()

	locals.set("10.9.0.5/24", "45.12.7.130/26", "45.13.0.5/24")
	h.verify(t.Context())

	if !g.Refused(netip.MustParseAddr("45.13.0.9")) || !g.Refused(netip.MustParseAddr("45.12.7.140")) ||
		g.Refused(netip.MustParseAddr("9.9.9.9")) {
		t.Error("after a write succeeded the guest's gateway is not held to that write's refusals")
	}
}
