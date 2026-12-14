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
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/billet-dev/billet/internal/egressprobe"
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

func (r *nameResolver) answer(a netip.Addr) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.addr = a
}

// THE GATEWAY'S PROBE ALONE REACHES THE EDGE ITS DENY NAMES, AT ITS CONFIGURED ROUTE ALONE (#1565):
// a session still cannot reach the edge, by its name or its address; the probe at exactly the
// configured origin and the probe's path reaches it, by POST, through the gateway's own resolver
// (fully qualified) and dial; a probe at anything else, at an address this host holds, at one that
// is not public, or of a gateway configured with no edge dials nothing; and nothing the edge
// answered is in what the gateway says.
func TestTheGatewaysProbeAloneReachesTheDeniedEdge(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		took     []string
		dialled  []string
		failWith atomic.Bool
	)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body) //nolint:errcheck // what the edge took is the test's

		mu.Lock()
		took = append(took, r.Method+" "+r.URL.RequestURI()+" "+string(b))
		mu.Unlock()

		if failWith.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "the-edges-own-words") //nolint:errcheck // the answer is the test's

			return
		}

		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	edge := netip.MustParseAddr("9.9.9.9")
	res := &nameResolver{name: "example.com.", addr: edge}

	var held atomic.Bool

	origin := "https://example.com:" + u.Port()
	cfg := Config{Registry: NewRegistry(), Resolver: res, Log: slog.New(slog.DiscardHandler),
		Deny: []netip.Prefix{netip.PrefixFrom(edge, 32)}, Held: func(a netip.Addr) bool { return held.Load() && a == edge },
		ProbeOrigin: origin}

	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	g.probeRoots = x509.NewCertPool()
	g.probeRoots.AddCert(srv.Certificate())

	// EVERY ADDRESS IS REACHED AT THE TEST'S EDGE, so what was dialled is the address judged.
	g.dial = func(ctx context.Context, address string) (net.Conn, error) {
		mu.Lock()
		dialled = append(dialled, address)
		mu.Unlock()

		return (&net.Dialer{}).DialContext(ctx, "tcp", u.Host)
	}

	dials := func() int {
		mu.Lock()
		defer mu.Unlock()

		return len(dialled)
	}

	// A SESSION STILL CANNOT REACH THE EDGE ITS DENY NAMES, by its name or its address.
	for _, at := range []target{{host: "example.com", port: 443}, {host: edge.String(), port: 443}} {
		if addrs, err := g.judge(t.Context(), at, Rule{}); err == nil {
			t.Errorf("a session may reach the denied edge at %v: %v", at, addrs)
		}
	}

	probe := egressprobe.NewSecret("the-probe")

	if err := g.ProbeEgress(t.Context(), origin+egressprobe.Path, probe); err != nil {
		t.Fatalf("the probe at the configured edge: %v", err)
	}

	mu.Lock()
	gotTook, gotDialled := strings.Join(took, "|"), strings.Join(dialled, "|")
	mu.Unlock()

	if gotTook != "POST /browser/egress-probe the-probe" || gotDialled != netip.AddrPortFrom(edge, mustPort(t, u)).String() {
		t.Fatalf("the edge took %q through %q", gotTook, gotDialled)
	}

	res.mu.Lock()
	for _, asked := range res.asked {
		if asked != "example.com." {
			t.Errorf("the resolver was asked %q, want the name fully qualified", asked)
		}
	}
	res.mu.Unlock()

	before := dials()

	// ANYTHING BUT THE CONFIGURED ROUTE DIALS NOTHING.
	for _, bad := range []string{
		origin + "/x", origin + egressprobe.Path + "?a=b", origin + egressprobe.Path + "#f", origin + egressprobe.Path + "/",
		"https://example.org:" + u.Port() + egressprobe.Path, "https://example.com:1" + egressprobe.Path,
		"http://example.com:" + u.Port() + egressprobe.Path, "https://u@example.com:" + u.Port() + egressprobe.Path,
		"https://EXAMPLE.com:" + u.Port() + egressprobe.Path,
	} {
		if err := g.ProbeEgress(t.Context(), bad, probe); !errors.Is(err, errProbeURL) {
			t.Errorf("a probe at %s answered %v, want errProbeURL", bad, err)
		}
	}

	// AN ADDRESS THIS HOST HOLDS, OR ONE THAT IS NOT PUBLIC, IS REFUSED THE PROBE AS A SESSION.
	held.Store(true)

	if err := g.ProbeEgress(t.Context(), origin+egressprobe.Path, probe); err == nil {
		t.Error("a probe reached an address this host holds")
	}

	held.Store(false)
	res.answer(netip.MustParseAddr("127.0.0.1"))

	if err := g.ProbeEgress(t.Context(), origin+egressprobe.Path, probe); err == nil {
		t.Error("a probe reached loopback")
	}

	// A GATEWAY CONFIGURED WITH NO EDGE PRESENTS NONE.
	res.answer(edge)

	unset := cfg
	unset.ProbeOrigin = ""

	none, err := New(unset)
	if err != nil {
		t.Fatal(err)
	}

	none.dial = g.dial

	for _, at := range []string{origin + egressprobe.Path, egressprobe.Path} {
		if err := none.ProbeEgress(t.Context(), at, probe); !errors.Is(err, errProbeURL) {
			t.Errorf("a gateway with no edge answered %v at %s, want errProbeURL", err, at)
		}
	}

	if after := dials(); after != before {
		t.Errorf("a refused probe dialled %d times", after-before)
	}

	// NOTHING THE EDGE ANSWERED IS IN WHAT THE GATEWAY SAYS.
	failWith.Store(true)

	if err := g.ProbeEgress(t.Context(), origin+egressprobe.Path, probe); err == nil ||
		strings.Contains(err.Error(), "the-edges-own-words") || !errors.Is(err, egressprobe.ErrAnswer) {
		t.Errorf("an edge that answered 500 gave %v", err)
	}
}

func mustPort(t *testing.T, u *url.URL) uint16 {
	t.Helper()

	ap, err := netip.ParseAddrPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}

	return ap.Port()
}
