package microvmbridge

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/relay/mux"
	"github.com/billet-dev/billet/internal/websocket"
)

// Dialer reaches the engine's port a stream names. A *mux.Refusal is sent to the node as
// it is, and any other error as mux.RefuseUnavailable with none of its words.
type Dialer func(ctx context.Context, s Stream) (io.ReadWriteCloser, error)

// refuseClose bounds a refusal's close: a peer that does not answer it has its connection
// closed under it, so a refused connection holds its place for at most this long.
const refuseClose = time.Second

// Bridge is the guest's half: an http.Handler admitting a connection only on the session's
// secret, holding at most one live connection of each class (a newer admitted one replaces
// the older, since only the node holds the secret and one it lost is not heard from until
// DeadAfter), and joining each stream to the engine's port through its Dialer. It exists
// only once the fork is proved, so nothing is admitted before.
type Bridge struct {
	digest [sha256.Size]byte
	dial   Dialer
	opts   Options

	mu      sync.Mutex
	closed  bool
	pending int
	live    map[Class]*mux.Session
	// ends cancels each connection's context, which its hello and its session run under, so
	// Close ends every one.
	ends map[*int]context.CancelFunc
	wg   sync.WaitGroup
}

// NewBridge is a bridge for the session whose secret's SHA-256 is digest.
func NewBridge(digest [sha256.Size]byte, dial Dialer, opts Options) *Bridge {
	return &Bridge{digest: digest, dial: dial, opts: opts, live: map[Class]*mux.Session{},
		ends: map[*int]context.CancelFunc{}}
}

// Server is the bridge's HTTP server for addr: a request's headers bounded by the hello's
// wait and in size, and no connection kept alive after an answer that is not an upgrade. A
// connection's own life is the multiplexer's, so no write or read timeout bounds it.
func (b *Bridge) Server(addr string) *http.Server {
	srv := &http.Server{
		Addr:              addr,
		Handler:           b,
		ReadHeaderTimeout: b.opts.helloWait(),
		IdleTimeout:       b.opts.helloWait(),
		MaxHeaderBytes:    8 << 10,
	}
	srv.SetKeepAlivesEnabled(false)

	return srv
}

// ServeHTTP admits one connection and serves it until it ends.
func (b *Bridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != Path {
		http.NotFound(w, r)

		return
	}

	if !websocket.Offers(r, Subprotocol) {
		http.Error(w, "a WebSocket offering "+Subprotocol+" only", http.StatusBadRequest)

		return
	}

	// THE CONNECTION'S OWN LIFE, under the request's values and never its end, which a
	// hijacked connection's request does not mark; Close cancels it.
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	defer cancel()

	key, ok := b.take(cancel)
	if !ok {
		http.Error(w, "the bridge holds as many connections as it admits", http.StatusServiceUnavailable)

		return
	}

	// A PLACE TAKEN IS GIVEN BACK on every path, a panic's included, once: by a connection that
	// never proved the secret only once it is closed, since one closing still counts against the
	// MicroVM's connections and net/http never closes a connection it handed over; by one that
	// proved it just before its welcome.
	var conn *websocket.Conn

	admitted, released := false, false

	defer func() {
		if !admitted {
			if conn != nil {
				conn.Drop()
			}

			if !released {
				b.unpend()
			}
		}

		b.done(key)
	}()

	conn, err := websocket.Accept(w, r, Subprotocol)
	if err != nil {
		return
	}

	// ITS PLACE IS GIVEN BACK BEFORE ITS WELCOME IS WRITTEN, so a node that read its welcome
	// finds the place free for its next connection (a dial right after one was refused 503,
	// 84 runs in 6000 on one CPU, 2026-12-09).
	class, code := b.hello(ctx, conn, func() {
		b.unpend()

		released = true
	})
	if code != 0 {
		conn.CloseBy(code, "", time.Now().Add(refuseClose))

		return
	}

	// NOT READ, OR NOT WELCOMED: dropped with no code, as the deferred drop does.
	if class == 0 {
		return
	}

	session := mux.Accept(ctx, conn.Stream(ctx), b.opts.mux(), b.handler(class))
	admitted = true

	b.admit(session, class)
	session.Wait()
	b.forget(class, session)
}

// take counts a connection about to be upgraded and keeps its cancel for Close, or refuses
// it when the bridge is closed or already holds MaxPending not yet proved by their hello.
func (b *Bridge) take(cancel context.CancelFunc) (*int, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed || b.pending >= MaxPending {
		return nil, false
	}

	key := new(int)
	b.pending++
	b.ends[key] = cancel
	b.wg.Add(1)

	return key, true
}

// unpend gives a place back.
func (b *Bridge) unpend() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.pending--
}

// done forgets a connection's cancel and lets Close's wait go.
func (b *Bridge) done(key *int) {
	b.mu.Lock()
	delete(b.ends, key)
	b.mu.Unlock()

	b.wg.Done()
}

// admit makes a session, whose place was given back before its welcome, its class's live
// one, closing the one it replaces once the lock is let go.
func (b *Bridge) admit(session *mux.Session, class Class) {
	b.mu.Lock()
	old := b.live[class]
	b.live[class] = session
	b.mu.Unlock()

	if old != nil {
		_ = old.Close()
	}
}

// forget removes session as its class's live one, unless a newer one replaced it.
func (b *Bridge) forget(class Class, session *mux.Session) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.live[class] == session {
		delete(b.live, class)
	}
}

// hello reads and judges a connection's hello and answers its welcome, within the hello's
// wait, calling release once the secret is proved, just before it writes the welcome: the
// class it was admitted as, the code to close it with for a hello read whole and judged, or
// neither, for a hello not read (a text message among them, which no node sends) or a
// welcome not written, which closes with no code: the node takes that as could-not-tell,
// never as a refusal.
func (b *Bridge) hello(ctx context.Context, conn *websocket.Conn, release func()) (Class, int) {
	ctx, cancel := context.WithTimeout(ctx, b.opts.helloWait())
	defer cancel()

	msg, err := conn.ReadMessage(ctx)
	if err != nil {
		return 0, 0
	}

	if len(msg) != helloSize || msg[0] != helloVersion {
		return 0, CloseMalformed
	}

	class := Class(msg[1])
	if class != Interactive && class != Bulk {
		return 0, CloseMalformed
	}

	sum := sha256.Sum256(msg[2:])
	if subtle.ConstantTimeCompare(sum[:], b.digest[:]) != 1 {
		return 0, CloseRefused
	}

	release()

	if err := conn.WriteMessage(ctx, []byte{welcome}); err != nil {
		return 0, 0
	}

	return class, 0
}

// handler joins an open its class carries to the engine's port.
func (b *Bridge) handler(class Class) mux.Handler {
	return func(ctx context.Context, open []byte) (io.ReadWriteCloser, error) {
		s := Stream(open)
		if !class.Carries(s) {
			return nil, &mux.Refusal{Code: RefuseNotCarried}
		}

		return b.dial(ctx, s)
	}
}

// Close ends every connection, those waiting for their hello included, and refuses any
// other, and waits, within ctx, for each to end.
func (b *Bridge) Close(ctx context.Context) error {
	b.mu.Lock()
	b.closed = true

	for _, end := range b.ends {
		end()
	}
	b.mu.Unlock()

	done := make(chan struct{})

	go func() {
		b.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
