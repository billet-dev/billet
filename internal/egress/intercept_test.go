package egress

import (
	"context"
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
	Refused  []netip.Prefix
}

func (r *recordingInterceptor) Serve(_ context.Context, key string, hosts []string, upstream netip.AddrPort,
	refused []netip.Prefix, l net.Listener,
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
	f := newFakeNft()
	h := aHost(t, f, WithInterceptor(icpt))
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
		g.Upstream != netip.MustParseAddrPort("127.0.0.1:5353") ||
		!slices.Contains(g.Refused, netip.MustParsePrefix("198.51.100.0/24")) ||
		!slices.Contains(g.Refused, netip.MustParsePrefix("10.0.0.0/8")) {
		t.Errorf("the interceptor was held to %+v, want the guest's list, upstream and refusals", g)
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
