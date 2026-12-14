package browsergateway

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
	"sync"
	"testing"
)

// nameResolver answers addr for one name, fully qualified, recording what it was asked.
type nameResolver struct {
	mu    sync.Mutex
	name  string
	addr  netip.Addr
	asked []string
}

func (r *nameResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.asked = append(r.asked, host)
	if host != r.name {
		return nil, errors.New("no such name")
	}

	return []netip.Addr{r.addr}, nil
}

// THE GATEWAY PRESENTS A SESSION'S PROBE THROUGH ITS OWN RESOLVER, RULE AND DIAL (#1565): the edge's
// name asked of the gateway's resolvers fully qualified, its address held to what every session may
// reach, and dialled as the gateway dials an origin; an address no session reaches is never dialled.
func TestTheGatewayPresentsAProbeThroughItsOwnRuleAndDial(t *testing.T) {
	t.Parallel()

	var (
		mu     sync.Mutex
		bodies []string
	)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body) //nolint:errcheck // what the edge took is the test's

		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()

		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	at := netip.MustParseAddrPort(u.Host)
	res := &nameResolver{name: "example.com.", addr: at.Addr()}

	g, err := New(Config{Registry: NewRegistry(), Resolver: res, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}

	g.probeRoots = x509.NewCertPool()
	g.probeRoots.AddCert(srv.Certificate())

	var dialled []string

	g.dial = func(ctx context.Context, address string) (net.Conn, error) {
		mu.Lock()
		dialled = append(dialled, address)
		mu.Unlock()

		return (&net.Dialer{}).DialContext(ctx, "tcp", address)
	}

	probeURL := "https://example.com:" + u.Port() + "/browser/egress-probe"

	// LOOPBACK IS NO ADDRESS A SESSION REACHES: refused, never dialled.
	if err := g.ProbeEgress(t.Context(), probeURL, "the-probe"); err == nil || len(dialled) != 0 {
		t.Fatalf("a probe to an edge on loopback answered %v and dialled %v", err, dialled)
	}

	g.reachable = func(netip.Addr) bool { return true }

	if err := g.ProbeEgress(t.Context(), probeURL, "the-probe"); err != nil {
		t.Fatalf("a probe the gateway may reach: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	if len(bodies) != 1 || bodies[0] != "the-probe" || len(dialled) != 1 || dialled[0] != at.String() {
		t.Errorf("the edge took %q through %q", bodies, dialled)
	}

	res.mu.Lock()
	defer res.mu.Unlock()

	for _, asked := range res.asked {
		if asked != "example.com." {
			t.Errorf("the resolver was asked %q, want the name fully qualified", asked)
		}
	}
}
