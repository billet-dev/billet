package firecracker

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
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

// A SESSION'S PROBE IS PRESENTED AT ITS EDGE (#1565): its body the probe alone, POSTed to the
// route its URL names, dialled at the address the name resolved to through the dial it is given
// (the session's namespace's), over TLS verified for the name; a 204 is its one success.
func TestAProbeIsPresentedAtItsEdgeThroughTheDialGiven(t *testing.T) {
	t.Parallel()

	o := newProbeOrigin(t, http.StatusNoContent)
	probe, resolve, dial, roots, dialled := o.probeTo(t)

	if err := sendEgressProbe(t.Context(), probe, resolve, dial, roots); err != nil {
		t.Fatalf("a probe the edge took: %v", err)
	}

	o.mu.Lock()
	bodies := o.bodies
	o.mu.Unlock()

	if len(bodies) != 1 || bodies[0] != "POST /browser/egress-probe the-probe" {
		t.Errorf("the edge took %q", bodies)
	}

	u, _ := url.Parse(o.srv.URL) //nolint:errcheck // parsed above

	if len(*dialled) != 1 || (*dialled)[0].String() != u.Host {
		t.Errorf("the dial was asked %v, want the origin's address once", *dialled)
	}
}

// A PROBE THE EDGE DID NOT TAKE IS AN ERROR, never followed elsewhere: a redirect, a refusal, a
// certificate not for its name, a name with no IPv4 address, or a URL that is no https one.
func TestAProbeTheEdgeDidNotTakeIsAnError(t *testing.T) {
	t.Parallel()

	for _, status := range []int{http.StatusFound, http.StatusNotFound, http.StatusOK} {
		o := newProbeOrigin(t, status)
		probe, resolve, dial, roots, _ := o.probeTo(t)

		if err := sendEgressProbe(t.Context(), probe, resolve, dial, roots); !errors.Is(err, errProbeAnswer) {
			t.Errorf("an edge answering %d: %v, want errProbeAnswer", status, err)
		}

		o.mu.Lock()
		n := len(o.bodies)
		o.mu.Unlock()

		if n != 1 {
			t.Errorf("an edge answering %d was asked %d times: a redirect was followed", status, n)
		}
	}

	o := newProbeOrigin(t, http.StatusNoContent)
	probe, resolve, dial, _, _ := o.probeTo(t)

	if err := sendEgressProbe(t.Context(), probe, resolve, dial, x509.NewCertPool()); err == nil {
		t.Error("a certificate no root vouches for was taken")
	}

	sixOnly := func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("2001:db8::1")}, nil
	}

	if err := sendEgressProbe(t.Context(), probe, sixOnly, dial, nil); err == nil {
		t.Error("a name with no IPv4 address was dialled")
	}

	// A URL THAT IS NO HTTPS ONE TO A HOST, AND A PROBE WITH NO SECRET, DIAL NOTHING.
	u, _ := url.Parse(o.srv.URL) //nolint:errcheck // parsed by probeTo

	quiet, resolve, dial, _, dialled := o.probeTo(t)

	for _, bad := range []*provider.EgressProbe{
		{URL: "http://example.com:" + u.Port() + "/browser/egress-probe", Probe: quiet.Probe},
		{URL: "https://u:p@example.com:" + u.Port() + "/x", Probe: quiet.Probe},
		{URL: "https:///x", Probe: quiet.Probe},
		{URL: quiet.URL},
		nil,
	} {
		if err := sendEgressProbe(t.Context(), bad, resolve, dial, nil); err == nil {
			t.Errorf("the probe %+v was presented", bad)
		}
	}

	if len(*dialled) != 0 {
		t.Errorf("a probe that is no usable one dialled %v", *dialled)
	}
}

// A PROBE IS BOUNDED BY ITS CONTEXT: an edge that never answers holds it no longer.
func TestAProbeIsBoundedByItsContext(t *testing.T) {
	t.Parallel()

	o := newProbeOrigin(t, http.StatusNoContent)
	hang := make(chan struct{})

	o.mu.Lock()
	o.hang = hang
	o.mu.Unlock()

	t.Cleanup(func() { close(hang) })

	probe, resolve, dial, roots, _ := o.probeTo(t)

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	answered := make(chan error, 1)

	go func() { answered <- sendEgressProbe(ctx, probe, resolve, dial, roots) }()

	select {
	case err := <-answered:
		if err == nil {
			t.Error("an edge that never answered was taken as recording the probe")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a probe outlived its context")
	}
}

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

	// AND IT IS IN THAT STEP, never an error the launch fails on.
	step := body[probe:list]
	if !strings.Contains(step, "p.probeEgress(ctx, spec, w.ns)") || !strings.Contains(step, "return nil") {
		t.Errorf("the probe's step is %q, want the probe made and nil answered", step)
	}
}
