package edge

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/webauth"
	"github.com/billet-dev/billet/internal/websocket"
)

// errViewerGone is a viewer whose connection ended.
var errViewerGone = errors.New("edge: the live view's viewer is gone")

// earlyReads reads a viewer's messages from before its session's browser runs (#2453), so one
// that left is noticed while the edge waits. What it sends before relay is read
// and carried nowhere, as there is no browser to carry it to.
type earlyReads struct {
	conn     *websocket.Conn
	gone     context.Context //nolint:containedctx // the viewer's connection, which the wait ends with
	relaying atomic.Bool
	msgs     chan []byte
	done     chan struct{}
	wg       sync.WaitGroup
}

func readEarly(wire context.Context, conn *websocket.Conn) *earlyReads {
	gone, left := context.WithCancel(wire)
	e := &earlyReads{conn: conn, gone: gone, msgs: make(chan []byte), done: make(chan struct{})}

	e.wg.Go(func() {
		defer close(e.msgs)
		defer left()

		for {
			msg, err := conn.ReadMessage(wire)
			if err != nil {
				return
			}

			if !e.relaying.Load() {
				if !viewerFrame(msg) {
					return
				}

				continue
			}

			select {
			case e.msgs <- msg:
			case <-e.done:
				return
			}
		}
	})

	return e
}

// relay keeps what the viewer sends from here on for next.
func (e *earlyReads) relay() { e.relaying.Store(true) }

// next is the viewer's next message since relay.
func (e *earlyReads) next() ([]byte, error) {
	msg, ok := <-e.msgs
	if !ok {
		return nil, errViewerGone
	}

	return msg, nil
}

// join ends the reads, and the connection under them, once the view is over.
func (e *earlyReads) join() {
	close(e.done)
	e.conn.Drop()
	e.wg.Wait()
}

// ErrViewPasskeys is a view of a session whose golden's Chrome does not refuse passkeys (#2452),
// told to whoever holds its token without the golden, which its mint names to the application.
// WebSocket close reasons hold 123 bytes, which its message fits.
var ErrViewPasskeys = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
	Message: "this session's browser does not refuse passkeys, whose dialog no live view shows, so no view opens"}

// awaitStart waits for the browser of a session still starting, and answers its view's open
// stream, or none and the close that says why. It ends with whatever ends an open view (its
// token or key, the edge, its viewer), at the token's own expiry, since a view not yet open is
// one the token still has to open, and when the session leaves starting, which the controller
// makes it do by its start_timeout.
func (s *Server) awaitStart(req context.Context, conn *websocket.Conn, g *webauth.Grant, ref ViewRef,
	tokenHash string, recordsHosts bool, early *earlyReads,
) (*ViewStream, int, string) {
	held, release := g.Bind(req)
	defer release()

	ctx, cancel := context.WithTimeout(held, ref.OpensUntil.Sub(s.opts.Views.Now()))
	defer cancel()

	left := context.AfterFunc(early.gone, cancel) //nolint:contextcheck // the viewer's connection is a second lifetime the wait ends with
	defer left()

	// over is why the wait is over whatever the session does, and false while it is not.
	over := func() (int, string, bool) {
		switch {
		case s.base.Err() != nil:
			return websocket.CloseGoingAway, "the control plane is stopping", true
		case early.gone.Err() != nil:
			return websocket.CloseNormal, "", true
		case !g.Holds() || !s.opts.Views.Now().Before(ref.OpensUntil):
			return websocket.CloseAuthorisationEnded, "the live view's token or the key that minted it ended", true
		case ctx.Err() != nil:
			return websocket.CloseRelayLost, "the live view could not wait for its browser; connect again", true
		}

		return 0, "", false
	}

	poll := time.NewTicker(s.views.startPoll)
	defer poll.Stop()

	var told time.Time

	for {
		if now := time.Now(); told.IsZero() || now.Sub(told) >= s.views.startTell {
			told = now

			write, wrote := context.WithTimeout(context.WithoutCancel(req), viewWriteWait)
			err := conn.WriteMessage(write, sessionFrame(recordsHosts, true))

			wrote()

			if err != nil {
				return nil, websocket.CloseRelayLost, "the live view could not be told its browser is starting"
			}
		}

		select {
		case <-poll.C:
		case <-ctx.Done():
		}

		if code, reason, ended := over(); ended {
			return nil, code, reason
		}

		open, opened := context.WithTimeout(ctx, s.views.admitWait)

		// THE TOKEN FIRST, EVERY TIME, as a view opened now would: its stream takes input from
		// the viewer holding it as it opens, which one revoked while it waited must never do.
		var st *ViewStream

		_, refused := s.opts.Views.ResolveView(open, ref.SessionID, tokenHash)
		if refused == nil {
			st, refused = s.opts.Views.OpenView(open, ref)
		}

		opened()

		// ASKED AGAIN ONCE IT ANSWERED, which may take its whole bound: a view that ended
		// meanwhile carries nothing, whatever opened.
		if code, reason, ended := over(); ended {
			if st != nil {
				st.Abort()
				st.End()
			}

			return nil, code, reason
		}

		switch {
		case refused == nil && st.Starting:
		case refused == nil && st.Life.Err() != nil:
			// STOPPED, OR ONLY UNREAD FOR TOO LONG: the next ask is told which.
			st.Abort()
			st.End()
		case refused == nil:
			return st, 0, ""
		case refused.Status == http.StatusServiceUnavailable:
			// COULD NOT TELL, OR NOT JUST NOW, is asked again.
		case refused.Status == http.StatusNotFound:
			return nil, websocket.CloseAuthorisationEnded, "the live view's token or the key that minted it ended"
		case refused == ErrViewPasskeys:
			// THE SESSION RUNS ON (#2452), so its viewer is never told it stopped.
			return nil, websocket.CloseRelayLost, ErrViewPasskeys.Message
		case refused.Status == http.StatusConflict:
			return nil, websocket.CloseMoved, "the browser session stopped running"
		default:
			return nil, websocket.CloseRelayLost, "the live view could not be opened"
		}
	}
}
