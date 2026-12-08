package microvmbridge

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/relay/mux"
	"github.com/junioryono/billet/internal/websocket"
)

// Dialer reaches the engine's port a stream names. It answers a *mux.Refusal for what the
// engine refuses; any other error is sent as mux.RefuseUnavailable.
type Dialer func(ctx context.Context, s Stream) (io.ReadWriteCloser, error)

// Bridge is the guest's half: an http.Handler admitting a connection only on the session's
// secret, holding at most one live connection of each class (a newer admitted one replaces
// the older, since only the node holds the secret and one it lost is not heard from until
// DeadAfter), and joining each stream to the engine's port through its Dialer. It exists
// only once the fork is proved, so nothing is admitted before.
type Bridge struct {
	digest [sha256.Size]byte
	dial   Dialer
	opts   Options

	// life ends every connection when the bridge closes.
	life context.Context
	end  context.CancelFunc

	mu      sync.Mutex
	closed  bool
	pending int
	live    map[Class]*mux.Session
	wg      sync.WaitGroup
}

// NewBridge is a bridge for the session whose secret's SHA-256 is digest.
func NewBridge(digest [sha256.Size]byte, dial Dialer, opts Options) *Bridge {
	life, end := context.WithCancel(context.Background())

	return &Bridge{digest: digest, dial: dial, opts: opts, life: life, end: end, live: map[Class]*mux.Session{}}
}

// Server is the bridge's HTTP server for addr: a request's headers bounded in time and
// size. A connection's own life is the multiplexer's, so no write or read timeout bounds it.
func (b *Bridge) Server(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           b,
		ReadHeaderTimeout: HelloWait,
		MaxHeaderBytes:    8 << 10,
	}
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

	if !b.take() {
		http.Error(w, "the bridge holds as many connections as it admits", http.StatusServiceUnavailable)

		return
	}

	defer b.wg.Done()

	conn, err := websocket.Accept(w, r, Subprotocol)
	if err != nil {
		b.release(nil, 0)

		return
	}

	class, ok := b.hello(conn)
	if !ok {
		b.release(nil, 0)
		conn.Close(CloseRefused, "refused")

		return
	}

	session := mux.Accept(b.life, conn.Stream(b.life), b.opts.mux(), b.handler(class))
	b.release(session, class)

	session.Wait()
	b.forget(class, session)
}

// take counts a connection about to be upgraded, or refuses it when the bridge is closed or
// already holds MaxPending not yet admitted. Every taken connection is joined by Close.
func (b *Bridge) take() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed || b.pending >= MaxPending {
		return false
	}

	b.pending++
	b.wg.Add(1)

	return true
}

// release ends a connection's pending count; with a session, it makes the session its
// class's live one, closing the one it replaces. A session admitted as the bridge closes
// ends with the bridge's life, which it runs under.
func (b *Bridge) release(session *mux.Session, class Class) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.pending--

	if session == nil {
		return
	}

	if old := b.live[class]; old != nil {
		_ = old.Close()
	}

	b.live[class] = session
}

// forget removes session as its class's live one, unless a newer one replaced it.
func (b *Bridge) forget(class Class, session *mux.Session) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.live[class] == session {
		delete(b.live, class)
	}
}

// hello reads and judges a connection's hello within its wait, and answers its welcome.
func (b *Bridge) hello(conn *websocket.Conn) (Class, bool) {
	// THE WAIT CLOSES THE CONNECTION AS A REFUSAL: a read whose context ended would close it
	// with no code the node could tell a refusal by.
	late := time.AfterFunc(b.opts.helloWait(), func() { conn.Close(CloseRefused, "no hello") })
	defer late.Stop()

	ctx := b.life

	msg, err := conn.ReadMessage(ctx)
	if err != nil || len(msg) != helloSize || msg[0] != helloVersion {
		return 0, false
	}

	class := Class(msg[1])
	if class != Interactive && class != Bulk {
		return 0, false
	}

	sum := sha256.Sum256(msg[2:])
	if subtle.ConstantTimeCompare(sum[:], b.digest[:]) != 1 {
		return 0, false
	}

	if err := conn.WriteMessage(ctx, []byte{welcome}); err != nil {
		return 0, false
	}

	// A WAIT THAT ENDED ALL THE SAME has closed, or is closing, the connection.
	if !late.Stop() {
		return 0, false
	}

	return class, true
}

// handler joins an open its class carries to the engine's port.
func (b *Bridge) handler(class Class) mux.Handler {
	return func(ctx context.Context, open []byte) (io.ReadWriteCloser, error) {
		s := Stream(open)
		if !class.Carries(s) {
			return nil, &mux.Refusal{Code: RefuseNotCarried}
		}

		far, err := b.dial(ctx, s)
		if err != nil {
			var refusal *mux.Refusal
			if errors.As(err, &refusal) {
				return nil, refusal
			}

			return nil, &mux.Refusal{Code: mux.RefuseUnavailable}
		}

		return far, nil
	}
}

// Close ends every connection and refuses any other, and waits, within deadline's
// context, for each to end.
func (b *Bridge) Close(ctx context.Context) error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()

	// THE BRIDGE'S LIFE ENDING ends every connection: each session, and each hello, runs
	// under it.
	b.end()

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
