package microvmbridge

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/relay/mux"
	"github.com/junioryono/billet/internal/websocket"
)

var secret = [SecretSize]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32}

// engine is a stand-in for the engine's ports: each stream it is dialled for answers with
// its own name and then echoes what it is sent.
type engine struct {
	mu     sync.Mutex
	dialed []Stream
	refuse error
}

func (e *engine) dial(_ context.Context, s Stream) (io.ReadWriteCloser, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.refuse != nil {
		return nil, e.refuse
	}

	e.dialed = append(e.dialed, s)
	near, far := net.Pipe()

	go func() {
		defer func() { _ = far.Close() }()

		if _, err := far.Write([]byte(s + ":")); err != nil {
			return
		}

		_, _ = io.Copy(far, far)
	}()

	return near, nil
}

// serve runs a bridge for secret behind a test server, closed when the test ends.
func serve(t *testing.T, e *engine, opts Options) (*Bridge, string) {
	t.Helper()

	b := NewBridge(sha256.Sum256(secret[:]), e.dial, opts)
	srv := httptest.NewServer(b)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if err := b.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}

		srv.Close()
	})

	return b, "ws" + strings.TrimPrefix(srv.URL, "http") + Path
}

func dial(t *testing.T, url string, class Class, key [SecretSize]byte, opts Options) (*mux.Session, error) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	return Dial(ctx, url, nil, nil, class, key, opts)
}

// roundTrip opens s on session and answers what the engine's port first said and echoed.
func roundTrip(t *testing.T, session *mux.Session, s Stream) (string, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st, err := session.Open(ctx, []byte(s))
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

// A CONNECTION ADMITTED ON THE SECRET CARRIES THE STREAMS ITS CLASS CARRIES to the engine's
// ports, and refuses the others: the interactive one control and CDP, the bulk one the view
// and the input.
func TestAnAdmittedConnectionCarriesItsClassesStreams(t *testing.T) {
	t.Parallel()

	e := &engine{}
	_, url := serve(t, e, Options{})

	for class, streams := range map[Class][2][]Stream{
		Interactive: {{StreamControl, StreamCDP}, {StreamView, StreamInput, "profile"}},
		Bulk:        {{StreamView, StreamInput}, {StreamControl, StreamCDP, ""}},
	} {
		session, err := dial(t, url, class, secret, Options{})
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

			var refusal *mux.Refusal
			if !errors.As(err, &refusal) || refusal.Code != RefuseNotCarried {
				t.Errorf("%s %q: %v, want refused %s", class, s, err, RefuseNotCarried)
			}
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if len(e.dialed) != 4 {
		t.Errorf("the engine was dialled for %v, want each carried stream once", e.dialed)
	}
}

// A WRONG SECRET IS REFUSED, as ErrRefused, and reaches nothing of the engine's.
func TestAWrongSecretIsRefused(t *testing.T) {
	t.Parallel()

	e := &engine{}
	_, url := serve(t, e, Options{})

	wrong := secret
	wrong[31] ^= 1

	if _, err := dial(t, url, Interactive, wrong, Options{}); !errors.Is(err, ErrRefused) {
		t.Fatalf("%v, want ErrRefused", err)
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if len(e.dialed) != 0 {
		t.Errorf("the engine was dialled for %v", e.dialed)
	}
}

// helloOf dials url as a raw WebSocket, sends msg as its first message, and answers the code
// the bridge closed it with.
func helloOf(t *testing.T, url string, msg []byte) int {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	stream, _, err := websocket.Dial(ctx, url, Subprotocol, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = stream.Close() }()

	if msg != nil {
		if _, err := stream.Write(msg); err != nil {
			t.Fatal(err)
		}
	}

	_, err = io.ReadAll(stream)

	return websocket.CloseCode(err)
}

// A HELLO THAT IS NOT EXACTLY ONE IS REFUSED, by CloseRefused: a version or class the bridge
// does not know, a secret short or long, and none within the hello's wait.
func TestAHelloThatIsNotExactlyOneIsRefused(t *testing.T) {
	t.Parallel()

	_, url := serve(t, &engine{}, Options{HelloWait: 200 * time.Millisecond})

	good := append([]byte{helloVersion, byte(Interactive)}, secret[:]...)

	for name, msg := range map[string][]byte{
		"version":  append([]byte{2, byte(Interactive)}, secret[:]...),
		"class 0":  append([]byte{helloVersion, 0}, secret[:]...),
		"class 3":  append([]byte{helloVersion, 3}, secret[:]...),
		"short":    good[:len(good)-1],
		"empty":    {},
		"one byte": {helloVersion},
		"long":     append(append([]byte(nil), good...), 0),
		"no hello": nil,
	} {
		if code := helloOf(t, url, msg); code != CloseRefused {
			t.Errorf("%s: closed %d, want %d", name, code, CloseRefused)
		}
	}
}

// ONLY MaxPending CONNECTIONS WAIT TO BE ADMITTED at once: another is refused before it is
// upgraded, and is admitted once one of them is.
func TestOnlyMaxPendingConnectionsWaitToBeAdmitted(t *testing.T) {
	t.Parallel()

	_, url := serve(t, &engine{}, Options{})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var held []*websocket.Stream

	for range MaxPending {
		stream, _, err := websocket.Dial(ctx, url, Subprotocol, nil, nil)
		if err != nil {
			t.Fatal(err)
		}

		held = append(held, stream)
	}

	_, resp, err := websocket.Dial(ctx, url, Subprotocol, nil, nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("a third waiting: %v, %v; want 503", resp, err)
	}

	_ = resp.Body.Close()

	// ONE ADMITTED frees its place.
	if _, err := held[0].Write(append([]byte{helloVersion, byte(Interactive)}, secret[:]...)); err != nil {
		t.Fatal(err)
	}

	var got [1]byte
	if _, err := io.ReadFull(held[0], got[:]); err != nil || got[0] != welcome {
		t.Fatalf("the welcome: %v %v", got, err)
	}

	if _, err := dial(t, url, Bulk, secret, Options{}); err != nil {
		t.Errorf("once one was admitted: %v", err)
	}

	for _, s := range held {
		_ = s.Close()
	}
}

// A NEWER CONNECTION OF A CLASS REPLACES THE OLDER, which ends; the other class's is kept.
func TestANewerConnectionReplacesTheOlderOfItsClass(t *testing.T) {
	t.Parallel()

	_, url := serve(t, &engine{}, Options{})

	first, err := dial(t, url, Interactive, secret, Options{})
	if err != nil {
		t.Fatal(err)
	}

	bulk, err := dial(t, url, Bulk, secret, Options{})
	if err != nil {
		t.Fatal(err)
	}

	second, err := dial(t, url, Interactive, secret, Options{})
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-first.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the older interactive connection is still open")
	}

	for name, s := range map[string]*mux.Session{"newer interactive": second, "bulk": bulk} {
		stream := StreamCDP
		if s == bulk {
			stream = StreamView
		}

		if _, err := roundTrip(t, s, stream); err != nil {
			t.Errorf("the %s connection: %v", name, err)
		}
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
		_, url := serve(t, &engine{refuse: c.failure}, Options{})

		session, err := dial(t, url, Interactive, secret, Options{})
		if err != nil {
			t.Fatal(err)
		}

		_, err = roundTrip(t, session, StreamCDP)

		var refusal *mux.Refusal
		if !errors.As(err, &refusal) || refusal.Code != c.code || strings.Contains(err.Error(), "secret path") {
			t.Errorf("%v: answered %v, want refused %s", c.failure, err, c.code)
		}
	}
}

// A CONNECTION THAT CARRIES NOTHING STAYS OPEN on its pings, which are frames of its own, past
// the time either side would end it on hearing nothing.
func TestAnIdleConnectionStaysOpenOnItsPings(t *testing.T) {
	t.Parallel()

	opts := Options{PingEvery: 50 * time.Millisecond, DeadAfter: 300 * time.Millisecond}
	_, url := serve(t, &engine{}, opts)

	session, err := dial(t, url, Interactive, secret, opts)
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-session.Done():
		t.Fatalf("an idle connection ended: %v", session.Err())
	case <-time.After(4 * opts.DeadAfter):
	}

	if _, err := roundTrip(t, session, StreamControl); err != nil {
		t.Errorf("after idling: %v", err)
	}
}

// CLOSE ENDS EVERY CONNECTION AND REFUSES ANY OTHER, and returns once each has ended.
func TestCloseEndsEveryConnectionAndRefusesAnother(t *testing.T) {
	t.Parallel()

	b, url := serve(t, &engine{}, Options{})

	var sessions []*mux.Session

	for _, class := range []Class{Interactive, Bulk} {
		s, err := dial(t, url, class, secret, Options{})
		if err != nil {
			t.Fatal(err)
		}

		sessions = append(sessions, s)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := b.Close(ctx); err != nil {
		t.Fatal(err)
	}

	for _, s := range sessions {
		select {
		case <-s.Done():
		case <-time.After(10 * time.Second):
			t.Fatal("a connection outlived the bridge's close")
		}
	}

	_, resp, err := websocket.Dial(ctx, url, Subprotocol, nil, nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("after close: %v, %v; want 503", resp, err)
	}

	_ = resp.Body.Close()
}

// ONLY THE BRIDGE'S PATH, AS A WEBSOCKET OF ITS SUBPROTOCOL, is answered.
func TestOnlyTheBridgesPathAndSubprotocolAreAnswered(t *testing.T) {
	t.Parallel()

	_, url := serve(t, &engine{}, Options{})
	base := "http" + strings.TrimPrefix(strings.TrimSuffix(url, Path), "ws")

	for _, c := range []struct {
		path string
		want int
	}{
		{"/", http.StatusNotFound},
		{Path + "/x", http.StatusNotFound},
		{Path, http.StatusBadRequest},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+c.path, nil)
		if err != nil {
			t.Fatal(err)
		}

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}

		_ = resp.Body.Close()

		if resp.StatusCode != c.want {
			t.Errorf("%s: %d, want %d", c.path, resp.StatusCode, c.want)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, resp, err := websocket.Dial(ctx, url, "another", nil, nil); err == nil {
		t.Error("another subprotocol was admitted")
	} else if resp != nil {
		_ = resp.Body.Close()
	}
}

// A DIAL TAKES ONLY THE BRIDGE'S WELCOME as admitted: a server answering its hello with
// anything else is could-not-tell, never ErrRefused and never a connection.
func TestADialTakesOnlyTheWelcome(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, Subprotocol)
		if err != nil {
			return
		}

		if _, err := conn.ReadMessage(r.Context()); err != nil {
			return
		}

		_ = conn.WriteMessage(r.Context(), []byte{welcome + 1})
		conn.Close(1000, "")
	}))
	t.Cleanup(srv.Close)

	_, err := dial(t, "ws"+strings.TrimPrefix(srv.URL, "http")+Path, Interactive, secret, Options{})
	if err == nil || errors.Is(err, ErrRefused) {
		t.Fatalf("%v, want could-not-tell", err)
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
