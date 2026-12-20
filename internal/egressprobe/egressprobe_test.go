package egressprobe

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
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
)

// probeOrigin is a TLS origin answering status to the probe's POST, recording the bodies it took.
// With hang set it holds each request until hang is closed, and one whose client went first it
// answers nothing: an edge records no probe for a request its client gave up on (#2281). writing,
// if set, is closed as it begins its answer.
type probeOrigin struct {
	srv     *httptest.Server
	mu      sync.Mutex
	bodies  []string
	status  int
	hang    chan struct{}
	writing chan struct{}
	// slowBody, if set, has the origin send its status at once and hold its body until its client
	// goes or slowBody is closed.
	slowBody chan struct{}
}

func newProbeOrigin(t *testing.T, status int) *probeOrigin {
	t.Helper()

	o := &probeOrigin{status: status}
	o.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body) //nolint:errcheck // what the origin took is the test's

		o.mu.Lock()
		o.bodies = append(o.bodies, r.Method+" "+r.URL.Path+" "+string(body))
		status, hang, writing, slowBody := o.status, o.hang, o.writing, o.slowBody
		o.mu.Unlock()

		if hang != nil {
			select {
			case <-hang:
			case <-r.Context().Done():
				panic(http.ErrAbortHandler)
			}
		}

		if writing != nil {
			close(writing)
		}

		if status == http.StatusFound {
			w.Header().Set("Location", "https://example.com/elsewhere")
		}

		if slowBody != nil {
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(status)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}

			select {
			case <-r.Context().Done():
			case <-slowBody:
			}

			return
		}

		w.WriteHeader(status)
	}))
	t.Cleanup(o.srv.Close)

	return o
}

// probeTo is a probe of the origin under the name its certificate holds, and what reaches it: a
// resolver answering the origin's address for that name, a dial recording what it was asked, and
// the origin's certificate as the roots.
func (o *probeOrigin) probeTo(t *testing.T) (Probe,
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

	probe := Probe{URL: "https://example.com:" + u.Port() + "/browser/egress-probe", Secret: NewSecret("the-probe")}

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

// admitAll admits every address: the tests' origin is on loopback.
func admitAll(netip.Addr) error { return nil }

// A SESSION'S PROBE IS PRESENTED AT ITS EDGE (#1565): its body the probe alone, POSTed to the
// route its URL names, dialled at the address the name resolved to through the dial it is given
// (the session's namespace's), over TLS verified for the name; a 204 is its one success.
func TestAProbeIsPresentedAtItsEdgeThroughTheDialGiven(t *testing.T) {
	t.Parallel()

	o := newProbeOrigin(t, http.StatusNoContent)
	probe, resolve, dial, roots, dialled := o.probeTo(t)

	if err := Present(t.Context(), probe, resolve, admitAll, dial, roots); err != nil {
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

	// A 404 IS THE EDGE RECORDING NOTHING FOR THE PROBE, said apart.
	refused := newProbeOrigin(t, http.StatusNotFound)
	rp, rresolve, rdial, rroots, _ := refused.probeTo(t)

	if err := Present(t.Context(), rp, rresolve, admitAll, rdial, rroots); !errors.Is(err, ErrRefused) {
		t.Errorf("an edge answering 404: %v, want ErrRefused", err)
	}

	// A 409 IS A STRICT CONTEXT'S SESSION SEEN AWAY FROM ITS PIN (#1565), said apart from a 404.
	mismatched := newProbeOrigin(t, http.StatusConflict)
	mp, mresolve, mdial, mroots, _ := mismatched.probeTo(t)

	if err := Present(t.Context(), mp, mresolve, admitAll, mdial, mroots); !errors.Is(err, ErrMismatch) ||
		errors.Is(err, ErrRefused) || !errors.Is(err, ErrAnswer) {
		t.Errorf("an edge answering 409: %v, want ErrMismatch alone", err)
	}

	// AN ADDRESS ITS CALLER DOES NOT ADMIT IS NEVER DIALLED.
	kept, kresolve, kdial, kroots, kdialled := newProbeOrigin(t, http.StatusNoContent).probeTo(t)

	if err := Present(t.Context(), kept, kresolve, func(netip.Addr) error { return errors.New("kept from") }, kdial,
		kroots); err == nil || len(*kdialled) != 0 {
		t.Errorf("an address the host keeps sessions from answered %v and dialled %v", err, *kdialled)
	}

	for _, status := range []int{http.StatusFound, http.StatusNotFound, http.StatusOK} {
		o := newProbeOrigin(t, status)
		probe, resolve, dial, roots, _ := o.probeTo(t)

		if err := Present(t.Context(), probe, resolve, admitAll, dial, roots); !errors.Is(err, ErrAnswer) {
			t.Errorf("an edge answering %d: %v, want ErrAnswer", status, err)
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

	if err := Present(t.Context(), probe, resolve, admitAll, dial, x509.NewCertPool()); err == nil {
		t.Error("a certificate no root vouches for was taken")
	}

	sixOnly := func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("2001:db8::1")}, nil
	}

	if err := Present(t.Context(), probe, sixOnly, admitAll, dial, nil); err == nil {
		t.Error("a name with no IPv4 address was dialled")
	}

	// A URL THAT IS NO HTTPS ONE TO A HOST, AND A PROBE WITH NO SECRET, DIAL NOTHING.
	u, _ := url.Parse(o.srv.URL) //nolint:errcheck // parsed by probeTo

	quiet, resolve, dial, _, dialled := o.probeTo(t)

	for _, bad := range []Probe{
		{URL: "http://example.com:" + u.Port() + "/browser/egress-probe", Secret: quiet.Secret},
		{URL: "https://u:p@example.com:" + u.Port() + "/x", Secret: quiet.Secret},
		{URL: "https:///x", Secret: quiet.Secret},
		{URL: quiet.URL},
		{URL: quiet.URL, Secret: new(Secret)},
	} {
		if err := Present(t.Context(), bad, resolve, admitAll, dial, nil); err == nil {
			t.Errorf("the probe %+v was presented", bad)
		}
	}

	if len(*dialled) != 0 {
		t.Errorf("a probe that is no usable one dialled %v", *dialled)
	}
}

// A PROBE THE EDGE NEVER ANSWERED IS SAID BY ITS KIND, quoting nothing the far end wrote (#2114): a
// certificate's own names, a malformed answer's bytes; a dialer's own error is kept.
func TestAProbeTheEdgeNeverAnsweredQuotesNothingOfIt(t *testing.T) {
	t.Parallel()

	o := newProbeOrigin(t, http.StatusNoContent)
	probe, resolve, dial, roots, _ := o.probeTo(t)

	// A NAME THE CERTIFICATE DOES NOT HOLD: x509 would say the names it does (example.com).
	u, err := url.Parse(probe.URL)
	if err != nil {
		t.Fatal(err)
	}

	other := Probe{URL: "https://elsewhere.invalid:" + u.Port() + u.Path, Secret: probe.Secret}
	anyName := func(ctx context.Context, network, _ string) ([]netip.Addr, error) {
		return resolve(ctx, network, "example.com")
	}

	err = Present(t.Context(), other, anyName, admitAll, dial, roots)
	if !errors.Is(err, ErrUnverified) || strings.Contains(err.Error(), "example.com") {
		t.Errorf("a certificate for another name: %v, want ErrUnverified quoting none of its names", err)
	}

	// A CERTIFICATE NO ROOT VOUCHES FOR.
	if err := Present(t.Context(), probe, resolve, admitAll, dial, x509.NewCertPool()); !errors.Is(err, ErrUnverified) {
		t.Errorf("a certificate no root vouches for: %v, want ErrUnverified", err)
	}

	// A DIAL THAT FAILED, by an error of the dialer's own type: kept, and said as unreached.
	refused := errors.New("the dialer's own words")
	failing := func(context.Context, netip.AddrPort) (net.Conn, error) { return nil, refused }

	if err := Present(t.Context(), probe, resolve, admitAll, failing, roots); !errors.Is(err, ErrUnreached) ||
		!errors.Is(err, refused) {
		t.Errorf("a dial that failed: %v, want ErrUnreached keeping the dialer's error", err)
	}

	// AN ANSWER THAT IS NOT HTTP: net/http would quote its bytes.
	garbled := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("the origin cannot be hijacked")

			return
		}

		c, buf, err := hj.Hijack()
		if err != nil {
			t.Error(err)

			return
		}

		defer c.Close()

		_, _ = buf.WriteString("HTTP/1.1 the-edges-own-words\r\n\r\n") //nolint:errcheck // what it sent is the test's
		_ = buf.Flush()
	}))
	t.Cleanup(garbled.Close)

	gu, err := url.Parse(garbled.URL)
	if err != nil {
		t.Fatal(err)
	}

	gat, err := netip.ParseAddrPort(gu.Host)
	if err != nil {
		t.Fatal(err)
	}

	groots := x509.NewCertPool()
	groots.AddCert(garbled.Certificate())

	gprobe := Probe{URL: "https://example.com:" + gu.Port() + "/browser/egress-probe", Secret: NewSecret("the-probe")}
	gresolve := func(context.Context, string, string) ([]netip.Addr, error) { return []netip.Addr{gat.Addr()}, nil }

	err = Present(t.Context(), gprobe, gresolve, admitAll, dial, groots)
	if !errors.Is(err, ErrUnread) || strings.Contains(err.Error(), "the-edges-own-words") {
		t.Errorf("an answer that is not HTTP: %v, want ErrUnread quoting none of it", err)
	}
}

// EVERY PROBE'S OUTCOME IS ONE CLOSED WORD (#2113): what the edge answered, an address its caller
// keeps sessions from (its own error kept), a name that did not resolve, and a bound that passed,
// each told from the others.
func TestEveryProbesOutcomeIsOneClosedWord(t *testing.T) {
	t.Parallel()

	for status, want := range map[int]string{
		http.StatusNoContent: "", http.StatusNotFound: KindRefused, http.StatusConflict: KindMismatch,
		http.StatusInternalServerError: KindAnswer,
	} {
		probe, resolve, dial, roots, _ := newProbeOrigin(t, status).probeTo(t)

		if got := Kind(Present(t.Context(), probe, resolve, admitAll, dial, roots)); got != want {
			t.Errorf("an edge answering %d: kind %q, want %q", status, got, want)
		}
	}

	probe, resolve, dial, roots, _ := newProbeOrigin(t, http.StatusNoContent).probeTo(t)

	kept := errors.New("the caller's own reason")
	if err := Present(t.Context(), probe, resolve, func(netip.Addr) error { return kept }, dial, roots); Kind(err) !=
		KindKept || !errors.Is(err, kept) {
		t.Errorf("an address the caller keeps sessions from: %v (kind %q), want kept with its reason", err, Kind(err))
	}

	unknown := func(context.Context, string, string) ([]netip.Addr, error) { return nil, errors.New("no such host") }
	if err := Present(t.Context(), probe, unknown, admitAll, dial, roots); Kind(err) != KindUnresolved {
		t.Errorf("a name that did not resolve: %v (kind %q), want unresolved", err, Kind(err))
	}

	sixOnly := func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("2001:db8::1")}, nil
	}

	if err := Present(t.Context(), probe, sixOnly, admitAll, dial, roots); Kind(err) != KindUnresolved {
		t.Errorf("a name with no IPv4 address: %v (kind %q), want unresolved", err, Kind(err))
	}

	// A RESOLVER CUT SHORT BY ITS BOUND says the bound, and by its context's end otherwise says that,
	// never a name that did not resolve, and never a stop as a timeout.
	cut := func(ctx context.Context, _, _ string) ([]netip.Addr, error) { return nil, ctx.Err() }

	past, cancelPast := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelPast()

	if err := Present(past, probe, cut, admitAll, dial, roots); Kind(err) != KindBound ||
		!strings.Contains(err.Error(), "bound passed") {
		t.Errorf("a resolver cut short by the bound: %v (kind %q), want bound, said so", err, Kind(err))
	}

	ended, cancel := context.WithCancel(t.Context())
	cancel()

	// ITS WORDS AGREE WITH ITS KIND: a stop is never said as a bound that passed.
	if err := Present(ended, probe, cut, admitAll, dial, roots); Kind(err) != KindEnded ||
		strings.Contains(err.Error(), "bound passed") {
		t.Errorf("a resolver cut short by its context's end: %v (kind %q), want ended, never said a bound", err,
			Kind(err))
	}

	if Kind(errors.New("a channel that failed")) != KindUnknown {
		t.Error("an error of no kind was not said unknown")
	}

	if Kind(Present(t.Context(), Probe{URL: probe.URL}, resolve, admitAll, dial, roots)) != KindProbe {
		t.Error("a probe with no secret was not said a probe that was no usable one")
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

	go func() { answered <- Present(ctx, probe, resolve, admitAll, dial, roots) }()

	select {
	case err := <-answered:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("an edge that never answered: %v, want the probe's bound passed", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a probe outlived its context")
	}
}

// AN ANSWER READ AS ITS BOUND ENDS IS NONE (#2281): net/http hands back a response that raced its
// context's end, so a probe whose context ends as the edge's 204 is read is never taken as
// recorded. Each round ends the probe's context on the first read of the answer's bytes, so the
// answer and the end always race; asked enough rounds, one past the check would take it.
func TestAnAnswerReadAsItsBoundEndsIsNone(t *testing.T) {
	t.Parallel()

	for round := range 40 {
		o := newProbeOrigin(t, http.StatusNoContent)
		writing := make(chan struct{})

		o.mu.Lock()
		o.writing = writing
		o.mu.Unlock()

		probe, resolve, dial, roots, _ := o.probeTo(t)
		ctx, cancel := context.WithCancel(t.Context())

		ending := func(ctx context.Context, to netip.AddrPort) (net.Conn, error) {
			c, err := dial(ctx, to)
			if err != nil {
				return nil, err
			}

			return &endOnAnswer{Conn: c, writing: writing, end: cancel}, nil
		}

		err := Present(ctx, probe, resolve, admitAll, ending, roots)

		cancel()

		if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "bound passed") {
			t.Fatalf("round %d: an answer read as the probe's context ended: %v, want its end, never said a bound",
				round, err)
		}
	}
}

// cancelledWithin is a context cancelled, whose deadline (another's) has passed: a stop whose
// answer is read past the deadline.
type cancelledWithin struct {
	context.Context
	deadline context.Context
}

func (c cancelledWithin) Deadline() (time.Time, bool) { return c.deadline.Deadline() }

// endOnAnswer ends its probe's context on its first read once the origin has begun its answer.
type endOnAnswer struct {
	net.Conn
	writing chan struct{}
	end     context.CancelFunc
	once    sync.Once
}

func (c *endOnAnswer) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)

	select {
	case <-c.writing:
		if n > 0 {
			c.once.Do(c.end)
		}
	default:
	}

	return n, err
}

// passedDeadline is a context whose deadline has passed but which has not yet been told so, as a
// deadline's context is until its timer's goroutine runs.
type passedDeadline struct{ context.Context }

func (passedDeadline) Deadline() (time.Time, bool) { return time.Unix(1, 0), true }

// toldLate is a context told its deadline passed, judged with an answer read before it: the
// deadline's goroutine ran between the read and the judgement.
type toldLate struct {
	context.Context
	deadline time.Time
}

func (c toldLate) Deadline() (time.Time, bool) { return c.deadline, true }
func (toldLate) Err() error                    { return context.DeadlineExceeded }

// AN ANSWER IS JUDGED BY ITS BOUND BEFORE ITS STATUS (#2281): a 204 read once the probe's context
// ended, or once its deadline passed before the context was told, records nothing; within the
// bound each status says what it says.
func TestAnAnswerIsJudgedByItsBoundFirst(t *testing.T) {
	t.Parallel()

	now := time.Now()

	stoppedCtx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := judge(stoppedCtx, now, http.StatusNoContent); !errors.Is(err, context.Canceled) ||
		strings.Contains(err.Error(), "bound passed") {
		t.Errorf("a 204 read once the probe's context ended: %v, want its end, never said a bound", err)
	}

	// CANCELLED BEFORE ITS DEADLINE, its answer read past it: the stop, never the bound.
	stopped, stop1 := context.WithDeadline(t.Context(), now.Add(-time.Second))
	defer stop1()

	cancelled, cancelIt := context.WithCancel(t.Context())
	cancelIt()

	if err := judge(cancelledWithin{cancelled, stopped}, now, http.StatusNoContent); Kind(err) != KindEnded {
		t.Errorf("a probe cancelled before its deadline, read past it: %v (kind %q), want ended", err, Kind(err))
	}

	// A CANCELLATION WITH A CAUSE OF ITS OWN keeps its kind, its words and a cause of another kind;
	// a cause that is itself one of the context's ends never says which end it was.
	caused, stopWith := context.WithCancelCause(t.Context())
	shutdown := errors.New("the gateway stops")
	stopWith(shutdown)

	if err := ended(caused, caused.Err(), "as the edge answered"); Kind(err) != KindEnded || !errors.Is(err, shutdown) ||
		strings.Contains(err.Error(), "bound passed") {
		t.Errorf("a cancellation with a shutdown as its cause: %v (kind %q), want ended keeping it", err, Kind(err))
	}

	// A CAUSE THAT NAMES ONE OF A PROBE'S OWN KINDS never says that kind: the probe was stopped.
	stoppedAsMismatch, stopAsMismatch := context.WithCancelCause(t.Context())
	stopAsMismatch(fmt.Errorf("shutdown: %w", ErrMismatch))

	if err := ended(stoppedAsMismatch, stoppedAsMismatch.Err(), "as its edge's name resolved"); Kind(err) != KindEnded ||
		errors.Is(err, ErrMismatch) {
		t.Errorf("a cancellation whose cause names a mismatch: %v (kind %q), want ended", err, Kind(err))
	}

	stoppedAsDeadline, stopAsDeadline := context.WithCancelCause(t.Context())
	stopAsDeadline(context.DeadlineExceeded)

	if err := ended(stoppedAsDeadline, stoppedAsDeadline.Err(), "as the edge answered"); Kind(err) != KindEnded ||
		errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "bound passed") {
		t.Errorf("a cancellation with a deadline as its cause: %v (kind %q), want ended", err, Kind(err))
	}

	// AND THE REVERSE: a deadline that passed, a cancellation as its cause, is the bound.
	passedAsCancel, stopPassed := context.WithDeadlineCause(t.Context(), now.Add(-time.Second), context.Canceled)
	defer stopPassed()

	if err := ended(passedAsCancel, passedAsCancel.Err(), "as the edge answered"); Kind(err) != KindBound ||
		errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "bound passed") {
		t.Errorf("a deadline with a cancellation as its cause: %v (kind %q), want the bound", err, Kind(err))
	}

	// A REQUEST THE CANCELLATION CUT SHORT says the stop too, never the bound.
	if err := unanswered(cancelled, errors.New("cut short")); Kind(err) != KindEnded ||
		strings.Contains(err.Error(), "bound passed") {
		t.Errorf("a request a cancellation cut short: %v (kind %q), want ended, never said a bound", err, Kind(err))
	}

	if err := judge(passedDeadline{t.Context()}, now, http.StatusNoContent); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a 204 read past a deadline its context was not yet told of: %v, want the deadline", err)
	}

	// READ BEFORE ITS DEADLINE, judged after: the answer stands.
	if err := judge(toldLate{t.Context(), now.Add(time.Second)}, now, http.StatusNoContent); err != nil {
		t.Errorf("a 204 read before the deadline its context was told of later: %v, want it taken", err)
	}

	within, stop := context.WithDeadline(t.Context(), now.Add(time.Hour))
	defer stop()

	for status, want := range map[int]error{http.StatusNoContent: nil, http.StatusNotFound: ErrRefused,
		http.StatusConflict: ErrMismatch, http.StatusOK: ErrAnswer} {
		if err := judge(within, now, status); (want == nil) != (err == nil) || (want != nil && !errors.Is(err, want)) {
			t.Errorf("a %d within the bound: %v, want %v", status, err, want)
		}
	}
}

// AN ANSWER IS JUDGED AS ITS STATUS ARRIVES: a 409 given within the bound whose body never comes is
// still the edge's mismatch, never a bound that passed while its body was drained.
func TestAnAnswerIsJudgedAsItsStatusArrives(t *testing.T) {
	t.Parallel()

	o := newProbeOrigin(t, http.StatusConflict)
	slow := make(chan struct{})

	o.mu.Lock()
	o.slowBody = slow
	o.mu.Unlock()

	t.Cleanup(func() { close(slow) })

	probe, resolve, dial, roots, _ := o.probeTo(t)

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	answered := make(chan error, 1)

	go func() { answered <- Present(ctx, probe, resolve, admitAll, dial, roots) }()

	select {
	case err := <-answered:
		if !errors.Is(err, ErrMismatch) {
			t.Errorf("a 409 within the bound whose body never came: %v, want the mismatch", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a probe whose answer's body never came outlived its context")
	}
}

// A FAILURE AT THE BOUND IS THE BOUND, WHETHER OR NOT ITS CONTEXT HAS BEEN TOLD YET (#2342): a deadline's
// context is told on a goroutine of its own, so a dial the poller ended at the deadline, or a resolve
// cut short, is in hand while the context's Err still says nil. Each is the bound, never an edge that
// could not be reached or a name that did not resolve; and before the deadline each is what it is.
func TestAFailureAtTheBoundIsTheBoundBeforeItsContextIsTold(t *testing.T) {
	t.Parallel()

	atBound := passedDeadline{t.Context()}
	dialEnded := dialFailure{err: &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}}

	if err := unanswered(atBound, dialEnded); Kind(err) != KindBound || !strings.Contains(err.Error(), "bound passed") {
		t.Errorf("a dial the poller ended at the bound: %v (kind %q), want the bound", err, Kind(err))
	}

	within, stop := context.WithDeadline(t.Context(), time.Now().Add(time.Hour))
	defer stop()

	if err := unanswered(within, dialEnded); Kind(err) != KindUnreached {
		t.Errorf("a dial that failed within the bound: %v (kind %q), want unreached", err, Kind(err))
	}

	failing := func(context.Context, string, string) ([]netip.Addr, error) {
		return nil, &net.DNSError{Err: "i/o timeout", Name: "edge.example", IsTimeout: true}
	}

	if _, err := address(atBound, "edge.example", failing); Kind(err) != KindBound {
		t.Errorf("a resolve cut short at the bound: %v (kind %q), want the bound", err, Kind(err))
	}

	if _, err := address(within, "edge.example", failing); Kind(err) != KindUnresolved {
		t.Errorf("a resolve that failed within the bound: %v (kind %q), want unresolved", err, Kind(err))
	}
}
