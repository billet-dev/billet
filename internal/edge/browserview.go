package edge

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/webauth"
	"github.com/billet-dev/billet/internal/websocket"
)

// A BROWSER SESSION'S LIVE VIEW (#1022; #1026 builds what a person sees it through):
// GET /api/v1/browser/sessions/{id}/view, a WebSocket a viewer opens with a token its
// application minted for that one session. The token is the request's one credential:
// it travels in the WebSocket's subprotocols, never in the URL, and a request carrying
// an Authorization is refused. A viewer is a browser on the application's own site, so
// any Origin is accepted: nothing ambient authorises the request, only the token it
// sends. The edge terminates the WebSocket and carries the engine's live-view frames,
// one a message: every frame the engine sends to the viewer, and, for a token of input
// alone, each message the viewer sends that is exactly one frame within the engine's
// bound. A view ends with its token's revocation, its key's, its session's end, or the
// edge's, and its relay is reset as lost at every end, so input queued at the node
// never reaches the browser after its authority ended.

// ViewSource is where the edge opens a session's live view by the token its viewer
// holds, and learns which tokens were revoked.
type ViewSource interface {
	// ResolveView is what the token whose SHA-256 is tokenHash opens of session id, once
	// it may open a view now, read without opening anything. Every refusal of the token
	// itself answers alike.
	ResolveView(ctx context.Context, id, tokenHash string) (ViewRef, *api.Refusal)
	// OpenView opens the view ref names, its token, its key and its session read again
	// last, after its stream opened.
	OpenView(ctx context.Context, ref ViewRef) (*ViewStream, *api.Refusal)
	// ConfirmView writes word to the engine of the open view ref names, on a stream of its own, its
	// token, its key and its session read last, after that stream opened and just before the write,
	// and only while still holds. ErrViewEnded is a view proved ended; any error is a word not
	// known to have arrived.
	ConfirmView(ctx context.Context, ref ViewRef, word []byte, still func() bool) error
	// ViewedSessionEnded says whether the session ref opens has ended, which takes its views'
	// tokens with it. Only for a viewer whose token opened it.
	ViewedSessionEnded(ctx context.Context, ref ViewRef) (bool, error)
	// ViewsRevokedSince is the tokens revoked after the cursor, oldest first, at most
	// limit.
	ViewsRevokedSince(ctx context.Context, since time.Time, after string, limit int) ([]EndedSession, error)
	// ViewsStanding says, of each id read, whether a view it opened may stay open; an
	// id absent from the answer names no token.
	ViewsStanding(ctx context.Context, ids []string, now time.Time) (map[string]bool, error)
	// Now is the clock a token's and a key's times are judged against.
	Now() time.Time
	// EmbedOrigins is the embed origins of session id's application, which its viewer
	// page names as its frame-ancestors (#1026): none for a session that does not exist
	// or whose application was removed, and an error could-not-tell, which frames
	// nowhere.
	EmbedOrigins(ctx context.Context, id string) ([]string, error)
}

// ViewRef is what a live view's token opens: its session, its application and the key
// that minted it, which the view is held to, the token's own id, and whether it takes
// input.
type ViewRef struct {
	SessionID, ApplicationID, KeyID, ViewID string
	Input                                   bool
	// OpensUntil is when the token stops opening views, which the handover asks again;
	// KeyExpiresAt the minting key's own expiry, zero for none, which ends an open view.
	OpensUntil, KeyExpiresAt time.Time
}

// ViewStream is an open live view: the relay stream to the engine's view or input
// port, the life of the session's running, and what lets it go and what resets it.
type ViewStream struct {
	Stream io.ReadWriteCloser
	Life   context.Context //nolint:containedctx // the session's running, which the view ends with
	End    func()
	Abort  func()
	// Opened records the view's open, once its viewer's connection is upgraded and never
	// before, so nothing is recorded of a view the edge refused; a view whose open could
	// not be recorded is ended (#1028), for ErrViewEnded or ErrViewMoved as its token's
	// end or its session's stop, and otherwise as a relay lost. Nil records nothing.
	Opened func(context.Context) error
	// RecordsHosts says the session records the hostnames its requests name (#1587), which the
	// edge tells the viewer in its first frame, so the person in the session is told by billet.
	RecordsHosts bool
	// Starting says the session's browser is not running yet and its token stands (#2453):
	// there is no stream, and the edge asks again until there is one. StartingView makes it.
	Starting bool
}

// StartingView is what a view opens of a session whose browser is still starting: nothing
// to relay, reset or let go. life is the edge's, as a running session's is within it.
func StartingView(life context.Context, recordsHosts bool) *ViewStream {
	return &ViewStream{Life: life, End: func() {}, Abort: func() {}, RecordsHosts: recordsHosts,
		Starting: true}
}

// kindSession is the one frame the edge itself sends a viewer, first, once its view is open
// (#1587): {"records_hosts": bool}, and "starting": true beside it while the session's browser
// is not running yet (#2453), sent again while that lasts and once without it when the browser
// runs. A viewer reads the recording from the first alone. No engine sends it, and it is held apart from every kind the
// engine and a viewer speak (guestbrowser's live.go, the viewer's core.js); a viewer that does
// not know it drops it.
const kindSession byte = 'n'

// kindJoin is the frame the edge itself sends an engine on a view of input, once the view is admitted
// (#2500). The engine was told to give nobody the input before it as the stream opened
// (nodeapi.BrowserInputHold). An engine from before it reads it and drops it. It says that this edge
// answers kindConfirm, which an engine asks no other.
const kindJoin byte = 'j'

// kindHas is a viewer's word to its engine of how many pictures it has, and maxHas the longest one carried for a
// token of view.
const (
	kindHas byte = 'g'
	maxHas  int  = 64
)

// sessionFrame is the edge's session frame, in the engine's encoding: its kind, its payload's
// length as four big-endian bytes, and its JSON.
func sessionFrame(recordsHosts, starting bool) []byte {
	payload := []byte(`{"records_hosts":` + strconv.FormatBool(recordsHosts))
	if starting {
		payload = append(payload, `,"starting":true`...)
	}

	payload = append(payload, '}')

	out := make([]byte, 5, 5+len(payload))
	out[0] = kindSession
	binary.BigEndian.PutUint32(out[1:], uint32(len(payload)))

	return append(out, payload...)
}

// The refusals of a view's open record: its token, its key or its application ended
// since its admission, or its session stopped running.
var (
	ErrViewEnded = errors.New("edge: the live view's token or the key that minted it ended")
	ErrViewMoved = errors.New("edge: the browser session stopped running")
)

// The live view's bounds: the views an application and the edge hold at once, the
// engine's largest frame, a viewer's, one frame carried either way (an engine frame
// copied through to the viewer as it is read, its reading included), and a view's
// admission, its reads of the ledger and its stream's open together.
const (
	viewPerApplication = 64
	viewAll            = 512
	maxEngineFrame     = 16 << 20
	maxViewerFrame     = 64 << 10
	viewWriteWait      = 10 * time.Second
	viewAdmitWait      = 45 * time.Second
	// A view of a session still starting asks for its browser every viewStartPoll, and says so
	// again every viewStartTell, so nothing between it and its viewer takes it for idle.
	viewStartPoll = time.Second
	viewStartTell = 20 * time.Second
)

// views is the edge's live-view state, on its own lock.
type views struct {
	mu    sync.Mutex
	byApp map[string]int
	slots chan struct{}
	// held is the grants of the views open, by their token's id, which the watch ends
	// when the token is revoked.
	held inflight
	// frameWait is viewWriteWait and admitWait viewAdmitWait, which a test shortens.
	frameWait, admitWait time.Duration
	// startPoll is viewStartPoll and startTell viewStartTell, which a test shortens.
	startPoll, startTell time.Duration
	// budget is each view's bandwidth, in bytes a second, and pauseCap the longest one
	// wait for it, viewPauseCap, which a test shortens.
	budget   int64
	pauseCap time.Duration
	// edge is every view's bandwidth together (#1346), which each view's frames the engine
	// keeps only the newest of wait for beside its own; input each view's budget for what its
	// viewer sends its engine, in bytes a second.
	edge  *sharedPace
	input int64
	// shares is each application's pace against its share of the edge's budget (#2082), under mu: while
	// views of several applications are sending, each application's views together are held to an equal
	// part of edgeRate, the edge's budget a second, so no one tenant's views spend the budget the others'
	// need. An application whose views sent nothing within the last second takes no part, so one sending
	// alone has the whole of it. An application's share outlives its last view until it has refilled, so a
	// view closed and opened again inherits its debt rather than a fresh burst.
	shares   map[string]*appShare
	edgeRate float64
	// waiting and waitingInput, nil outside a test, are told each wait as it begins: a frame's
	// to the viewer, and a frame's to the engine.
	waiting, waitingInput func(time.Duration)
}

// The live view's bandwidth (#1026): each view's engine frames are held to its budget
// (Options.ViewBandwidth) a second, a second's worth taken at once, and no single wait
// for it is longer than viewPauseCap, well inside the engine's own ten seconds for a
// write to a viewer, which ends one whose write is held that long.
const (
	viewPauseCap = time.Second
	viewBurst    = time.Second
	// viewInputBandwidth is each viewer's budget for what it sends its engine (#1346), and
	// viewInputCharge the least each of its frames is charged, so it bounds a viewer's events as
	// well as its bytes: a second of it is far past what a person types or moves.
	viewInputBandwidth = 1 << 20
	viewInputCharge    = 512
)

// The engine's kinds the edge carries (guestbrowser's live.go), each with the most a viewer reads of
// its payload (sdk/live-view's view.js: MAX_FOCUS, MAX_PAGES) and whether the engine keeps only its
// newest, so a wait for every view's budget holds nothing back that a later one does not carry: the
// screencast frame, the focus and the pages are; the held, ended and refused, each tiny, are not.
// A kind past its bound ends the view as a relay lost, as one past maxEngineFrame does (#1346); a
// kind the engine sends that is not here is read and carried nowhere, so an engine newer than this
// edge has its view go on.
const kindScreencast byte = 'f'

// engineKind is what the edge carries of one engine kind.
type engineKind struct {
	bound  int64
	latest bool
}

var engineKinds = map[byte]engineKind{
	kindScreencast: {bound: maxEngineFrame, latest: true},
	'c':            {bound: 4096, latest: true},
	't':            {bound: 2 << 20, latest: true},
	'd':            {bound: 64 << 10, latest: true},
	'i':            {bound: 4096},
	'e':            {},
	'r':            {},
}

// appShare is one application's pace against its share of the edge's budget, and when its views were last
// carried something, which says whether it is sending whatever size its frames are.
type appShare struct {
	p    pace
	last time.Time
}

// share is application's wait after a frame of n bytes against its share of the edge's budget: the edge's
// rate divided among the applications sending now (this one, and each with a view open whose views were
// carried a frame, focus or page list within the last second), as pace.after. What the application owes is carried across a
// change of rate in bytes, never in time, so a share that grows or shrinks prices its debt at the new rate;
// a share refilled is a fresh one at any rate. Its time never goes back: two views of one application read
// the clock before the lock, and the later reading may charge first.
func (v *views) share(application string, n int64, now time.Time) time.Duration {
	v.mu.Lock()
	defer v.mu.Unlock()

	sh, ok := v.shares[application]
	if !ok || v.edgeRate <= 0 {
		return 0
	}
	if sh.last.After(now) {
		now = sh.last
	}

	sending := 0
	for other := range v.byApp {
		if q, ok := v.shares[other]; other == application || ok && q.last.After(now.Add(-viewBurst)) {
			sending++
		}
	}
	if v.byApp[application] == 0 {
		sending++
	}
	rate := v.edgeRate / float64(sending)
	switch {
	case !sh.p.at.After(now.Add(-viewBurst)):
		sh.p.at = time.Time{}
	case sh.p.rate > 0 && sh.p.rate != rate:
		sh.p.at = now.Add(time.Duration(float64(sh.p.at.Sub(now)) * sh.p.rate / rate))
	}
	sh.p.rate = rate
	sh.last = now

	return sh.p.after(n, now)
}

// forgetRefilled removes the share of every application with no view open whose share has refilled, which
// a fresh one equals. Under mu.
func (v *views) forgetRefilled(now time.Time) {
	for application, sh := range v.shares {
		if v.byApp[application] == 0 && !sh.p.at.After(now.Add(-viewBurst)) {
			delete(v.shares, application)
		}
	}
}

// sharedPace is every view's budget together (#1346): the pace of one view, under its own lock,
// which a kind the engine keeps only the newest of waits for beside its view's own, the longer of
// the two; the control kinds are tiny and wait for their view's own alone. Its waits are a view's,
// at most a second: what a wait holds back the engine drops, carrying the newest after it, and no
// engine's write is held past its own ten seconds. Once every view is down to a message a second,
// the budget gives way rather than holding one longer.
type sharedPace struct {
	mu sync.Mutex
	p  pace
}

// after is the shared pace's wait after a frame of n bytes, as pace.after.
func (s *sharedPace) after(n int64, now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.p.after(n, now)
}

// pace is one view's place against its budget: when the frames it has carried would
// have finished at the budget's rate.
type pace struct {
	rate float64
	cap  time.Duration
	at   time.Time
}

// after is how long the view waits, from now, before it reads the frame after one of n
// bytes: none while it is within its budget and the second's burst, and otherwise what
// it is past it by, at most cap. What is owed is never more than cap from now: a frame
// larger than cap's worth of the budget is carried at one frame every cap, and leaves no
// debt to hold back the small frames after it (the focus, the held, the pages).
func (p *pace) after(n int64, now time.Time) time.Duration {
	if p.rate <= 0 {
		return 0
	}

	if floor := now.Add(-viewBurst); p.at.Before(floor) {
		p.at = floor
	}

	p.at = p.at.Add(time.Duration(float64(n) / p.rate * float64(time.Second)))

	if ceiling := now.Add(p.cap); p.at.After(ceiling) {
		p.at = ceiling
	}

	return max(p.at.Sub(now), 0)
}

var refuseLiveView = &api.Refusal{Status: http.StatusNotFound, Code: api.CodeNotFound, Message: "no such live view"}

// viewGate is what a view is refused for before its token is read: anything but a GET,
// a request carrying an Authorization (the token is its one credential), a handshake
// that is not a WebSocket's offering the live view's subprotocol, and every
// application's views at their bound.
func (s *Server) viewGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method != http.MethodGet:
			api.WriteError(w, http.StatusMethodNotAllowed, api.CodeMethodNotAllowed, "a live view is a GET")

			return
		case len(r.Header.Values("Authorization")) > 0:
			api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest,
				"a live view takes its token alone, in its subprotocols")

			return
		case !websocket.Offers(r, api.LiveViewSubprotocol):
			api.WriteError(w, http.StatusBadRequest, api.CodeBadRequest,
				"a live view is a WebSocket upgrade offering the "+api.LiveViewSubprotocol+" subprotocol")

			return
		}

		select {
		case s.views.slots <- struct{}{}:
			defer func() { <-s.views.slots }()
		default:
			api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable,
				"the control plane holds as many live views open as it may; try again")

			return
		}

		next.ServeHTTP(w, r)
	})
}

// liveViewToken is the token a request offers in its subprotocols: exactly one offer
// of api.LiveViewTokenProtocol followed by a live view's token, whole.
func liveViewToken(r *http.Request) (string, bool) {
	var found []string

	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		for p := range strings.SplitSeq(v, ",") {
			if t, ok := strings.CutPrefix(strings.Trim(p, " \t"), api.LiveViewTokenProtocol); ok {
				found = append(found, t)
			}
		}
	}

	if len(found) != 1 || !strings.HasPrefix(found[0], webauth.LiveViewTokenPrefix) ||
		len(found[0]) != len(webauth.LiveViewTokenPrefix)+mintedTokenChars ||
		tokenRun(found[0][len(webauth.LiveViewTokenPrefix):]) != mintedTokenChars {
		return "", false
	}

	return found[0], true
}

// view serves GET /api/v1/browser/sessions/{id}/view, which viewGate has let through.
// THE ORDER IS THE GUARANTEE: the token is resolved without opening anything, its
// application's place taken (a view past its bound opens nothing, and takes input from
// nobody), its grant held to its key and its token, and only then its stream opened and
// everything read again last; the grant is asked once more just before the upgrade, so
// a revocation the watch saw at any point admits no view.
func (s *Server) view(w http.ResponseWriter, r *http.Request) {
	token, ok := liveViewToken(r)
	if !ok {
		api.WriteError(w, refuseLiveView.Status, refuseLiveView.Code, refuseLiveView.Message)

		return
	}

	admitBy := time.Now().Add(s.views.admitWait)

	admit, cancel := context.WithDeadline(r.Context(), admitBy)
	defer cancel()

	ref, refused := s.opts.Views.ResolveView(admit, r.PathValue("id"), webauth.HashOf(token))
	if refused != nil {
		api.WriteError(w, refused.Status, refused.Code, refused.Message)

		return
	}

	release, ok := s.takeView(ref.ApplicationID)
	if !ok {
		api.WriteError(w, http.StatusTooManyRequests, api.CodeUnavailable,
			"the application holds as many live views open as it may; close one first")

		return
	}
	defer release()

	// THE VIEW'S OWN GRANT, held to the key that minted its token and to the token, so a
	// revocation of either ends it, and ending at the key's own expiry; it is in no
	// request's context, and reaches nothing but this view.
	// THE KEY'S EXPIRY ON THE SOURCE'S CLOCK, as a deadline on this one: what is left of it
	// by the clock it was judged by, from now.
	keyEnds := time.Time{}
	if !ref.KeyExpiresAt.IsZero() {
		keyEnds = time.Now().Add(ref.KeyExpiresAt.Sub(s.opts.Views.Now()))
	}

	g := webauth.NewApplicationGrant(s.base, webauth.Principal{Kind: webauth.KindApplication, //nolint:contextcheck // a view's grant lives as long as the edge, not the request
		Issuer: webauth.IssuerApplication, Subject: "live view", ApplicationID: ref.ApplicationID, KeyID: ref.KeyID},
		nil, keyEnds)
	defer g.End()

	unholdKey := s.holdForKey(ref.KeyID, g)
	defer unholdKey()

	unholdView := s.holdForView(ref.ViewID, g)
	defer unholdView()

	// THE OPEN ENDS WITH THE GRANT: one the watch ended opens no stream.
	bound, unbind := g.Bind(admit)
	defer unbind()

	if !g.Holds() {
		api.WriteError(w, refuseLiveView.Status, refuseLiveView.Code, refuseLiveView.Message)

		return
	}

	st, refused := s.opts.Views.OpenView(bound, ref)
	if refused != nil {
		// A GRANT ENDED, OR A TOKEN PAST ITS TIME, IS NO SUCH VIEW, whatever the open answered.
		if !g.Holds() || !s.opts.Views.Now().Before(ref.OpensUntil) {
			refused = refuseLiveView
		}

		api.WriteError(w, refused.Status, refused.Code, refused.Message)

		return
	}

	switch {
	case !g.Holds() || !s.opts.Views.Now().Before(ref.OpensUntil):
		st.Abort()
		st.End()

		api.WriteError(w, refuseLiveView.Status, refuseLiveView.Code, refuseLiveView.Message)

		return
	// AN ADMISSION PAST ITS BOUND UPGRADES NOTHING, asked of the time itself, since the
	// context's own timer may not have run yet; the token stands, and may try again.
	case admit.Err() != nil || !time.Now().Before(admitBy):
		st.Abort()
		st.End()

		api.WriteError(w, http.StatusServiceUnavailable, api.CodeUnavailable,
			"the live view could not be opened in time; try again")

		return
	case st.Life.Err() != nil:
		st.Abort()
		st.End()

		api.WriteError(w, http.StatusConflict, api.CodeConflict, "the browser session stopped running")

		return
	}

	// A VIEW IS LONG: the edge's read bound is for its own small requests, and a write
	// stays bounded through the upgrade, which clears both.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})                       //nolint:errcheck // a server without deadlines answers ErrNotSupported, and has none to lift
	_ = rc.SetWriteDeadline(time.Now().Add(cdpHandshakeWait)) //nolint:errcheck // a server without deadlines answers ErrNotSupported, and has none to set

	// COUNTED BEFORE THE UPGRADE, AND UNTIL ITS STREAM IS LET GO: once hijacked, the
	// server's shutdown no longer sees it, and the edge's must, its cleanup included.
	s.attaches.running.Add(1)
	defer s.attaches.running.Done()
	defer st.End()

	conn, err := websocket.Accept(w, r, api.LiveViewSubprotocol)
	if err != nil {
		st.Abort()

		return
	}

	wire := context.WithoutCancel(r.Context())
	read := func() ([]byte, error) { return conn.ReadMessage(wire) }
	relaying := func() {}

	// A SESSION STILL STARTING (#2453): its viewer is told so and kept until the browser runs,
	// since a refused handshake shows a browser no reason.
	if st.Starting {
		early := readEarly(wire, conn)
		defer early.join()

		running, code, reason := s.awaitStart(r.Context(), conn, g, ref, webauth.HashOf(token), st.RecordsHosts, early)
		if running == nil {
			if code == websocket.CloseAuthorisationEnded && s.viewedSessionOver(r.Context(), ref) {
				code, reason = websocket.CloseMoved, "the browser session stopped running"
			}

			conn.Close(code, reason)

			return
		}
		defer running.End()

		st, read, relaying = running, early.next, early.relay

		held, release := g.Bind(r.Context())
		defer release()

		opening, cancel := context.WithTimeout(held, s.views.admitWait)
		defer cancel()

		// A VIEWER THAT LEFT BY NOW opened nothing.
		stay := context.AfterFunc(early.gone, cancel) //nolint:contextcheck // the viewer's connection is a second lifetime its open ends with
		defer stay()

		if early.gone.Err() != nil {
			cancel()
		}

		bound = opening
	}

	// RECORDED ONLY ONCE OPEN, within the admission's bound and the grant: an open the
	// ledger did not take is no view, and its viewer may connect again.
	if st.Opened != nil {
		if err := st.Opened(bound); err != nil {
			st.Abort()

			// A SESSION'S END takes its views' tokens with it, which the ledger then answers as ended.
			ended := errors.Is(err, ErrViewEnded) || !g.Holds()
			over := errors.Is(err, ErrViewMoved) || ended && s.viewedSessionOver(r.Context(), ref)

			// SAID AS WHAT ENDED IT, so a viewer whose token ended does not connect again.
			switch {
			case s.base.Err() != nil:
				conn.Close(websocket.CloseGoingAway, "the control plane is stopping")
			case over || st.Life.Err() != nil:
				conn.Close(websocket.CloseMoved, "the browser session stopped running")
			case ended:
				conn.Close(websocket.CloseAuthorisationEnded, "the live view's token or the key that minted it ended")
			default:
				conn.Close(websocket.CloseRelayLost, "the live view's open could not be recorded; connect again")
			}

			return
		}
	}

	// BEFORE ITS VIEWER IS TOLD THE BROWSER RUNS, so nothing sent in answer is dropped.
	relaying()

	// THE SESSION'S OWN WORD FIRST, from the ledger and never the engine (#1587): a view that
	// could not be told it is ended as a relay lost, so it connects again rather than showing a
	// recording session as one that does not say.
	tellCtx, told := context.WithTimeout(r.Context(), viewWriteWait)
	err = conn.WriteMessage(tellCtx, sessionFrame(st.RecordsHosts, false))

	told()

	if err != nil {
		st.Abort()
		conn.Close(websocket.CloseRelayLost, "the live view could not be told of its session; connect again")

		return
	}

	s.relayView(r.Context(), conn, read, g, st, ref)
}

// viewedSessionOver says the ledger proved a view's session over. A TOKEN THAT WENT WITH ITS
// SESSION, as a failed start's does in the same write, is that session's end and no one's revocation
// (#2453); unread, it is what was seen.
func (s *Server) viewedSessionOver(ctx context.Context, ref ViewRef) bool {
	ask, cancel := context.WithTimeout(context.WithoutCancel(ctx), viewWriteWait)
	defer cancel()

	over, err := s.opts.Views.ViewedSessionEnded(ask, ref)

	return err == nil && over
}

// takeView holds a place for one more view of an application, and answers what gives
// it back; false when its places are taken.
func (s *Server) takeView(application string) (func(), bool) {
	s.views.mu.Lock()
	defer s.views.mu.Unlock()

	if s.views.byApp[application] >= viewPerApplication {
		return nil, false
	}

	s.views.forgetRefilled(time.Now())
	s.views.byApp[application]++
	if _, ok := s.views.shares[application]; !ok {
		s.views.shares[application] = &appShare{p: pace{cap: s.views.pauseCap}}
	}

	return func() {
		s.views.mu.Lock()
		defer s.views.mu.Unlock()

		s.views.byApp[application]--
		if s.views.byApp[application] <= 0 {
			delete(s.views.byApp, application)
		}
		s.views.forgetRefilled(time.Now())
	}, true
}

// holdForView holds g under a live view's token until the returned function is called:
// the watch ends every grant held under a token that is revoked.
func (s *Server) holdForView(viewID string, g *webauth.Grant) func() {
	s.views.held.add(viewID, g)

	return func() { s.views.held.remove(viewID, g) }
}

// viewSource is the live views' tokens as a held source.
func (s *Server) viewSource() heldSource {
	return heldSource{what: "live view", set: &s.views.held, endedSince: s.opts.Views.ViewsRevokedSince,
		standing: s.opts.Views.ViewsStanding}
}

// relayView carries the engine's frames to the viewer, and the viewer's to the engine
// for a token of input, until either ends, the grant ends (its token or its key revoked),
// the session stops running, or the edge stops; then it resets the relay and closes
// the WebSocket with the code that says why.
func (s *Server) relayView(req context.Context, conn *websocket.Conn, read func() ([]byte, error),
	g *webauth.Grant, st *ViewStream, ref ViewRef,
) {
	input, application := ref.Input, ref.ApplicationID

	authority, endAuthority := g.Bind(req)
	defer endAuthority()

	stopLife := context.AfterFunc(st.Life, endAuthority) //nolint:contextcheck // the session's running is a second lifetime the view ends with
	defer stopLife()

	// THE CONNECTION'S OWN READS AND WRITES OUTLIVE THE AUTHORITY: the library closes a
	// connection outright when a read's or a write's context ends, which would leave the
	// viewer no close code. They end with the bounded close below.
	wire := context.WithoutCancel(req)

	// ENDED IS ASKED OF THE GRANT AND THE SESSION THEMSELVES, at every frame either way:
	// the authority's own context ends a moment after them, and a frame ready in between
	// is carried no further.
	ended := func() bool {
		return authority.Err() != nil || !g.Holds() || st.Life.Err() != nil || s.base.Err() != nil
	}

	var wg sync.WaitGroup

	budget := pace{rate: float64(s.views.budget), cap: s.views.pauseCap}
	inputBudget := pace{rate: float64(s.views.input), cap: s.views.pauseCap}

	// broke says the engine's stream failed: mid-frame, a frame past its bound, or between
	// frames other than by its end. It is read before the view's own reset, which a read
	// it interrupts would otherwise count.
	var broke atomic.Bool

	confirms := newViewConfirms()

	// THE ENGINE'S FRAMES, one a message, each within the engine's bound and copied
	// through to the viewer as it is read, the whole of it within frameWait of its first
	// byte: the timer ends the view, whose reset wakes a read the engine stalled, so an
	// engine that stops mid-frame or a viewer that stops reading holds nothing past it,
	// and no frame is held whole.
	wg.Go(func() {
		defer endAuthority()

		for {
			first := make([]byte, 1)
			if _, err := io.ReadFull(st.Stream, first); err != nil {
				// THE ENGINE'S STREAM ENDED BETWEEN FRAMES: by its end, or else a relay lost.
				if !errors.Is(err, io.EOF) {
					broke.Store(true)
				}

				return
			}

			// THE EDGE'S OWN KIND FROM THE ENGINE ends the view (#1587): only the edge says what its
			// session records, and an engine saying it is a guest speaking as billet.
			if first[0] == kindSession {
				broke.Store(true)

				return
			}

			// ONE DEADLINE FROM THE FRAME'S FIRST BYTE, for its reading and its writing alike:
			// the timer ends the view, whose reset wakes a read the engine stalled, and a frame
			// past it is never finished as a message. EVERY READ OF IT IS ASKED AFTER whether
			// the view still stands and the frame is in time, and so is its finishing, so no
			// byte read once its view ended is carried and no frame finishes after it.
			by := time.Now().Add(s.views.frameWait)

			stall := time.AfterFunc(time.Until(by), func() {
				broke.Store(true)
				endAuthority()
			})

			may := func() error {
				switch {
				case ended():
					return errViewEnded
				case !time.Now().Before(by):
					return errFrameLate
				}

				return nil
			}

			engine := &gatedReader{r: st.Stream, may: may}

			err := may()
			var (
				n       int64
				dropped bool
				kind    engineKind
				known   bool
			)

			if err == nil {
				var head []byte

				head, n, err = readEngineHead(first, engine)
				kind, known = engineKinds[first[0]]

				switch {
				case err != nil:
				case input && first[0] == kindConfirm:
					// THE EDGE'S ALONE, and never its viewer's.
					var word []byte

					if word, err = confirms.asked(n, engine); err == nil {
						wg.Go(func() { s.confirmView(authority, ref, confirms, word, ended) })
					}
				case !known:
					// A KIND NO VIEWER READS (#1346): read whole and carried nowhere, under its view's
					// own budget, since nothing went out.
					dropped = true
					_, err = io.CopyN(io.Discard, engine, n)
				case n > kind.bound:
					// PAST WHAT A VIEWER READS OF A KIND IT KNOWS: no engine of billet's sends one.
					err = errEngineFrame
				default:
					write, cancel := context.WithDeadline(wire, by)
					err = conn.WriteMessageFrom(write, head, n, engine, may)

					cancel()
				}
			}

			stall.Stop()

			if err != nil {
				if !errors.Is(err, errViewEnded) {
					broke.Store(true)
				}

				return
			}

			// THE BUDGET, BETWEEN FRAMES AND NEVER INSIDE ONE: the engine keeps only each
			// viewer's newest frame, focus and pages, so what this wait holds back is dropped there.
			// Those wait for every view's budget together as well (#1346), and for their application's
			// share of it (#2082), the longest of the three; a
			// control kind, and a frame carried nowhere, wait for the view's own alone. A view's end
			// ends the wait.
			now := time.Now()

			wait := budget.after(5+n, now)
			if !dropped && kind.latest {
				wait = max(wait, s.views.edge.after(5+n, now), s.views.share(application, 5+n, now))
			}

			if wait > 0 {
				if s.views.waiting != nil {
					s.views.waiting(wait)
				}

				pause := time.NewTimer(wait)

				select {
				case <-pause.C:
				case <-authority.Done():
					pause.Stop()

					return
				}
			}
		}
	})

	// THE VIEWER'S MESSAGES: each exactly one frame, carried for a token of input alone;
	// a token of view sends on only how many pictures it has.
	wg.Go(func() {
		defer endAuthority()

		// THE ENGINE GIVES THE INPUT ONLY TO A VIEW IT IS TOLD WAS ADMITTED (#2500), as this one has
		// been by now. An engine from before that reads the frame and drops it.
		if input {
			if err := writeWithin(&wg, st.Stream, joinFrame, s.views.frameWait, ended); err != nil {
				if !errors.Is(err, errViewEnded) {
					broke.Store(true)
				}

				return
			}
		}

		for {
			msg, err := read()
			if err != nil || !viewerFrame(msg) || ended() {
				return
			}

			// A TOKEN OF VIEW SENDS NOTHING ON but how many pictures its viewer has.
			if !input && (msg[0] != kindHas || len(msg) > maxHas) {
				continue
			}

			if msg[0] == kindAnswer {
				confirms.answering()
			}

			// A WRITE TO THE ENGINE WITHIN frameWait: one the relay holds past it ends the view,
			// whose reset frees it, so a viewer gone is never kept by its last frame; the write
			// is joined with the relay's own work.
			// A WRITE THAT FAILED, OR TOOK PAST ITS BOUND, IS THE ENGINE'S, recorded before this
			// loop ends the view, as the engine's own read records its failure.
			if err := writeWithin(&wg, st.Stream, msg, s.views.frameWait, ended); err != nil {
				if !errors.Is(err, errViewEnded) {
					broke.Store(true)
				}

				return
			}

			// ITS INPUT'S BUDGET, BETWEEN FRAMES (#1346): one viewer never floods its engine's input
			// port; it waits to be read, holding nothing of the engine's. A view's end ends the wait.
			if wait := inputBudget.after(max(int64(len(msg)), viewInputCharge), time.Now()); wait > 0 {
				if s.views.waitingInput != nil {
					s.views.waitingInput(wait)
				}

				pause := time.NewTimer(wait)

				select {
				case <-pause.C:
				case <-authority.Done():
					pause.Stop()

					return
				}
			}
		}
	})

	<-authority.Done()

	lost := broke.Load()

	// EVERY END RESETS THE RELAY AS LOST, as a CDP stream's does: no input queued at the
	// node reaches the browser after its authority ended.
	st.Abort()

	code, reason := websocket.CloseNormal, ""

	// THE EDGE'S STOP FIRST: the grant and the session's running both end with it, and
	// neither is why.
	switch {
	case s.base.Err() != nil:
		code, reason = websocket.CloseGoingAway, "the control plane is stopping"
	case !g.Holds():
		code, reason = websocket.CloseAuthorisationEnded, "the live view's token or the key that minted it ended"
	case st.Life.Err() != nil:
		code, reason = websocket.CloseMoved, "the browser session stopped running"
	case lost:
		code, reason = websocket.CloseRelayLost, "the browser session's engine did not finish a frame"
	}

	conn.Close(code, reason)

	wg.Wait()
}

// errEngineFrame is an engine frame past the bound.
var errEngineFrame = errors.New("edge: an engine frame past the bound")

// readEngineHead reads the rest of a live-view frame's head from the engine, after its
// first byte: its kind and its four-byte big-endian length, at most maxEngineFrame, which
// the payload's copy reads.
func readEngineHead(first []byte, r io.Reader) ([]byte, int64, error) {
	head := make([]byte, 5)
	copy(head, first)

	if _, err := io.ReadFull(r, head[1:]); err != nil {
		return nil, 0, err
	}

	n := binary.BigEndian.Uint32(head[1:])
	if n > maxEngineFrame {
		return nil, 0, errEngineFrame
	}

	return head, int64(n), nil
}

// errViewEnded is a frame not carried because its view ended; errFrameLate an engine
// frame past its deadline, and errWriteLate a write to the engine past its bound.
var (
	errViewEnded = errors.New("edge: the live view ended")
	errFrameLate = errors.New("edge: an engine frame past its deadline")
	errWriteLate = errors.New("edge: a write to the engine past its bound")
)

// gatedReader reads r, answering may's refusal in place of whatever a read brought once
// may refuses.
type gatedReader struct {
	r   io.Reader
	may func() error
}

func (g *gatedReader) Read(p []byte) (int, error) {
	n, err := g.r.Read(p)
	if refused := g.may(); refused != nil {
		return 0, refused
	}

	return n, err
}

// writeWithin writes p to w in work joined by wg: nil once written, errViewEnded when
// the view had ended as the write began, and otherwise the write's error or one that it
// did not finish within d; the caller's end then resets w, which ends the write left
// waiting, and wg is waited for before the view lets anything go.
func writeWithin(wg *sync.WaitGroup, w io.Writer, p []byte, d time.Duration, ended func() bool) error {
	by := time.Now().Add(d)
	done := make(chan error, 1)

	wg.Go(func() {
		// ASKED AGAIN AS THE WRITE BEGINS, which a scheduler may run late.
		if ended() {
			done <- errViewEnded

			return
		}

		_, err := w.Write(p)
		done <- err
	})

	wait := time.NewTimer(time.Until(by))
	defer wait.Stop()

	select {
	case err := <-done:
		// A WRITE THAT FINISHED PAST ITS BOUND IS LATE, whichever the select took.
		if err == nil && !time.Now().Before(by) {
			return errWriteLate
		}

		return err
	case <-wait.C:
		return errWriteLate
	}
}

// viewerFrame says msg is exactly one live-view frame within the viewer's bound.
func viewerFrame(msg []byte) bool {
	return len(msg) >= 5 && len(msg)-5 <= maxViewerFrame && int(binary.BigEndian.Uint32(msg[1:5])) == len(msg)-5
}
