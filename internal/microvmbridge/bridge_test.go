package microvmbridge

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/relay/mux"
	"github.com/billet-dev/billet/internal/websocket"
)

var secret = [SecretSize]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32}

// engine is a stand-in for the engine's ports: each stream it is dialled for answers with
// its own name and then echoes what it is sent; with block, a dial waits for its context.
type engine struct {
	mu     sync.Mutex
	dialed []Stream
	refuse error
	block  bool
}

func (e *engine) dial(ctx context.Context, s Stream) (io.ReadWriteCloser, error) {
	e.mu.Lock()
	e.dialed = append(e.dialed, s)
	refuse, block := e.refuse, e.block
	e.mu.Unlock()

	if block {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	if refuse != nil {
		return nil, refuse
	}

	near, far := net.Pipe()

	go func() {
		defer func() { _ = far.Close() }()

		if _, err := far.Write([]byte(s + ":")); err != nil {
			return
		}

		_, _ = io.Copy(far, far) //nolint:errcheck // an echo ends when its stream does
	}()

	return near, nil
}

func (e *engine) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()

	return len(e.dialed)
}

// bridged is a bridge for secret behind a TLS test server, closed when the test ends.
type bridged struct {
	b      *Bridge
	url    string
	client *http.Client
}

func serve(t *testing.T, e *engine, opts Options) bridged {
	t.Helper()

	b := NewBridge(sha256.Sum256(secret[:]), e.dial, opts)
	srv := httptest.NewTLSServer(b)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()

		if err := b.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}

		srv.Close()
	})

	return bridged{b: b, url: "wss" + strings.TrimPrefix(srv.URL, "https") + Path, client: srv.Client()}
}

func (g bridged) dial(t *testing.T, class Class, key [SecretSize]byte) (*mux.Session, error) {
	t.Helper()

	return Dial(t.Context(), g.url, nil, g.client, class, key, Options{})
}

// raw dials the bridge as a bare WebSocket, sends each of msgs as a message of its own (nil
// for nothing), and answers how many
// bytes it was sent before the bridge closed it, the code it closed with, and how long that
// took.
func (g bridged) raw(t *testing.T, msgs ...[]byte) (int, int, time.Duration) {
	t.Helper()

	began := time.Now()

	stream, _, err := websocket.Dial(t.Context(), g.url, Subprotocol, nil, g.client) //nolint:bodyclose // an upgrade's body is the connection, which the stream's Close ends
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = stream.Close() }()

	for _, msg := range msgs {
		if msg == nil {
			continue
		}

		if _, err := stream.Write(msg); err != nil {
			t.Fatal(err)
		}
	}

	// A BRIDGE THAT NEVER CLOSES fails the test within its bound rather than hanging it.
	stop := time.AfterFunc(10*time.Second, func() { _ = stream.Close() })
	defer stop.Stop()

	got, err := io.ReadAll(stream)

	return len(got), websocket.CloseCode(err), time.Since(began)
}

// roundTrip opens s on session and answers what the engine's port first said and echoed.
func roundTrip(t *testing.T, session *mux.Session, s Stream) (string, error) {
	t.Helper()

	st, err := session.Open(t.Context(), []byte(s))
	if err != nil {
		return "", err
	}

	defer func() { _ = st.Close() }()

	if _, err := st.Write([]byte("ping")); err != nil {
		return "", err
	}

	got := make([]byte, len(s)+1+4)
	if _, err := io.ReadFull(st, got); err != nil {
		return "", err
	}

	return string(got), nil
}

func helloWith(version byte, class Class, key []byte) []byte {
	return append([]byte{version, byte(class)}, key...)
}

// openFrame is a multiplexer's open of stream 1 for s, as a node that skipped its welcome
// would send it.
func openFrame(s Stream) []byte {
	f := make([]byte, 9, 9+len(s))
	f[0] = 1
	binary.BigEndian.PutUint32(f[1:], 1)
	binary.BigEndian.PutUint32(f[5:], uint32(len(s)))

	return append(f, s...)
}

// A CONNECTION ADMITTED ON THE SECRET CARRIES THE STREAMS ITS CLASS CARRIES to the engine's
// ports, and refuses the others: the interactive one control, CDP and the agent's egress stream,
// the bulk one the view and the input.
func TestAnAdmittedConnectionCarriesItsClassesStreams(t *testing.T) {
	t.Parallel()

	e := &engine{}
	g := serve(t, e, Options{})

	for class, streams := range map[Class][2][]Stream{
		Interactive: {{StreamControl, StreamCDP, StreamEgress, StreamLog}, {StreamView, StreamInput, "profile"}},
		Bulk:        {{StreamView, StreamInput}, {StreamControl, StreamCDP, StreamEgress, StreamLog, ""}},
	} {
		session, err := g.dial(t, class, secret)
		if err != nil {
			t.Fatalf("%s: %v", class, err)
		}

		for _, s := range streams[0] {
			if got, err := roundTrip(t, session, s); err != nil || got != string(s)+":ping" {
				t.Errorf("%s %s: %q, %v", class, s, got, err)
			}
		}

		for _, s := range streams[1] {
			_, err := roundTrip(t, session, s)

			refusal, ok := errors.AsType[*mux.Refusal](err)
			if !ok || refusal.Code != RefuseNotCarried {
				t.Errorf("%s %q: %v, want refused %s", class, s, err, RefuseNotCarried)
			}
		}
	}

	if n := e.count(); n != 6 {
		t.Errorf("the engine was dialled %d times, want each carried stream once", n)
	}
}

// A WRONG SECRET IS REFUSED BEFORE ANYTHING IS ANSWERED: closed 4403 with not a byte sent, so
// an open sent straight after it reaches nothing of the engine's, and Dial says ErrRefused.
func TestAWrongSecretIsRefusedBeforeAnythingIsAnswered(t *testing.T) {
	t.Parallel()

	e := &engine{}
	g := serve(t, e, Options{})

	wrong := secret
	wrong[31] ^= 1

	sent, code, _ := g.raw(t, helloWith(helloVersion, Interactive, wrong[:]), openFrame(StreamCDP))
	if sent != 0 || code != CloseRefused {
		t.Errorf("sent %d bytes, closed %d; want none, %d", sent, code, CloseRefused)
	}

	if _, err := g.dial(t, Interactive, wrong); !errors.Is(err, ErrRefused) {
		t.Errorf("Dial: %v, want ErrRefused", err)
	}

	if n := e.count(); n != 0 {
		t.Errorf("the engine was dialled %d times", n)
	}
}

// A HELLO THE BRIDGE DOES NOT READ IS CLOSED 4400, judged at once (the hello's wait is far
// longer than the test lets it take) and with not a byte sent: another version, a class it
// does not know, another size.
func TestAHelloTheBridgeDoesNotReadIsClosedMalformed(t *testing.T) {
	t.Parallel()

	g := serve(t, &engine{}, Options{HelloWait: time.Minute})
	good := helloWith(helloVersion, Interactive, secret[:])

	for name, msg := range map[string][]byte{
		"version":  helloWith(2, Interactive, secret[:]),
		"class 0":  helloWith(helloVersion, 0, secret[:]),
		"class 3":  helloWith(helloVersion, 3, secret[:]),
		"short":    good[:len(good)-1],
		"long":     append(append([]byte(nil), good...), 0),
		"empty":    {},
		"one byte": {helloVersion},
	} {
		sent, code, took := g.raw(t, msg)
		if sent != 0 || code != CloseMalformed || took > 10*time.Second {
			t.Errorf("%s: sent %d, closed %d after %s; want none, %d at once", name, sent, code, took, CloseMalformed)
		}
	}
}

// A HELLO THAT NEVER COMES ENDS ITS CONNECTION WITHIN THE WAIT, with no code of a refusal, so
// a node whose hello was only slow takes it as could-not-tell.
func TestAHelloThatNeverComesIsNotARefusal(t *testing.T) {
	t.Parallel()

	g := serve(t, &engine{}, Options{HelloWait: 200 * time.Millisecond})

	sent, code, took := g.raw(t, nil)
	if sent != 0 || code == CloseRefused || code == CloseMalformed || took > 5*time.Second {
		t.Errorf("sent %d, closed %d after %s", sent, code, took)
	}
}

// A DIAL TELLS A REFUSAL FROM A HELLO NOT READ FROM ANYTHING ELSE: a server closing 4403 is
// ErrRefused, 4400 ErrMalformed, and one answering anything but the welcome could-not-tell.
func TestADialTellsItsRefusals(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		answer func(context.Context, *websocket.Conn)
		want   error
	}{
		{func(_ context.Context, c *websocket.Conn) { c.Close(CloseRefused, "") }, ErrRefused},
		{func(_ context.Context, c *websocket.Conn) { c.Close(CloseMalformed, "") }, ErrMalformed},
		{func(ctx context.Context, c *websocket.Conn) {
			if err := c.WriteMessage(ctx, []byte{welcome + 1}); err == nil {
				c.Close(websocket.CloseNormal, "")
			}
		}, nil},
	} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, Subprotocol)
			if err != nil {
				return
			}

			if _, err := conn.ReadMessage(r.Context()); err == nil {
				c.answer(r.Context(), conn)
			}
		}))

		_, err := Dial(t.Context(), "wss"+strings.TrimPrefix(srv.URL, "https")+Path, nil, srv.Client(), Interactive,
			secret, Options{})

		switch {
		case c.want != nil && !errors.Is(err, c.want):
			t.Errorf("%v, want %v", err, c.want)
		case c.want == nil && (err == nil || errors.Is(err, ErrRefused) || errors.Is(err, ErrMalformed)):
			t.Errorf("%v, want could-not-tell", err)
		}

		srv.Close()
	}
}

// A DIAL GOES ONLY TO wss://, AND FOLLOWS NO REDIRECT, since the token and the secret would go
// with it.
func TestADialGoesOnlyToWSSAndFollowsNoRedirect(t *testing.T) {
	t.Parallel()

	var plain atomic.Int32

	open := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { plain.Add(1) }))
	t.Cleanup(open.Close)

	if _, err := Dial(t.Context(), "ws"+strings.TrimPrefix(open.URL, "http")+Path, nil, nil, Interactive, secret,
		Options{}); err == nil || plain.Load() != 0 {
		t.Errorf("ws:// was dialled: %v, %d requests", err, plain.Load())
	}

	var reached atomic.Bool

	target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Store(true) }))
	t.Cleanup(target.Close)

	moved := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+Path, http.StatusFound)
	}))
	t.Cleanup(moved.Close)

	if _, err := Dial(t.Context(), "wss"+strings.TrimPrefix(moved.URL, "https")+Path, nil, moved.Client(), Interactive,
		secret, Options{}); err == nil {
		t.Error("a redirect was answered as a bridge")
	}

	if reached.Load() {
		t.Error("the redirect was followed")
	}
}

// ONLY MaxPending CONNECTIONS WAIT TO BE ADMITTED at once: another is refused before it is
// upgraded, and is admitted once one of them is.
func TestOnlyMaxPendingConnectionsWaitToBeAdmitted(t *testing.T) {
	t.Parallel()

	g := serve(t, &engine{}, Options{})

	var held []*websocket.Stream

	for range MaxPending {
		stream, _, err := websocket.Dial(t.Context(), g.url, Subprotocol, nil, g.client) //nolint:bodyclose // the stream's Close ends it
		if err != nil {
			t.Fatal(err)
		}

		held = append(held, stream)
	}

	defer func() {
		for _, s := range held {
			_ = s.Close()
		}
	}()

	_, resp, err := websocket.Dial(t.Context(), g.url, Subprotocol, nil, g.client)
	if resp != nil {
		_ = resp.Body.Close()
	}

	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("a third waiting: %v, %v; want 503", resp, err)
	}

	// ONE ADMITTED frees its place.
	if _, err := held[0].Write(helloWith(helloVersion, Interactive, secret[:])); err != nil {
		t.Fatal(err)
	}

	var got [1]byte
	if _, err := io.ReadFull(held[0], got[:]); err != nil || got[0] != welcome {
		t.Fatalf("the welcome: %v %v", got, err)
	}

	if _, err := g.dial(t, Bulk, secret); err != nil {
		t.Errorf("once one was admitted: %v", err)
	}
}

// A CONNECTION WITHOUT THE SECRET HOLDS ITS PLACE until it is closed: MaxPending of them, each
// refused and not yet answering its refusal's close, leave no place for another, which is
// refused before it is upgraded.
func TestAConnectionWithoutTheSecretHoldsItsPlaceUntilItIsClosed(t *testing.T) {
	t.Parallel()

	g := serve(t, &engine{}, Options{})
	wrong := secret
	wrong[0] ^= 1

	var held []*websocket.Stream

	for range MaxPending {
		stream, _, err := websocket.Dial(t.Context(), g.url, Subprotocol, nil, g.client) //nolint:bodyclose // the stream's Close ends it
		if err != nil {
			t.Fatal(err)
		}

		held = append(held, stream)

		if _, err := stream.Write(helloWith(helloVersion, Interactive, wrong[:])); err != nil {
			t.Fatal(err)
		}
	}

	defer func() {
		for _, s := range held {
			_ = s.Close()
		}
	}()

	// THE HELLOS JUDGED: well inside the refusal's close bound (refuseClose), which neither
	// connection answers, so both are refused and still closing.
	time.Sleep(refuseClose / 5)

	_, resp, err := websocket.Dial(t.Context(), g.url, Subprotocol, nil, g.client)
	if resp != nil {
		_ = resp.Body.Close()
	}

	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("another beside two refused and closing: %v, %v; want 503", resp, err)
	}
}

func ended(t *testing.T, s *mux.Session, name string) {
	t.Helper()

	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Fatalf("the %s connection is still open", name)
	}
}

// A NEWER CONNECTION OF A CLASS REPLACES THE OLDER, which ends, and stays the live one when
// the older has gone, so a newer still replaces it; the other class's is kept.
func TestANewerConnectionReplacesTheOlderOfItsClass(t *testing.T) {
	t.Parallel()

	g := serve(t, &engine{}, Options{})

	var interactive []*mux.Session

	bulk, err := g.dial(t, Bulk, secret)
	if err != nil {
		t.Fatal(err)
	}

	for i := range 3 {
		s, err := g.dial(t, Interactive, secret)
		if err != nil {
			t.Fatal(err)
		}

		interactive = append(interactive, s)

		if i > 0 {
			ended(t, interactive[i-1], "older interactive")
		}
	}

	if _, err := roundTrip(t, interactive[2], StreamCDP); err != nil {
		t.Errorf("the newest interactive connection: %v", err)
	}

	if _, err := roundTrip(t, bulk, StreamView); err != nil {
		t.Errorf("the bulk connection: %v", err)
	}
}

// THE ENGINE'S REFUSAL REACHES THE NODE AS IT IS, and any other failure as unavailable,
// with nothing of the failure's own words.
func TestTheEnginesRefusalReachesTheNodeAndNothingElseOfAFailure(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		failure error
		code    string
	}{
		{&mux.Refusal{Code: "not-started"}, "not-started"},
		{errors.New("dial unix /run/billet/engine/cdp: secret path"), mux.RefuseUnavailable},
	} {
		g := serve(t, &engine{refuse: c.failure}, Options{})

		session, err := g.dial(t, Interactive, secret)
		if err != nil {
			t.Fatal(err)
		}

		_, err = roundTrip(t, session, StreamCDP)

		refusal, ok := errors.AsType[*mux.Refusal](err)
		if !ok || refusal.Code != c.code || strings.Contains(err.Error(), "secret path") {
			t.Errorf("%v: answered %v, want refused %s", c.failure, err, c.code)
		}
	}
}

// pings reads frames from stream for d and answers how many were pings.
func pings(stream io.Reader, d time.Duration) int {
	n := 0
	end := time.Now().Add(d)

	for time.Now().Before(end) {
		var head [9]byte
		if _, err := io.ReadFull(stream, head[:]); err != nil {
			return n
		}

		if _, err := io.CopyN(io.Discard, stream, int64(binary.BigEndian.Uint32(head[5:]))); err != nil {
			return n
		}

		if head[0] == 8 {
			n++
		}
	}

	return n
}

// THE BRIDGE PINGS AT ITS PingEvery, as a frame of its own on a connection that carries
// nothing else, read here by a bare node that answers none of them.
func TestTheBridgePingsAtItsInterval(t *testing.T) {
	t.Parallel()

	opts := Options{PingEvery: 50 * time.Millisecond, DeadAfter: 10 * time.Second}
	g := serve(t, &engine{}, opts)

	stream, _, err := websocket.Dial(t.Context(), g.url, Subprotocol, nil, g.client) //nolint:bodyclose // the stream's Close ends it
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = stream.Close() }()

	if _, err := stream.Write(helloWith(helloVersion, Interactive, secret[:])); err != nil {
		t.Fatal(err)
	}

	var got [1]byte
	if _, err := io.ReadFull(stream, got[:]); err != nil {
		t.Fatal(err)
	}

	if n := pings(stream, time.Second); n < 5 {
		t.Errorf("%d pings in a second at one every %s", n, opts.PingEvery)
	}
}

// THE NODE PINGS AT ITS PingEvery too, read here by a bare bridge.
func TestTheNodePingsAtItsInterval(t *testing.T) {
	t.Parallel()

	counted := make(chan int, 1)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, Subprotocol)
		if err != nil {
			counted <- -1

			return
		}

		if _, err := conn.ReadMessage(r.Context()); err != nil {
			counted <- -1

			return
		}

		if err := conn.WriteMessage(r.Context(), []byte{welcome}); err != nil {
			counted <- -1

			return
		}

		counted <- pings(conn.Stream(r.Context()), time.Second)
	}))
	t.Cleanup(srv.Close)

	opts := Options{PingEvery: 50 * time.Millisecond, DeadAfter: 10 * time.Second}

	session, err := Dial(t.Context(), "wss"+strings.TrimPrefix(srv.URL, "https")+Path, nil, srv.Client(), Interactive,
		secret, opts)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = session.Close() }()

	if n := <-counted; n < 5 {
		t.Errorf("%d pings in a second at one every %s", n, opts.PingEvery)
	}
}

// CLOSE ENDS EVERY CONNECTION AT ONCE, a live one, one waiting for its hello and one whose
// stream waits on the engine, refuses any other, and returns once each has ended.
func TestCloseEndsEveryConnectionAtOnce(t *testing.T) {
	t.Parallel()

	e := &engine{block: true}
	g := serve(t, e, Options{HelloWait: time.Minute})

	bulk, err := g.dial(t, Bulk, secret)
	if err != nil {
		t.Fatal(err)
	}

	interactive, err := g.dial(t, Interactive, secret)
	if err != nil {
		t.Fatal(err)
	}

	go func() { _, _ = interactive.Open(t.Context(), []byte(StreamCDP)) }() //nolint:errcheck // the close ends it

	// THE ENGINE'S DIAL HAS BEGUN, and blocks, before the close.
	for began := time.Now(); e.count() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Since(began) > 10*time.Second {
			t.Fatal("the engine was never dialled")
		}
	}

	waiting, _, err := websocket.Dial(t.Context(), g.url, Subprotocol, nil, g.client) //nolint:bodyclose // the stream's Close ends it
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = waiting.Close() }()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	if err := g.b.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}

	ended(t, bulk, "bulk")
	ended(t, interactive, "interactive")

	stop := time.AfterFunc(10*time.Second, func() { _ = waiting.Close() })
	defer stop.Stop()

	if _, err := io.ReadAll(waiting); err == nil {
		t.Error("the connection waiting for its hello was not ended")
	} else if code := websocket.CloseCode(err); code == CloseRefused || code == CloseMalformed {
		t.Errorf("the connection waiting for its hello was closed %d, a refusal", code)
	}

	_, resp, err := websocket.Dial(t.Context(), g.url, Subprotocol, nil, g.client)
	if resp != nil {
		_ = resp.Body.Close()
	}

	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("after close: %v, %v; want 503", resp, err)
	}
}

// ONLY THE BRIDGE'S PATH, AS A WEBSOCKET OF ITS SUBPROTOCOL, is answered.
func TestOnlyTheBridgesPathAndSubprotocolAreAnswered(t *testing.T) {
	t.Parallel()

	g := serve(t, &engine{}, Options{})
	base := "https" + strings.TrimPrefix(strings.TrimSuffix(g.url, Path), "wss")

	for _, c := range []struct {
		path string
		want int
	}{
		{"/", http.StatusNotFound},
		{Path + "/x", http.StatusNotFound},
		{Path, http.StatusBadRequest},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+c.path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}

		resp, err := g.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		_ = resp.Body.Close()

		if resp.StatusCode != c.want {
			t.Errorf("%s: %d, want %d", c.path, resp.StatusCode, c.want)
		}
	}

	_, resp, err := websocket.Dial(t.Context(), g.url, "another", nil, g.client)
	if resp != nil {
		_ = resp.Body.Close()
	}

	if err == nil {
		t.Error("another subprotocol was admitted")
	}
}

// THE BRIDGE'S SERVER is set to bound a request's headers and an idle connection by the hello's
// wait, and keeps no connection alive after an answer that is not an upgrade.
func TestTheBridgesServerIsBounded(t *testing.T) {
	t.Parallel()

	srv := NewBridge([sha256.Size]byte{}, (&engine{}).dial, Options{HelloWait: 3 * time.Second}).Server("")
	if srv.ReadHeaderTimeout != 3*time.Second || srv.IdleTimeout != 3*time.Second || srv.MaxHeaderBytes != 8<<10 {
		t.Errorf("%+v", srv)
	}

	// NO CONNECTION KEPT ALIVE after an answer that is not an upgrade.
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	go func() { _ = srv.Serve(ln) }() //nolint:errcheck // the test's close ends it

	t.Cleanup(func() { _ = srv.Close() })

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ln.Addr().String()+"/", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := ownClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	_ = resp.Body.Close()

	if !resp.Close {
		t.Error("the connection was kept alive")
	}
}

// THE DEFAULTS ARE WHAT THE ENDPOINT WAS MEASURED TO KEEP: a ping every ten seconds, well
// inside the minute it closed a silent connection after.
func TestTheDefaultsAreWhatTheEndpointKeeps(t *testing.T) {
	t.Parallel()

	got := Options{}.mux()
	if got.PingEvery != 10*time.Second || got.DeadAfter != 35*time.Second {
		t.Errorf("ping every %s, dead after %s", got.PingEvery, got.DeadAfter)
	}

	if (Options{}).helloWait() != 5*time.Second {
		t.Errorf("hello wait %s", Options{}.helloWait())
	}

	set := Options{PingEvery: time.Second, DeadAfter: 2 * time.Second, HelloWait: 3 * time.Second}
	if m := set.mux(); m.PingEvery != time.Second || m.DeadAfter != 2*time.Second || set.helloWait() != 3*time.Second {
		t.Errorf("what was set was not kept: %+v", m)
	}
}

// AN ADMITTED CONNECTION GIVES ITS PLACE BACK ONCE: once it has ended, still only MaxPending
// connections wait to be admitted.
func TestAnAdmittedConnectionGivesItsPlaceBackOnce(t *testing.T) {
	t.Parallel()

	g := serve(t, &engine{}, Options{})

	for range 2 {
		s, err := g.dial(t, Interactive, secret)
		if err != nil {
			t.Fatal(err)
		}

		_ = s.Close()
		ended(t, s, "closed")
	}

	// THE BRIDGE'S SIDE ENDED TOO, every connection forgotten.
	deadline := time.Now().Add(10 * time.Second)

	for {
		g.b.mu.Lock()
		left := len(g.b.ends)
		g.b.mu.Unlock()

		if left == 0 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("%d connections still held", left)
		}

		time.Sleep(10 * time.Millisecond)
	}

	var held []*websocket.Stream

	defer func() {
		for _, s := range held {
			_ = s.Close()
		}
	}()

	for range MaxPending {
		stream, _, err := websocket.Dial(t.Context(), g.url, Subprotocol, nil, g.client) //nolint:bodyclose // the stream's Close ends it
		if err != nil {
			t.Fatal(err)
		}

		held = append(held, stream)
	}

	_, resp, err := websocket.Dial(t.Context(), g.url, Subprotocol, nil, g.client)
	if resp != nil {
		_ = resp.Body.Close()
	}

	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("a connection past MaxPending: %v, %v; want 503", resp, err)
	}
}

// A HELLO NOT READ GETS NO CODE, whether its read failed or never began: judged here with a
// context already ended, which ends the read before or after it takes the connection.
func TestAHelloNotReadGetsNoCode(t *testing.T) {
	t.Parallel()

	b := NewBridge(sha256.Sum256(secret[:]), (&engine{}).dial, Options{})
	codes := make(chan int, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, Subprotocol)
		if err != nil {
			codes <- -1

			return
		}

		defer conn.Drop()

		ended, cancel := context.WithCancel(r.Context())
		cancel()

		_, code := b.hello(ended, conn, func() { t.Error("a hello not read gave its place back") })
		codes <- code
	}))
	t.Cleanup(srv.Close)

	for range 20 {
		stream, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(srv.URL, "http"), Subprotocol, nil, nil) //nolint:bodyclose // the stream's Close ends it
		if err != nil {
			t.Fatal(err)
		}

		if code := <-codes; code != 0 {
			t.Errorf("a hello not read was answered %d", code)
		}

		_ = stream.Close()
	}
}
