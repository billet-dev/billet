package firecracker

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/provider"
)

// probeOrigin is a TLS origin answering status to the probe's POST, recording the bodies it took.
type probeOrigin struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies []string
	status int
	hang   chan struct{}
}

func newProbeOrigin(t *testing.T, status int) *probeOrigin {
	t.Helper()

	o := &probeOrigin{status: status}
	o.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body) //nolint:errcheck // what the origin took is the test's

		o.mu.Lock()
		o.bodies = append(o.bodies, r.Method+" "+r.URL.Path+" "+string(body))
		status, hang := o.status, o.hang
		o.mu.Unlock()

		if hang != nil {
			select {
			case <-hang:
			case <-r.Context().Done():
			}
		}

		if status == http.StatusFound {
			w.Header().Set("Location", "https://example.com/elsewhere")
		}

		w.WriteHeader(status)
	}))
	t.Cleanup(o.srv.Close)

	return o
}

// probeTo is a probe of the origin under the name its certificate holds, and what reaches it: a
// resolver answering the origin's address for that name, a dial recording what it was asked, and
// the origin's certificate as the roots.
func (o *probeOrigin) probeTo(t *testing.T) (*provider.EgressProbe,
	func(context.Context, string, string) ([]netip.Addr, error),
	func(context.Context, netip.AddrPort) (net.Conn, error), *x509.CertPool, *[]netip.AddrPort,
) {
	t.Helper()

	u, err := url.Parse(o.srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	at, err := netip.ParseAddrPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}

	probe := &provider.EgressProbe{URL: "https://example.com:" + u.Port() + "/browser/egress-probe",
		Probe: provider.NewProbeSecret("the-probe")}

	resolve := func(_ context.Context, network, host string) ([]netip.Addr, error) {
		if network != "ip4" || host != "example.com" {
			return nil, errors.New("asked another name")
		}

		return []netip.Addr{at.Addr()}, nil
	}

	var dialled []netip.AddrPort

	var mu sync.Mutex

	dial := func(ctx context.Context, to netip.AddrPort) (net.Conn, error) {
		mu.Lock()
		dialled = append(dialled, to)
		mu.Unlock()

		return (&net.Dialer{}).DialContext(ctx, "tcp4", to.String())
	}

	roots := x509.NewCertPool()
	roots.AddCert(o.srv.Certificate())

	return probe, resolve, dial, roots, &dialled
}

// admitAll admits every address: the tests' origin is on loopback, which probeAdmits refuses.
func admitAll(netip.Addr) error { return nil }

// THE PROBE IS MADE WHERE ITS SESSION'S TRAFFIC WILL GO, AND BEFORE ANYTHING REFUSES IT (#1565): in
// the network's ordered steps after the namespace is routed out through the host and before the
// guest's list is put on the veth (which would refuse the edge for a listed session) or the guest's
// tap is made. Read from the source, as the order of the steps is what no fake host observes.
func TestTheProbeIsMadeAfterTheRouteAndBeforeTheList(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("workspace.go")
	if err != nil {
		t.Fatal(err)
	}

	body := string(src)
	route := strings.Index(body, `{"route the namespace through the host", `)
	probe := strings.Index(body, `{"measure a browser session's egress", `)
	list := strings.Index(body, `{"put the guest's list on the veth", `)
	tap := strings.Index(body, `{"make the guest's tap", `)

	if route < 0 || probe < 0 || list < 0 || tap < 0 || strings.Count(body, "p.probeEgress(ctx, spec, w.ns)") != 1 {
		t.Fatalf("the network's steps are not as this test reads them: route %d, probe %d, list %d, tap %d",
			route, probe, list, tap)
	}

	if route >= probe || probe >= list || probe >= tap {
		t.Errorf("the probe is step %d, want after the route (%d) and before the list (%d) and the tap (%d)", probe,
			route, list, tap)
	}

	// AND IT IS IN THAT STEP, its answer the step's: nil but for a strict session's refusal
	// (TestAStrictSessionsProbeRefusesItsLaunch), which fails the launch before its list or its guest.
	step := body[probe:list]
	if !strings.Contains(step, "return p.probeEgress(ctx, spec, w.ns)") {
		t.Errorf("the probe's step is %q, want the probe made and its answer the step's", step)
	}
}

// recordingNS is a namespace whose Dial dials for real, recording each address asked: what a
// session's namespace's Dial does, on the test's own network.
type recordingNS struct {
	*fakeNS

	mu     sync.Mutex
	dialed []netip.AddrPort
}

func (n *recordingNS) Dial(ctx context.Context, to netip.AddrPort) (net.Conn, error) {
	n.mu.Lock()
	n.dialed = append(n.dialed, to)
	n.mu.Unlock()

	return (&net.Dialer{}).DialContext(ctx, "tcp4", to.String())
}

// A SESSION'S PROBE IS MADE THROUGH ITS NAMESPACE, BOUNDED, AND HELD TO WHAT THE HOST ADMITS
// (#1565): probeEgress dials through the namespace it is given, never the host's own, gives up at
// provider.EgressProbeWithin whatever its edge does, and never dials an address probeAdmits refuses
// (here, loopback, which is not public).
func TestProbeEgressDialsThroughTheSessionsNamespaceWithinItsBound(t *testing.T) {
	t.Parallel()

	o := newProbeOrigin(t, http.StatusNoContent)
	probe, resolve, _, roots, _ := o.probeTo(t)

	p := &Provider{log: slog.New(slog.DiscardHandler), probeResolve: resolve, probeRoots: roots,
		probeAdmit: admitAll}
	spec := provider.Spec{Browser: &provider.BrowserSpec{SessionID: "s1", EgressProbe: probe}}

	ns := &recordingNS{fakeNS: &fakeNS{}}
	if err := p.probeEgress(t.Context(), spec, ns); err != nil {
		t.Fatalf("a probe that is not strict answered %v", err)
	}

	o.mu.Lock()
	taken := len(o.bodies)
	o.mu.Unlock()

	if len(ns.dialed) != 1 || taken != 1 {
		t.Fatalf("the probe dialled %v through the namespace and the edge took %d", ns.dialed, taken)
	}

	// THE PROBE'S OWN BOUND: an edge that never answers holds the start no longer.
	hang := make(chan struct{})

	o.mu.Lock()
	o.hang = hang
	o.mu.Unlock()

	t.Cleanup(func() { close(hang) })

	done := make(chan struct{})
	began := time.Now()

	go func() {
		if err := p.probeEgress(t.Context(), spec, ns); err != nil {
			t.Errorf("a probe that is not strict, unanswered, answered %v", err)
		}

		close(done)
	}()

	select {
	case <-done:
		if took := time.Since(began); took < provider.EgressProbeWithin/2 {
			t.Errorf("a probe to an edge that never answered returned in %s, before its bound", took)
		}
	case <-time.After(provider.EgressProbeWithin + 10*time.Second):
		t.Fatal("a probe to an edge that never answered outlived its bound")
	}

	// PROBEADMITS REFUSES LOOPBACK, which is no public address: nothing is dialled.
	strict := &Provider{log: slog.New(slog.DiscardHandler), probeResolve: resolve, probeRoots: roots}
	quiet := &recordingNS{fakeNS: &fakeNS{}}
	if err := strict.probeEgress(t.Context(), spec, quiet); err != nil {
		t.Errorf("a probe that is not strict, never dialled, answered %v", err)
	}

	if len(quiet.dialed) != 0 {
		t.Errorf("a probe to a loopback edge dialled %v", quiet.dialed)
	}
}

// AN EDGE THE HOST KEEPS SESSIONS FROM IS NEVER ADMITTED (#1565): an address that is not public, one
// on a network the host is on (its own addresses among them, as egress.Host.OnLink answers them), and
// any when the host's networks cannot be read; a public address off them is admitted.
func TestAnEdgeTheHostKeepsSessionsFromIsNeverAdmitted(t *testing.T) {
	t.Parallel()

	public := netip.MustParseAddr("9.9.9.9")
	onLink := func() ([]netip.Prefix, error) {
		return []netip.Prefix{netip.MustParsePrefix("1.2.3.0/24"), netip.MustParsePrefix("5.6.7.8/32")}, nil
	}

	if err := admitProbeAddress(public, onLink); err != nil {
		t.Errorf("a public address off the host's networks was refused: %v", err)
	}

	for raw, read := range map[string]func() ([]netip.Prefix, error){
		"10.0.0.1":    onLink,
		"192.0.2.1":   onLink,
		"1.2.3.4":     onLink,
		"5.6.7.8":     onLink,
		"9.9.9.9":     func() ([]netip.Prefix, error) { return nil, errors.New("unread") },
		"2600::1":     onLink,
		"127.0.0.1":   nil,
		"100.64.0.10": nil,
	} {
		if err := admitProbeAddress(netip.MustParseAddr(raw), read); err == nil {
			t.Errorf("%s was admitted", raw)
		}
	}

	if err := admitProbeAddress(public, nil); err != nil {
		t.Errorf("a public address on a host reading no networks was refused: %v", err)
	}
}

// A STRICT SESSION'S PROBE REFUSES ITS LAUNCH UNLESS THE EDGE RECORDED IT MATCHING ITS PIN (#1565): 204
// passes; the edge's 409 is a mismatch; a 404, an edge the host refuses or none to present is
// unmeasured; and a launch its caller ended answers that end, never a refusal.
func TestAStrictSessionsProbeRefusesItsLaunch(t *testing.T) {
	t.Parallel()

	for status, want := range map[int]string{
		http.StatusNoContent: "",
		http.StatusConflict:  provider.EgressMismatch,
		http.StatusNotFound:  provider.EgressUnmeasured,
	} {
		o := newProbeOrigin(t, status)
		probe, resolve, _, roots, _ := o.probeTo(t)

		p := &Provider{log: slog.New(slog.DiscardHandler), probeResolve: resolve, probeRoots: roots,
			probeAdmit: admitAll}
		spec := provider.Spec{Browser: &provider.BrowserSpec{SessionID: "s1", EgressProbe: probe, StrictEgress: true}}

		err := p.probeEgress(t.Context(), spec, &recordingNS{fakeNS: &fakeNS{}})

		refusal, refused := errors.AsType[*provider.EgressRefusal](err)
		switch {
		case want == "" && err != nil:
			t.Errorf("a strict probe answered %d refused its launch: %v", status, err)
		case want != "" && (!refused || refusal.Reason != want):
			t.Errorf("a strict probe answered %d answered %v; want refused %s", status, err, want)
		}

		// NOT STRICT, the same answer refuses nothing.
		spec.Browser.StrictEgress = false
		if err := p.probeEgress(t.Context(), spec, &recordingNS{fakeNS: &fakeNS{}}); err != nil {
			t.Errorf("a probe that is not strict, answered %d, answered %v", status, err)
		}

		// AN EDGE THE HOST REFUSES IS UNMEASURED.
		if status == http.StatusNoContent {
			strict := &Provider{log: slog.New(slog.DiscardHandler), probeResolve: resolve, probeRoots: roots}
			spec.Browser.StrictEgress = true

			err := strict.probeEgress(t.Context(), spec, &recordingNS{fakeNS: &fakeNS{}})
			if r, ok := errors.AsType[*provider.EgressRefusal](err); !ok || r.Reason != provider.EgressUnmeasured {
				t.Errorf("a strict probe to an edge the host refuses answered %v; want unmeasured", err)
			}

			// ITS CALLER ENDED: that end, never a refusal.
			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			if err := p.probeEgress(ctx, spec, &recordingNS{fakeNS: &fakeNS{}}); !errors.Is(err, context.Canceled) {
				t.Errorf("a strict probe whose launch was ended answered %v; want context.Canceled", err)
			}
		}
	}

	// NONE TO PRESENT: unmeasured.
	p := &Provider{log: slog.New(slog.DiscardHandler)}
	spec := provider.Spec{Browser: &provider.BrowserSpec{SessionID: "s1", StrictEgress: true}}

	if r, ok := errors.AsType[*provider.EgressRefusal](p.probeEgress(t.Context(), spec,
		&recordingNS{fakeNS: &fakeNS{}})); !ok || r.Reason != provider.EgressUnmeasured {
		t.Error("a strict session with no probe to present was not refused unmeasured")
	}
}
