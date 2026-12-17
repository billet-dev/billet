package edge

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/webauth"
)

// fakeProbes records what the probe route asked, answering err, and holding each record at gate
// when it is set.
type fakeProbes struct {
	mu    sync.Mutex
	asked []string
	seen  []netip.Addr
	err   error
	gate  chan struct{}
}

func (f *fakeProbes) RecordEgress(ctx context.Context, probe string, seen netip.Addr) error {
	f.mu.Lock()
	f.asked, f.seen = append(f.asked, probe), append(f.seen, seen)
	err, gate := f.err, f.gate
	f.mu.Unlock()

	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return err
}

// probeEdge is an edge serving the probe route over probes, nil serving none.
func probeEdge(t *testing.T, probes EgressProbes) (*Server, http.Handler) {
	t.Helper()

	r := newRig(t, nil)

	opts := Options{Origin: origin, Secure: true, Lifetime: 12 * time.Hour, Recheck: 5 * time.Minute,
		Served: webauth.NewScope([]string{"acme"}, nil), Store: r.store, GitHub: r.gh, API: r.api,
		Schema: []byte(`{}`), Now: r.clock.Now, Log: slog.New(slog.DiscardHandler)}
	if probes != nil {
		opts.EgressProbes = probes
	}

	srv, err := New(t.Context(), opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	h := srv.Handler()

	return srv, h
}

// presentProbe posts body to the probe route from remote, answering its status.
func presentProbe(t *testing.T, h http.Handler, remote, body string) int {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, origin+"/browser/egress-probe",
		strings.NewReader(body))
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Body.Len() != 0 {
		t.Errorf("the probe route answered a body: %q", rec.Body.String())
	}

	return rec.Code
}

// A SESSION'S EGRESS PROBE IS RECORDED AT THE ADDRESS ITS CONNECTION CAME FROM (#1565): the probe as
// sent, the address the edge saw and nothing a request says of itself; a probe the ledger refuses
// is 404, could-not-tell 503, a body that is no probe 400, and nothing is ever answered back.
func TestAnEgressProbeIsRecordedAtTheAddressItCameFrom(t *testing.T) {
	t.Parallel()

	probes := &fakeProbes{}
	_, h := probeEdge(t, probes)

	probe := strings.Repeat("p", 43)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, origin+"/browser/egress-probe",
		strings.NewReader(probe))
	req.RemoteAddr = "9.9.9.9:41000"
	req.Header.Set("X-Forwarded-For", "203.0.113.1")
	req.Header.Set("Forwarded", "for=203.0.113.2")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("a probe answered %d, want 204", rec.Code)
	}

	probes.mu.Lock()
	asked, seen := probes.asked, probes.seen
	probes.mu.Unlock()

	if len(asked) != 1 || asked[0] != probe || seen[0] != netip.MustParseAddr("9.9.9.9") {
		t.Errorf("the ledger was asked %q at %v; want the probe at the connection's own address", asked, seen)
	}

	probes.mu.Lock()
	probes.err = ErrEgressProbeRefused
	probes.mu.Unlock()

	if got := presentProbe(t, h, "9.9.9.9:41000", probe); got != http.StatusNotFound {
		t.Errorf("a probe the ledger refuses answered %d, want 404", got)
	}

	// A STRICT CONTEXT'S SESSION SEEN AWAY FROM ITS PIN (#1565): 409, which its node refuses its start on.
	probes.mu.Lock()
	probes.err = ErrEgressProbeMismatch
	probes.mu.Unlock()

	if got := presentProbe(t, h, "9.9.9.9:41000", probe); got != http.StatusConflict {
		t.Errorf("a mismatched probe answered %d, want 409", got)
	}

	probes.mu.Lock()
	probes.err = errors.New("the ledger is gone")
	probes.mu.Unlock()

	if got := presentProbe(t, h, "9.9.9.9:41000", probe); got != http.StatusServiceUnavailable {
		t.Errorf("a ledger that could not tell answered %d, want 503", got)
	}

	before := len(probes.asked)

	for name, body := range map[string]string{"empty": "", "past its bound": strings.Repeat("p", egressProbeBody+1)} {
		if got := presentProbe(t, h, "9.9.9.9:41000", body); got != http.StatusBadRequest {
			t.Errorf("a body %s answered %d, want 400", name, got)
		}
	}

	if got := presentProbe(t, h, "not-an-address", probe); got != http.StatusBadRequest {
		t.Errorf("a connection of no address answered %d, want 400", got)
	}

	probes.mu.Lock()
	defer probes.mu.Unlock()

	if len(probes.asked) != before {
		t.Errorf("the ledger was asked of %d bodies that are no probe", len(probes.asked)-before)
	}
}

// THE PROBE ROUTE HOLDS AT MOST egressProbing RECORDS AT ONCE, the rest answered 503 at once; and an
// edge given no probes serves no route.
func TestTheProbeRouteIsBoundedAndServedOnlyWhereAsked(t *testing.T) {
	t.Parallel()

	gate := make(chan struct{})
	probes := &fakeProbes{gate: gate}
	srv, h := probeEdge(t, probes)

	t.Cleanup(func() { close(gate) })

	for range egressProbing {
		srv.probing <- struct{}{}
	}

	if got := presentProbe(t, h, "9.9.9.9:41000", strings.Repeat("p", 43)); got != http.StatusServiceUnavailable {
		t.Errorf("a probe with every place taken answered %d, want 503", got)
	}

	for range egressProbing {
		<-srv.probing
	}

	probes.mu.Lock()
	n := len(probes.asked)
	probes.mu.Unlock()

	if n != 0 {
		t.Errorf("the ledger was asked %d times with every place taken", n)
	}

	// AN EDGE GIVEN NO PROBES ANSWERS THE ROUTE AS IT ANSWERS A PATH IT HAS NOT.
	_, none := probeEdge(t, nil)

	answer := func(path string) (int, string) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, origin+path,
			strings.NewReader(strings.Repeat("p", 43)))
		req.RemoteAddr = "9.9.9.9:41000"
		rec := httptest.NewRecorder()
		none.ServeHTTP(rec, req)

		return rec.Code, rec.Body.String()
	}

	code, body := answer("/browser/egress-probe")
	unrouted, unroutedBody := answer("/browser/no-such-route")

	if code != unrouted || body != unroutedBody {
		t.Errorf("an edge given no probes answered %d %q, where a path it has not answers %d %q", code, body,
			unrouted, unroutedBody)
	}
}

// A PROBE'S BODY IS READ WITHIN ITS OWN DEADLINE, AND A SLOW ONE HOLDS NO PLACE (#1565): against a
// real server, a sender that stalls its body is answered 400 within the deadline, and while every
// place's worth of senders stall, a session's probe is still recorded.
func TestASlowProbeBodyHoldsNoPlace(t *testing.T) {
	t.Parallel()

	probes := &fakeProbes{}
	_, h := probeEdge(t, probes)

	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	host := strings.TrimPrefix(srv.URL, "http://")

	// stall opens a probe whose body never comes: its headers promise 43 bytes and send none.
	stall := func() net.Conn {
		c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", host)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { _ = c.Close() })

		if _, err := io.WriteString(c, "POST /browser/egress-probe HTTP/1.1\r\nHost: "+strings.TrimPrefix(origin,
			"https://")+"\r\nContent-Length: 43\r\n\r\n"); err != nil {
			t.Fatal(err)
		}

		return c
	}

	stalled := make([]net.Conn, 0, egressProbing)
	for range egressProbing {
		stalled = append(stalled, stall())
	}

	// A SESSION'S PROBE, while every place's worth of senders stall.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/browser/egress-probe",
		strings.NewReader(strings.Repeat("p", 43)))
	if err != nil {
		t.Fatal(err)
	}

	req.Host = strings.TrimPrefix(origin, "https://")

	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("a probe beside %d stalled senders answered %d, want 204", egressProbing, resp.StatusCode)
	}

	// EACH STALLED SENDER IS ANSWERED 400 within the deadline, never held for the server's own.
	_ = stalled[0].SetReadDeadline(time.Now().Add(egressProbeBodyWait + 10*time.Second)) //nolint:errcheck // a failure guard

	got, err := http.ReadResponse(bufio.NewReader(stalled[0]), nil)
	if err != nil {
		t.Fatalf("a stalled sender was answered nothing within the deadline: %v", err)
	}

	_ = got.Body.Close()

	if got.StatusCode != http.StatusBadRequest {
		t.Errorf("a stalled sender was answered %d, want 400", got.StatusCode)
	}
}
