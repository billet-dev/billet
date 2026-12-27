package edge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/websocket"
)

// readFrame reads the viewer's next bytes and holds them to want.
func readFrame(t *testing.T, s io.Reader, want []byte, what string) {
	t.Helper()

	got := make([]byte, len(want))
	if _, err := io.ReadFull(s, got); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s: the viewer read %q (%v), want %q", what, got, err, want)
	}
}

func (f *fakeViews) startFor(asks int, then ...*api.Refusal) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.startAsks, f.startRefused = asks, then
}

// A VIEW OPENED WHILE ITS SESSION STARTS IS TOLD SO AND CARRIED ONCE THE BROWSER RUNS (#2453):
// told again while it waits, asked again past a read that could not tell, recorded as opened
// only at the end, and given nothing its viewer sent before.
func TestAViewOfAStartingSessionWaitsForItsBrowser(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, true)
	vr.srv.views.startPoll, vr.srv.views.startTell = 5*time.Millisecond, 20*time.Millisecond
	// AN ADMISSION'S BOUND IS NOT THE WAIT'S: a start takes longer, and its open is still recorded.
	vr.srv.views.admitWait = 50 * time.Millisecond
	vr.views.recordsHosts = true
	vr.views.startFor(-1)

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("a view of a starting session was refused: %v", err)
	}

	for range 3 {
		readFrame(t, s, sessionFrame(true, true), "while it starts")
	}

	if _, err := s.Write(frame('x', "before the browser")); err != nil {
		t.Fatalf("send: %v", err)
	}

	// READ AGAIN AFTER IT, so the edge had time to take the early frame.
	for range 5 {
		readFrame(t, s, sessionFrame(true, true), "after an early message")
	}

	if opened := vr.views.opens(); opened != 0 || vr.views.marks() != 0 {
		t.Fatalf("a view still waiting opened %d streams and recorded %d opens", opened, vr.views.marks())
	}

	unread := &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable, Message: "try again"}
	vr.views.startFor(0, unread, unread)

	// AND THEN THE SESSION'S FRAME WITHOUT IT, past any told meanwhile.
	starting, runs := sessionFrame(true, true), sessionFrame(true, false)

	for {
		head := make([]byte, 5)
		if _, err := io.ReadFull(s, head); err != nil {
			t.Fatalf("read: %v", err)
		}

		rest := make([]byte, int(head[4]))
		if _, err := io.ReadFull(s, rest); err != nil {
			t.Fatalf("read: %v", err)
		}

		got := slices.Concat(head, rest)
		if bytes.Equal(got, runs) {
			break
		}

		if !bytes.Equal(got, starting) {
			t.Fatalf("the viewer read %q before its browser ran", got)
		}
	}

	engine := vr.engineEnd(t)

	vr.views.mu.Lock()
	marked, late := vr.views.marked, vr.views.markLate
	vr.views.mu.Unlock()

	if marked != 1 || late != 0 {
		t.Errorf("the view recorded %d opens, %d of them out of time, want one in time", marked, late)
	}

	sent := frame('f', "a screencast's frame")

	go func() { _, _ = engine.Write(sent) }() //nolint:errcheck // the viewer's read says

	readFrame(t, s, sent, "once it runs")

	typed := frame('x', "after")
	if _, err := s.Write(typed); err != nil {
		t.Fatalf("send: %v", err)
	}

	want := slices.Concat([]byte{kindJoin, 0, 0, 0, 0}, typed)
	got := make([]byte, len(want))

	if _, err := io.ReadFull(engine, got); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("the engine read %q (%v), want what was sent once the browser ran alone", got, err)
	}

	_ = s.Close()

	waitFor(t, func() bool { _, ended, _, _ := vr.views.counts(); return ended == 1 })
	waitFor(t, func() bool {
		vr.srv.views.mu.Lock()
		defer vr.srv.views.mu.Unlock()

		return vr.srv.views.byApp[appID] == 0 && len(vr.srv.views.slots) == 0
	})
}

// A WAIT FOR A STARTING SESSION ENDS AS AN OPEN VIEW DOES, by whatever ends it, saying which,
// opening and recording nothing and giving its place back.
func TestAWaitForAStartingSessionEndsAsWhatEndedIt(t *testing.T) {
	t.Parallel()

	refusal := func(status int) *api.Refusal { return &api.Refusal{Status: status, Message: "refused"} }

	for name, c := range map[string]struct {
		before func(vr *viewRig)
		turn   func(vr *viewRig, stop context.CancelFunc)
		want   int
	}{
		"its token or key revoked": {turn: func(vr *viewRig, _ context.CancelFunc) { vr.srv.views.held.end("v1") },
			want: websocket.CloseAuthorisationEnded},
		"its token expired": {before: func(vr *viewRig) {
			vr.views.skew = -time.Hour
			vr.views.opensUntil = time.Now().Add(-time.Hour + 500*time.Millisecond)
		}, want: websocket.CloseAuthorisationEnded},
		"its token no longer opening": {turn: func(vr *viewRig, _ context.CancelFunc) {
			vr.views.startFor(0, refusal(http.StatusNotFound))
		}, want: websocket.CloseAuthorisationEnded},
		// ITS BROWSER RUNS BY THEN: a stream opened would have taken input from its holder.
		"its token revoked and the edge not told": {turn: func(vr *viewRig, _ context.CancelFunc) {
			vr.views.mu.Lock()
			defer vr.views.mu.Unlock()

			vr.views.gone, vr.views.startAsks = true, 0
		}, want: websocket.CloseAuthorisationEnded},
		// A FAILED START TAKES ITS TOKENS IN THE SAME WRITE, so its token is all that is missing.
		"its token gone with its session": {turn: func(vr *viewRig, _ context.CancelFunc) {
			vr.views.mu.Lock()
			defer vr.views.mu.Unlock()

			vr.views.gone, vr.views.sessionOver = true, true
		}, want: websocket.CloseMoved},
		"its token gone with its session, the edge told": {turn: func(vr *viewRig, _ context.CancelFunc) {
			vr.views.mu.Lock()
			vr.views.sessionOver = true
			vr.views.mu.Unlock()
			vr.srv.views.held.end("v1")
		}, want: websocket.CloseMoved},
		"its token gone, its session unread": {turn: func(vr *viewRig, _ context.CancelFunc) {
			vr.views.mu.Lock()
			defer vr.views.mu.Unlock()

			vr.views.gone, vr.views.endedErr = true, errors.New("unread")
		}, want: websocket.CloseAuthorisationEnded},
		"its session ended": {turn: func(vr *viewRig, _ context.CancelFunc) {
			vr.views.startFor(0, refusal(http.StatusConflict))
		}, want: websocket.CloseMoved},
		// ITS SESSION RUNS ON, so the close never says it stopped (#2452).
		"its browser taking passkeys": {turn: func(vr *viewRig, _ context.CancelFunc) {
			vr.views.startFor(0, ErrViewPasskeys)
		}, want: websocket.CloseRelayLost},
		"another refusal": {turn: func(vr *viewRig, _ context.CancelFunc) {
			vr.views.startFor(0, refusal(http.StatusNotImplemented))
		}, want: websocket.CloseRelayLost},
		"the edge stopping": {turn: func(_ *viewRig, stop context.CancelFunc) { stop() },
			want: websocket.CloseGoingAway},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			base, stop := context.WithCancel(t.Context())
			t.Cleanup(stop)

			vr := newViewRigIn(t, base, false)
			vr.srv.views.startPoll = 5 * time.Millisecond
			vr.views.startFor(-1)

			if c.before != nil {
				c.before(vr)
			}

			s, err := vr.open(t, viewToken)
			if err != nil {
				t.Fatalf("open: %v", err)
			}

			readFrame(t, s, sessionFrame(false, true), "while it starts")

			if c.turn != nil {
				c.turn(vr, stop)
			}

			done := make(chan error, 1)

			go func() {
				_, err := io.ReadAll(s)
				done <- err
			}()

			select {
			case err := <-done:
				// GOING AWAY READS AS THE STREAM'S CLEAN END to a client's stream.
				if code := websocket.CloseCode(err); code != c.want && (c.want != websocket.CloseGoingAway || err != nil) {
					t.Errorf("closed with %d (%v), want %d", code, err, c.want)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the wait never ended")
			}

			vr.gaveBack(t)
		})
	}
}

// gaveBack waits for the view's place to be given back, and holds that nothing was opened.
func (vr *viewRig) gaveBack(t *testing.T) {
	t.Helper()

	waitFor(t, func() bool {
		vr.srv.views.mu.Lock()
		defer vr.srv.views.mu.Unlock()

		return vr.srv.views.byApp[appID] == 0 && len(vr.srv.views.slots) == 0
	})

	if opened := vr.views.opens(); opened != 0 || vr.views.marks() != 0 {
		t.Errorf("a wait that ended opened %d streams and recorded %d opens", opened, vr.views.marks())
	}
}

// A VIEWER THAT LEAVES WHILE ITS SESSION STARTS, or sends what is no frame, gives its place
// back at once: nothing but its own connection says so, as the session goes on starting.
func TestAViewerThatLeavesAStartingSessionIsLetGo(t *testing.T) {
	t.Parallel()

	for name, leave := range map[string]func(s *websocket.Stream) error{
		"closing":  func(s *websocket.Stream) error { return s.Close() },
		"no frame": func(s *websocket.Stream) error { _, err := s.Write([]byte("x")); return err },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			vr := newViewRig(t, false)
			vr.srv.views.startPoll = time.Hour
			vr.views.startFor(-1)

			s, err := vr.open(t, viewToken)
			if err != nil {
				t.Fatalf("open: %v", err)
			}

			readFrame(t, s, sessionFrame(false, true), "while it starts")

			if err := leave(s); err != nil {
				t.Fatalf("leave: %v", err)
			}

			// THE VIEWER'S OWN DOING IS A NORMAL CLOSE, never a browser lost: a client's stream
			// reads it as its clean end, and its own close as an error of its own.
			if _, err := io.Copy(io.Discard, s); name == "no frame" && err != nil {
				t.Errorf("a viewer's own end closed with %d (%v)", websocket.CloseCode(err), err)
			}

			vr.gaveBack(t)
		})
	}
}

// A VIEW WHOSE TOKEN OR SESSION ENDED AS ITS BROWSER'S STREAM OPENED CARRIES NOTHING, its
// stream reset, and says which ended.
func TestAViewEndedAsItsStartingSessionsStreamOpensAdmitsNone(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		turn func(vr *viewRig)
		want int
	}{
		"its token":   {func(vr *viewRig) { vr.srv.views.held.end("v1") }, websocket.CloseAuthorisationEnded},
		"its session": {func(vr *viewRig) { vr.views.stop() }, websocket.CloseMoved},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			endedAsItOpens(t, c.turn, c.want)
		})
	}
}

func endedAsItOpens(t *testing.T, turn func(vr *viewRig), want int) {
	t.Helper()

	vr := newViewRig(t, false)
	vr.srv.views.startPoll = 5 * time.Millisecond
	vr.views.startFor(1)

	asks := 0
	vr.views.during = func() {
		asks++
		switch asks {
		case 2:
			turn(vr)
		case 3:
			// THE LEDGER'S WORD ON A SESSION THAT STOPPED, once it is asked again.
			vr.views.startFor(0, &api.Refusal{Status: http.StatusConflict, Message: "refused"})
		}
	}

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	if _, err := io.ReadAll(s); websocket.CloseCode(err) != want {
		t.Errorf("closed with %v, want %d", err, want)
	}

	waitFor(t, func() bool { _, ended, aborted, _ := vr.views.counts(); return ended == 1 && aborted == 1 })

	if got := vr.views.marks(); got != 0 {
		t.Errorf("a view refused after its wait recorded %d opens", got)
	}
}

// THE EDGE'S SESSION FRAME IS BYTES A VIEWER ALREADY OUT THERE READS, so its spelling is held
// here and not to the encoder's own word.
func TestTheSessionFramesBytes(t *testing.T) {
	t.Parallel()

	for want, got := range map[string][]byte{
		"n\x00\x00\x00\x17{\"records_hosts\":false}":                   sessionFrame(false, false),
		"n\x00\x00\x00\x16{\"records_hosts\":true}":                    sessionFrame(true, false),
		"n\x00\x00\x00\x27{\"records_hosts\":false,\"starting\":true}": sessionFrame(false, true),
	} {
		if string(got) != want {
			t.Errorf("the frame is %q, want %q", got, want)
		}
	}
}

// WHAT A VIEWER SENDS ONCE TOLD ITS BROWSER RUNS IS KEPT for the relay, however late the relay
// begins to read.
func TestAMessageSentOnceTheBrowserRunsIsKept(t *testing.T) {
	t.Parallel()

	served := make(chan *websocket.Conn, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, api.LiveViewSubprotocol)
		if err != nil {
			t.Errorf("accept: %v", err)
		}

		served <- conn
	}))
	t.Cleanup(ts.Close)

	s, resp, err := websocket.DialOffering(t.Context(), "ws"+strings.TrimPrefix(ts.URL, "http"),
		[]string{api.LiveViewSubprotocol}, api.LiveViewSubprotocol, nil, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer s.Close()

	conn := <-served
	early := readEarly(t.Context(), conn)
	defer early.join()

	early.relay()

	want := frame('x', "typed at once")
	if _, err := s.Write(want); err != nil {
		t.Fatalf("send: %v", err)
	}

	// LONG ENOUGH FOR THE READER TO HAVE TAKEN IT before anything asks for it.
	time.Sleep(50 * time.Millisecond)

	got := make(chan []byte, 1)

	go func() { m, _ := early.next(); got <- m }() //nolint:errcheck // the message says

	select {
	case m := <-got:
		if !bytes.Equal(m, want) {
			t.Errorf("the relay read %q, want %q", m, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a message sent once the browser ran was dropped")
	}
}

// A STREAM WHOSE LIFE IS OVER AS IT OPENS is no word on its session, which may only have been unread
// for too long: it is ended, and the next ask opens the view.
func TestAWaitingViewAsksAgainAfterAStreamThatDidNotLast(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	vr.srv.views.startPoll = 5 * time.Millisecond
	vr.views.startFor(1)
	vr.views.mu.Lock()
	vr.views.lostLives = 1
	vr.views.mu.Unlock()

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	readFrame(t, s, sessionFrame(false, true), "while it starts")
	readFrame(t, s, sessionFrame(false, false), "once it runs")

	_, ended, _, _ := vr.views.counts()
	if opened := vr.views.opens(); opened != 2 || ended != 1 {
		t.Errorf("%d streams were opened and %d ended, want two and the first", opened, ended)
	}

	_ = s.Close()
}
