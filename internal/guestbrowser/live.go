package guestbrowser

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// THE LIVE VIEW, ON ViewPort AND InputPort, IS FRAMES BOTH WAYS: a kind byte, a
// four-byte big-endian length, and the payload. The engine sends the watched page's
// screencast, the focused field, the pages there are and whether this viewer holds
// input. On ViewPort nothing a viewer sends is acted on but how many pictures it has. On InputPort a connection joins
// once the edge says its view was admitted (kindJoin), and the viewer that
// joined last holds input: it may choose the page to watch and send pointer, touch, key
// and text events, each naming the page and the document it was watching, as a frame
// names them, so an event meant for one document is dropped once its page has gone or
// committed another; and nothing is taken for a document until a frame of it was sent. One screencast runs, on the page being watched, and every viewer is
// sent its latest frame and its latest list of pages and focus: one that cannot keep up
// misses some rather than holding the others back. Input is dispatched and never
// recorded, and nothing a page shows or a person types reaches a log.

// The frame kinds.
const (
	// From the engine.
	kindFrame   byte = 'f' // a meta length (four bytes), the meta's JSON, and a JPEG
	kindFocus   byte = 'c' // Focus as JSON
	kindPages   byte = 't' // the pages as JSON
	kindInput   byte = 'i' // {"held": bool}
	kindEnded   byte = 'e' // no payload: there is no browser, or it has ended
	kindRefused byte = 'r' // no payload: too many viewers
	kindDialog  byte = 'd' // {"dialog": the watched page's open dialog, or null}
	kindConfirm byte = 'q' // a question's word: the edge's alone, whether its viewer may still act (confirm.go)
	// From any viewer, whose pictures say that they are counted (confirmed.go).
	kindHas byte = 'g' // {"pictures": how many it was sent so far}
	// From a viewer on InputPort holding input; dropped from any other.
	kindHold    byte = 'h' // no payload: the node's, first on an input connection the edge will say is admitted
	kindJoin    byte = 'j' // joinWord, or no payload: the edge's, on an input connection it admitted
	kindSelect  byte = 's' // {"id": page}
	kindPointer byte = 'p'
	kindTouch   byte = 'o'
	kindKey     byte = 'k'
	kindText    byte = 'x' // {"page": page, "text": "..."}
	kindAnswer  byte = 'a' // {"page": page, "id": dialog, "accept": bool, "text": "...", "user": "...", "password": "..."}
	// The edge's, first on an input connection of its own.
	kindConfirmed byte = 'y' // the word of the question it says yes to
)

// The live view's bounds. A view and an input connection are counted apart, so views
// cannot take the input port's room.
const (
	maxViewerFrame   = 64 << 10
	maxEngineFrame   = 16 << 20
	maxViewers       = 8
	maxInputViewers  = 2
	maxPages         = 64
	maxPageText      = 2048
	maxInsertText    = 8192
	maxKeyText       = 32
	maxCoordinate    = 100_000
	viewerWriteBound = 10 * time.Second
	inputCallBound   = 5 * time.Second
	// leftEndBound is how long the answer to an end of what was left on a page is waited for: a page
	// left may answer nothing, and the input of the page being watched waits behind it. One that could
	// not be written is tried again leftEndRetry later.
	leftEndBound  = 250 * time.Millisecond
	leftEndRetry  = time.Second
	castCallBound = 10 * time.Second
	viewerControl = 8
	// AdmitWait is how long an input connection waits for its first byte before it takes the
	// input without one, as a billet from before kindHold (#2500) sends none. NEVER SHORTER: a node
	// already deployed writes the hold within a bound of its own, set under this one.
	AdmitWait = 5 * time.Second
	// pendingViewers is how many connections a port holds beyond its viewers, joined,
	// turned away or ended and still saying so; one more is closed at once. An ended
	// viewer is given endedWriteBound to be told, so its room comes back soon.
	pendingViewers  = 4
	endedWriteBound = time.Second
	// castRetry and castRetryMax are the backoff of a screencast that did not start, on
	// a page still being watched.
	castRetry    = time.Second
	castRetryMax = 30 * time.Second
	focusEvery   = 250 * time.Millisecond
	castQuality  = 70
	castMaxSide  = 1920
)

// errViewerFrame is a viewer's frame past the bound.
var errViewerFrame = errors.New("guestbrowser: a live-view frame over the bound")

// writeLiveFrame writes one frame.
func writeLiveFrame(w io.Writer, kind byte, payload []byte) error {
	_, err := w.Write(frameBytes(kind, payload))

	return err
}

// readLiveFrame reads one frame of at most limit bytes of payload.
func readLiveFrame(r io.Reader, limit int) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}

	n := binary.BigEndian.Uint32(hdr[1:])
	if int64(n) > int64(limit) {
		return 0, nil, errViewerFrame
	}

	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		// AN END INSIDE A FRAME is a cut, though it came before the payload's first byte.
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}

		return 0, nil, err
	}

	return hdr[0], payload, nil
}

func frameBytes(kind byte, payload []byte) []byte {
	buf := make([]byte, 5+len(payload))
	buf[0] = kind
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(payload)))
	copy(buf[5:], payload)

	return buf
}

// livePage is one page there is to watch. doc is the number its frames are sent under and
// input names, never reused in a browser: new at every commit of its main frame, since a page's
// target outlives a navigation and an event bound to the target alone would follow the tab to the
// next site; and new as the cast moves on from it, so what was meant for one showing of it is
// never taken in the next. shown says a frame under that number was sent.
type livePage struct {
	session string
	target  string
	order   uint64
	doc     uint64
	shown   bool
	url     string
	title   string
	// hold is where the first frame read after a commit of the cast page stands (#2155).
	hold frameHold
	// mainFrame and loader are the frame and the document its last commit named, and painted
	// whether that document's first paint since was read, or it was restored having painted (#2191).
	mainFrame string
	loader    string
	painted   bool
	// dialog is the one its script has open, or nil (#2452).
	dialog *liveDialog
	// made is the number doc had as its document was made, which it keeps however often it is shown:
	// what is left down on it is owed to that document (#2612).
	made uint64
	// running is whether Chrome may be casting it: from its start's writing until a stop is answered. A
	// start whose answer never came may have begun it all the same.
	running bool
}

// frameHold is how the first frame read after a commit of the cast page is taken (#2155): it may
// still show the document before the commit, Chrome having sent the last frame of it after the
// commit (measured after about one commit in five on two animating pages), so it is shown and takes
// no input; the next frame read is stamped a document of its own, so input aimed at the held frame
// never lands on it. A page that sends no second frame (a static page sends one) has its held frame
// take input firstPaintMargin after its document's first paint was read (#2191), or at
// firstFrameCap if no first paint is read.
type frameHold uint8

const (
	// holdNone is a page whose frames are taken as they are read.
	holdNone frameHold = iota
	// holdFirst is a page committed while Chrome may be casting it, whose first frame is still to be read.
	holdFirst
	// holdSecond is a page whose first frame after its commit was read, and is held.
	holdSecond
)

// The held frame's release (#2191). A frame of the old page was always read before its new
// document's first paint, and the next frame within 7 ms of that paint either side, however late
// the paint (a stylesheet held 300 ms, browser engine record); a page that sends one frame sends it
// within 9 ms of its first paint. So a held frame takes input firstPaintMargin after its document's
// first paint was read, by when a frame of the old page has been replaced; and firstFrameCap after
// it was read if no first paint is, so a page whose paint is never said still takes input.
const (
	firstPaintMargin = 50 * time.Millisecond
	firstFrameCap    = 2 * time.Second
)

// viewer is one connection watching. What changes often waits in a slot of one, the
// latest replacing what was not yet written; ctrl carries the few messages that must
// each arrive (whether it holds input, that the browser ended).
type viewer struct {
	input bool
	// confirms is whether its edge answers whether it may still act.
	confirms bool
	// act is its leave to act on the page, which ends before its connection does.
	act act
	// asking is how many passwords of its person are being asked about, and asked wakes its writer as one is over.
	// holds counts the times it was the first.
	asking atomic.Int32
	holds  atomic.Uint64
	asked  chan struct{}
	seq    uint64
	// endBy is when an ended viewer's last writes must be done, or zero while it lasts;
	// deadlineMu orders choosing a write's deadline with setting it, so an end's never
	// gives way to a write's longer one.
	deadlineMu sync.Mutex
	endBy      time.Time
	frame      chan []byte
	pages      chan []byte
	focus      chan []byte
	dialog     chan []byte
	ctrl       chan []byte
	done       chan struct{}
	once       sync.Once
	// touches is how many of its touches' ends the engine is done with, the last at touchedAt, and
	// settled how many of them had settled when the focus was last read (#1347). Under the hub's lock.
	touches, settled touchCount
	touchedAt        time.Time
	// keys is how far the engine is with what it typed, and read how far it was when the focus was last read.
	// Under the hub's lock.
	keys, read keyCount
	// confirmed is how many pictures it was sent and has.
	confirmed *confirmed
}

// touchCount is how many of a viewer's touches ended, and the last of them, by its place, that the
// page never had the end of: a dialog was open, or another document shown (#2504). 0 is none.
type touchCount struct{ ended, dropped uint64 }

func newViewer(input bool) *viewer {
	return &viewer{input: input, act: act{gone: make(chan struct{})}, frame: make(chan []byte, 1), pages: make(chan []byte, 1),
		focus: make(chan []byte, 1), dialog: make(chan []byte, 1), ctrl: make(chan []byte, viewerControl), asked: make(chan struct{}, 1), done: make(chan struct{}),
		confirmed: newConfirmed()}
}

func (v *viewer) end() {
	v.act.stop()
	v.once.Do(func() { close(v.done) })
}

// latest leaves msg as the one waiting in slot, replacing any not yet written. Only
// the hub sends, under its lock, so nothing races it to the slot.
func latest(slot chan []byte, msg []byte) {
	select {
	case <-slot:
	default:
	}

	select {
	case slot <- msg:
	default:
	}
}

// sendCtrl queues a message that must arrive; a viewer that has let its queue fill is
// not reading, and is ended.
func (v *viewer) sendCtrl(msg []byte) {
	select {
	case v.ctrl <- msg:
	default:
		v.end()
	}
}

// hub is one browser's live view: its pages, the screencast on the one being watched,
// and its viewers.
//
// LOCK ORDER: input, then the CDP writer's turn, then a viewer's act, then mu. handoff comes before an
// act and mu, and is never held with input. input is held across a whole dispatch, its reply
// among it, so one event's bookkeeping is done before the next is sent, whoever's it is. A change of who
// holds the input does not wait for it: it ends the last holder's act, after which nothing more of
// theirs is written.
type hub struct {
	cdp cdpCaller
	// questions are what viewers' edges were asked, under a lock of their own.
	questions questions
	log       *slog.Logger
	kick      chan struct{}
	// left asks for the presses and touches left on a page to be ended.
	left chan struct{}
	// look asks for the focus to be read now, and settle is the one timer that does once the
	// holder's last touch has settled.
	look   chan struct{}
	settle *time.Timer

	// input is a lock of one slot, a channel so that a wait on it is one a test's bubble
	// can see.
	input chan struct{}
	// handoff is held over a change of who holds the input to another viewer.
	handoff sync.Mutex
	// acks are the screencast's frame acknowledgements under way, added only by the
	// events loop that hands the hub its frames and waited for by that loop when it ends:
	// a WaitGroup added to while it is waited on panics.
	acks sync.WaitGroup

	mu       sync.Mutex
	closed   bool
	pages    []livePage
	docs     uint64
	joined   uint64
	selected string
	casting  string
	// casts counts the times casting was set, so what was read in one cast is not taken in a later one,
	// though the page and its number be the same.
	casts uint64
	// lastCast is the page brought forward last, whether or not it is cast.
	lastCast string
	last     []byte
	world    int64
	// retry is the backoff of the screencast that did not start on retrySession, not to
	// be tried again before nextTry; retryTimer is the one timer that pokes then.
	retry        time.Duration
	retrySession string
	nextTry      time.Time
	retryTimer   *time.Timer
	// order is the next page's place, for pages added without one of their own.
	order   uint64
	viewers map[*viewer]struct{}
	inputs  int
	holder  *viewer
	focus   Focus
	presses presses
	// dialogs numbers the dialogs pages opened, and toldDialog is what viewers were last told of
	// the watched page's.
	dialogs    uint64
	toldDialog []byte
	// asking is the question told last, or nil.
	asking *question
	// early are the dialogs of pages not yet added, by session, and gestures the presses and touches
	// pages were sent the beginning of, held by input.
	early    map[string]*liveDialog
	gestures []gesture
	// signIns are the pages' HTTP sign-ins, by target (#2452).
	signIns map[string]*signIns
	// keeps numbers what is kept of what a person typed into one.
	keeps uint64
	// accounts are what Chrome asks about an account, by the page's session (#2452), and frames the
	// sessions of the frames of another site, each with its page's.
	accounts map[string]*accountAsk
	frames   map[string]string
	// detached are the sessions read as gone and not yet forgotten: whatever is still being made for one
	// is for nobody.
	detached map[string]struct{}
	// dispatching is the session an input event is being dispatched to, and asked ends the wait for
	// its reply (#2452).
	dispatching string
	asked       context.CancelCauseFunc
}

func newHub(cdp cdpCaller, log *slog.Logger) *hub {
	return &hub{cdp: cdp, log: log, early: map[string]*liveDialog{}, signIns: map[string]*signIns{},
		accounts: map[string]*accountAsk{}, frames: map[string]string{}, detached: map[string]struct{}{},
		kick: make(chan struct{}, 1), left: make(chan struct{}, 1), look: make(chan struct{}, 1), input: make(chan struct{}, 1), viewers: map[*viewer]struct{}{}}
}

func (h *hub) lockInput()   { h.input <- struct{}{} }
func (h *hub) unlockInput() { <-h.input }

func (h *hub) poke() {
	select {
	case h.kick <- struct{}{}:
	default:
	}

	h.pokeLeft()
}

func (h *hub) pokeLeft() {
	select {
	case h.left <- struct{}{}:
	default:
	}
}

// currentLocked is the page being watched: the one the input holder chose while it
// lasts, and otherwise the newest.
func (h *hub) currentLocked() (livePage, bool) {
	if h.selected != "" {
		if i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.target == h.selected }); i >= 0 {
			return h.pages[i], true
		}
	}

	if len(h.pages) == 0 {
		return livePage{}, false
	}

	return h.pages[len(h.pages)-1], true
}

// castingLocked is the page being cast.
func (h *hub) castingLocked() (livePage, bool) {
	if h.casting == "" {
		return livePage{}, false
	}

	if i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.session == h.casting }); i >= 0 {
		return h.pages[i], true
	}

	return livePage{}, false
}

// castLocked makes session the one cast, with nothing yet of it: no world, no focus,
// no frame, and so no input until one is shown.
func (h *hub) castLocked(session string) {
	h.casts++
	h.casting = session
	h.forgetDocumentLocked()

	// A CAST STARTED IS NO COMMIT: its first frame is taken as it is read (#2155), unless an earlier cast
	// may be running still and its page committed since, whose first frame may be the one before's.
	if i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.session == session }); i >= 0 {
		// A HELD FRAME IS NOT ITS FIRST: one shown already, or still waiting to be, may be of the document
		// before, and nothing may take it for this cast's.
		if h.pages[i].hold == holdSecond {
			h.docs++
			h.pages[i].doc = h.docs
			h.pokeLeft()
		}

		h.pages[i].shown = false

		if h.pages[i].hold != holdFirst || !h.pages[i].running {
			h.pages[i].hold = holdNone
		}
	}

	h.tellPagesLocked()
}

// forgetDocumentLocked drops everything of the cast page's document: its world, its
// focus, the frame kept and every frame still waiting for a viewer.
func (h *hub) forgetDocumentLocked() {
	h.world = 0
	h.last = nil

	for v := range h.viewers {
		select {
		case <-v.frame:
		default:
		}
	}

	count := h.settledLocked()
	h.focus, h.presses = Focus{Touches: count.ended, Dropped: count.dropped}, presses{}
	h.focus.Typed = h.readKeysLocked()
	h.tellFocusLocked()
}

// settledLocked is how many of the input holder's touches had settled when the focus was last read.
func (h *hub) settledLocked() touchCount {
	if h.holder == nil {
		return touchCount{}
	}

	return h.holder.settled
}

// touched counts one of v's touches as ended, reached saying whether the page had its end, and has the
// focus read once what it focused has settled (#1347).
func (h *hub) touched(v *viewer, reached bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	v.touches.ended++
	if !reached {
		v.touches.dropped = v.touches.ended
	}

	v.touchedAt = time.Now()

	if v != h.holder {
		return
	}

	// ONE TIMER, however many ends come: the newest is the one waited for.
	if h.settle != nil {
		h.settle.Reset(touchSettle)

		return
	}

	h.settle = time.AfterFunc(touchSettle, func() {
		select {
		case h.look <- struct{}{}:
		default:
		}
	})
}

// run keeps the one screencast on the page being watched while anyone watches, and
// reads its focused field and ends what is left on a page on loops of their own, until
// ctx ends. It is the only caller of start and stop, so they never interleave.
func (h *hub) run(ctx context.Context) {
	var beside sync.WaitGroup
	defer beside.Wait()

	beside.Go(func() { h.watchFocus(ctx) })
	beside.Go(func() { h.watchLeft(ctx) })

	defer func() {
		h.mu.Lock()
		if h.retryTimer != nil {
			h.retryTimer.Stop()
		}
		h.mu.Unlock()
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-h.kick:
		}

		h.mu.Lock()

		want := ""
		if len(h.viewers) > 0 && !h.closed {
			if p, ok := h.currentLocked(); ok {
				want = p.session
			}
		}

		have := h.casting

		// A PAGE WHOSE SCREENCAST DID NOT START IS NOT TRIED AGAIN BEFORE ITS TIME, however
		// often the loop is woken; another page wanted starts the backoff over.
		if want != h.retrySession {
			h.retry, h.retrySession = 0, ""
		} else if want != "" && time.Now().Before(h.nextTry) {
			want = have
		}

		// CAST BEFORE IT IS STARTED: Chrome's first frame can arrive before the start's
		// answer, and a static page sends no second.
		if want != have {
			h.castLocked(want)
		}
		h.mu.Unlock()

		if want == have {
			continue
		}

		if have != "" && callBoundedErr(ctx, h.cdp, have, "Page.stopScreencast", nil, castCallBound) == nil {
			h.runs(have, false)
		}

		if want == "" {
			continue
		}

		err := h.cast(ctx, want)
		if errors.Is(err, errCDPNotSent) {
			h.notCast()

			continue
		}

		h.mu.Lock()

		if err == nil {
			h.retry, h.retrySession = 0, ""
		} else if h.casting == want {
			// TRIED AGAIN, later each time, while the page is still watched: a page that
			// does not change gives no other reason to.
			h.log.Info("could not start the screencast of the watched page")
			h.castLocked("")

			h.retry = min(max(2*h.retry, castRetry), castRetryMax)
			h.retrySession, h.nextTry = want, time.Now().Add(h.retry)

			if h.retryTimer == nil {
				h.retryTimer = time.AfterFunc(h.retry, h.poke)
			} else {
				h.retryTimer.Reset(h.retry)
			}
		}
		h.mu.Unlock()
	}
}

// cast brings the page session forward and begins its screencast. EACH IS WRITTEN ONLY WHILE IT IS THE
// PAGE WANTED: one chosen since is not kept waiting behind a page brought in front of it, nor is a page
// shown that its viewer has left. It answers errCDPNotSent for one wanted no more.
func (h *hub) cast(ctx context.Context, session string) error {
	wantedLocked := func() bool {
		p, ok := h.currentLocked()

		return ok && len(h.viewers) > 0 && p.session == session
	}
	wanted := func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()

		return wantedLocked()
	}

	// LEFT ONLY ONCE THAT IS WRITTEN, and in the same turn, so no input is written between the two.
	fronted := false
	front := &commit{still: wanted, done: func(whole bool) {
		if fronted = whole; whole {
			h.leftFor(session)
		}
	}}

	// IN FRONT, since a tab behind another draws nothing to cast: one not told to come is not cast. What
	// Chrome says of it changes nothing.
	if err := callIfBounded(ctx, h.cdp, front, session, "Page.bringToFront", nil); !fronted {
		return err
	}

	// IT MAY RUN FROM ITS WRITING ON, whatever is heard of it, unless none of it was written or Chrome
	// refused it.
	before := false
	start := &commit{still: func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()

		if !wantedLocked() {
			return false
		}

		before = h.runsLocked(session, true)

		return true
	}, done: func(whole bool) {
		if !whole {
			h.runs(session, before)
		}
	}}

	err := callIfBounded(ctx, h.cdp, start, session, "Page.startScreencast", map[string]any{"format": "jpeg",
		"quality": castQuality, "maxWidth": castMaxSide, "maxHeight": castMaxSide, "everyNthFrame": 1})
	if errors.Is(err, errCDPRefused) {
		h.runs(session, before)
	}

	return err
}

// runs is runsLocked, taking the lock.
func (h *hub) runs(session string, running bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.runsLocked(session, running)
}

// runsLocked notes whether Chrome may be casting session's page, and answers what was noted before.
func (h *hub) runsLocked(session string, running bool) bool {
	before := false
	if i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.session == session }); i >= 0 {
		before, h.pages[i].running = h.pages[i].running, running
	}

	return before
}

// leftFor is the page cast last left for session, if that is another: what it was shown as is over. NOT
// BEFORE session IS BROUGHT FORWARD, since a choice taken back leaves nothing.
func (h *hub) leftFor(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if session == h.lastCast {
		return
	}

	if i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.session == h.lastCast }); i >= 0 {
		h.docs++
		h.pages[i].doc = h.docs
	}

	h.lastCast = session
	h.pokeLeft()
}

// notCast is the page being cast given up before its cast began. NONE IS CAST THEN, so whichever is
// wanted now is begun, the same one among them: whatever changed has woken the loop.
func (h *hub) notCast() {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.castLocked("")
}

// watchFocus reads the watched page's focused field every focusEvery until ctx ends,
// apart from the screencast's loop, so a slow page never delays a change of page.
func (h *hub) watchFocus(ctx context.Context) {
	look := time.NewTicker(focusEvery)
	defer look.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-look.C:
			h.pollFocus(ctx)
		case <-h.look:
			h.pollFocus(ctx)
		}
	}
}

// callBounded sends a command whose refusal changes nothing: a stop, a bring to front
// or an acknowledgement of a page already gone.
func callBounded(ctx context.Context, c cdpCaller, session, method string, params any) {
	_ = callBoundedErr(ctx, c, session, method, params, castCallBound) //nolint:errcheck // see above
}

func callBoundedErr(ctx context.Context, c cdpCaller, session, method string, params any, d time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()

	return c.Call(ctx, session, method, params, nil)
}

// callIfBounded is callBoundedErr for a command written only while w holds.
func callIfBounded(ctx context.Context, c cdpCaller, w *commit, session, method string, params any) error {
	ctx, cancel := context.WithTimeout(ctx, castCallBound)
	defer cancel()

	return c.CallIf(ctx, w, session, method, params, nil)
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}

	return b
}

// clip is s cut to at most maxPageText bytes, on a rune boundary.
func clip(s string) string { return clipTo(s, maxPageText) }

// clipTo is s cut to at most n bytes, on a rune boundary.
func clipTo(s string, n int) string {
	if len(s) <= n {
		return s
	}

	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}

	// A COPY, so the page's whole string is not kept alive by its first bytes.
	return strings.Clone(s[:n])
}

func (h *hub) pagesJSONLocked() []byte {
	type entry struct {
		ID      string `json:"id"`
		URL     string `json:"url"`
		Title   string `json:"title"`
		Watched bool   `json:"watched"`
	}

	out := struct {
		Pages []entry `json:"pages"`
	}{Pages: []entry{}}

	// THE NEWEST maxPages ARE LISTED, and every page is kept: one left off the list
	// comes onto it when another goes.
	for i := max(0, len(h.pages)-maxPages); i < len(h.pages); i++ {
		p := &h.pages[i]
		out.Pages = append(out.Pages, entry{ID: p.target, URL: clip(p.url),
			Title: clip(p.title), Watched: h.casting != "" && p.session == h.casting})
	}

	return mustJSON(out)
}

func (h *hub) tellPagesLocked() {
	h.tellDialogLocked()

	msg := frameBytes(kindPages, h.pagesJSONLocked())

	for v := range h.viewers {
		latest(v.pages, msg)
	}
}

func (h *hub) tellFocusLocked() {
	for v := range h.viewers {
		latest(v.focus, h.focusFrameLocked(v))
	}
}

// focusFrameLocked is the focus as v is told it. THE COUNT IS THE HOLDER'S ALONE: a viewer that lost
// input may read this before it is told so.
func (h *hub) focusFrameLocked(v *viewer) []byte {
	f := h.focus
	if v != h.holder {
		f.Touches, f.Dropped, f.Typed = 0, 0, Typed{}
	}

	return frameBytes(kindFocus, mustJSON(f))
}

// addPage is a page attached and prepared, after every page added before it.
func (h *hub) addPage(session, target, address, title string) {
	h.mu.Lock()
	order := h.order + 1
	h.mu.Unlock()

	h.addPageAt(order, session, target, address, title)
}

// addPageAt is a page attached and prepared, in its place among the pages by order,
// which is when it attached: a page prepared sooner than one that attached before it is
// still the newer.
func (h *hub) addPageAt(order uint64, session, target, address, title string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.closed || slices.ContainsFunc(h.pages, func(p livePage) bool { return p.session == session }) {
		return
	}

	h.order = max(h.order, order)
	h.docs++

	at, _ := slices.BinarySearchFunc(h.pages, order, func(p livePage, o uint64) int { return cmp.Compare(p.order, o) })
	h.pages = slices.Insert(h.pages, at, livePage{session: session, target: target, doc: h.docs, made: h.docs, order: order,
		url: clip(address), title: clip(title), dialog: h.early[session]})
	delete(h.early, session)
	h.tellPagesLocked()
	h.poke()
}

// removePage is a page detached or destroyed, by its session or its target. The page
// being watched takes its screencast, its world and its focus with it.
func (h *hub) removePage(session, target string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	delete(h.early, session)
	delete(h.detached, session)
	h.forgetAccountsLocked(session)

	before := len(h.pages)
	h.pages = slices.DeleteFunc(h.pages, func(p livePage) bool {
		gone := (session != "" && p.session == session) || (target != "" && p.target == target)
		if gone {
			h.forgetAccountsLocked(p.session)
			h.pageWentLocked(p.session)
		}

		return gone
	})

	// A FRAME GONE IS NO PAGE'S END: what it asked goes, and the pages are as they were.
	if len(h.pages) == before {
		h.tellDialogLocked()

		return
	}

	if h.casting != "" && !slices.ContainsFunc(h.pages, func(p livePage) bool { return p.session == h.casting }) {
		// GONE WITH ITS PAGE, its waiting frames among it: nothing to stop.
		h.casting = ""
		h.forgetDocumentLocked()
	}

	h.tellPagesLocked()
	h.poke()
}

// pageWentLocked ends the wait for the answer to what was written to session's page, which went: it is
// over, and the page behind takes input at once (#2747).
func (h *hub) pageWentLocked(session string) {
	if h.asked != nil && h.dispatching == session {
		h.asked(errPageGone)
	}
}

// updatePage is a page's new address or title, as it is shown; what its document is,
// navigated says.
func (h *hub) updatePage(target, address, title string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	address, title = clip(address), clip(title)

	i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.target == target })
	if i < 0 || (h.pages[i].url == address && h.pages[i].title == title) {
		return
	}

	h.pages[i].url, h.pages[i].title = address, title
	h.tellPagesLocked()
}

// frameStamp is what a screencast's frame is stamped with as it is read: the document its page was
// then, and the cast it was read in, so one read in an earlier cast is not taken for a later one's.
type frameStamp struct{ doc, cast uint64 }

// noDoc is a frame read for a page the hub did not then have, or did not cast, which matches none.
const noDoc uint64 = math.MaxUint64

// navigated is a commit of session's page's main frame, frame, to document loader: a new
// document, whatever its address. What was sent for the last one is dropped, no input is taken
// until a frame of the new one is shown, and nothing of the last is shown or kept. The first frame
// after it of a page Chrome may be casting is held (frameHold), until the new document's first paint; restored, from
// the back-forward cache, it has painted already and says no first paint again.
func (h *hub) navigated(session, frame, loader string, restored bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.session == session })
	if i < 0 {
		return
	}

	h.docs++
	h.pages[i].doc, h.pages[i].made = h.docs, h.docs
	h.pages[i].shown = false
	h.pages[i].hold = holdNone
	h.pages[i].mainFrame, h.pages[i].loader, h.pages[i].painted = frame, loader, restored

	if session == h.casting || h.pages[i].running {
		h.pages[i].hold = holdFirst
	}

	if session == h.casting {
		h.forgetDocumentLocked()
	}
}

// frameDocOf is the document a screencast frame of session's page is stamped with as it is read
// (#2155): its page's, but for the second frame read after a commit of the cast page, which is
// stamped a document of its own, so input aimed at the first, held one never lands. One read while
// its page is not the cast one, or not yet brought in front of the one cast before, is of a showing
// that is over, and is stamped as nothing's.
func (h *hub) frameDocOf(session string) frameStamp {
	h.mu.Lock()
	defer h.mu.Unlock()

	i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.session == session })
	if i < 0 {
		return frameStamp{doc: noDoc}
	}

	if session != h.casting || session != h.lastCast {
		// THE FIRST AFTER ITS COMMIT ALL THE SAME: the next is not held for it.
		if h.pages[i].hold == holdFirst {
			h.pages[i].hold = holdNone
		}

		return frameStamp{doc: noDoc}
	}

	switch h.pages[i].hold {
	case holdFirst:
		h.pages[i].hold = holdSecond
	case holdSecond:
		h.docs++
		h.pages[i].doc = h.docs
		h.pages[i].hold, h.pages[i].shown = holdNone, false

		// WHAT WAS SENT ON THE HELD ONE, released at its cap, is over: its viewer forgets it with the frame.
		// Nor is it kept for whoever joins before this one is shown.
		h.presses.sent, h.last = nil, nil
		h.pokeLeft()
	case holdNone:
	}

	return frameStamp{doc: h.pages[i].doc, cast: h.casts}
}

// painted is the first paint of document loader in frame of session's page: once it is the
// document its last commit named in its main frame, a frame held now takes input firstPaintMargin
// later, unless another frame replaces it first. A late paint of a document a later commit replaced
// releases nothing.
func (h *hub) painted(session, frame, loader string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.session == session })
	if i < 0 || frame == "" || h.pages[i].mainFrame != frame || h.pages[i].loader != loader ||
		h.pages[i].painted {
		return
	}

	h.pages[i].painted = true

	if h.pages[i].hold == holdSecond {
		doc := h.pages[i].doc
		time.AfterFunc(firstPaintMargin, func() { h.releaseHeld(session, doc, false) })
	}
}

// releaseHeld has a held frame of session's document doc take input, if it is still held: no
// second frame came by its document's first paint and its margin, so it is the new document's, or
// capped, by firstFrameCap. ONE RELEASED BEFORE THAT MARGIN MAY STILL SHOW THE DOCUMENT BEFORE, so the
// next frame has a document of its own all the same.
func (h *hub) releaseHeld(session string, doc uint64, capped bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.session == session })
	if h.closed || i < 0 || session != h.casting || h.pages[i].doc != doc || h.pages[i].hold != holdSecond {
		return
	}

	// ITS PAINT READ, its margin releases it.
	if capped && h.pages[i].painted {
		return
	}

	h.pages[i].shown = true

	if !capped {
		h.pages[i].hold = holdNone
	}
}

// screencastFrame is the event's parameters the hub reads.
type screencastFrame struct {
	Data     string `json:"data"`
	Session  int64  `json:"sessionId"`
	Metadata struct {
		OffsetTop       float64 `json:"offsetTop"`
		PageScaleFactor float64 `json:"pageScaleFactor"`
		DeviceWidth     float64 `json:"deviceWidth"`
		DeviceHeight    float64 `json:"deviceHeight"`
		ScrollOffsetX   float64 `json:"scrollOffsetX"`
		ScrollOffsetY   float64 `json:"scrollOffsetY"`
		Timestamp       float64 `json:"timestamp"`
	} `json:"metadata"`
}

// frameMeta is what a viewer is told of a frame: the page and the document it shows,
// which an input event names back, and how it maps onto the page.
type frameMeta struct {
	Page string `json:"page"`
	Doc  uint64 `json:"doc"`
	// Made is the number the document had as it was made: Doc may be another for each showing of it.
	Made      uint64  `json:"made"`
	OffsetTop float64 `json:"offset_top"`
	PageScale float64 `json:"page_scale"`
	Width     float64 `json:"width"`
	Height    float64 `json:"height"`
	ScrollX   float64 `json:"scroll_x"`
	ScrollY   float64 `json:"scroll_y"`
	Timestamp float64 `json:"timestamp"`
	// Counted says that a viewer is to say how many pictures it has.
	Counted bool `json:"counted"`
}

// onFrame acknowledges a screencast frame and, from the page being watched, gives it to
// every viewer.
//
// read is what the frame was stamped with as it was read: a frame of a document the page
// has since left, or of an earlier cast, or one nothing stamped, is acknowledged and
// dropped, never labelled the new one's.
func (h *hub) onFrame(ctx context.Context, session string, params json.RawMessage, read frameStamp) {
	var f screencastFrame
	if json.Unmarshal(params, &f) != nil {
		return
	}

	// ACKED WHATEVER BECOMES OF IT: Chrome sends nothing more until it is. The ack is the
	// hub's own work, joined when its loop ends.
	h.acks.Go(func() {
		callBounded(ctx, h.cdp, session, "Page.screencastFrameAck", map[string]any{"sessionId": f.Session})
	})

	jpeg, err := base64.StdEncoding.DecodeString(f.Data)
	if err != nil {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.session == session })
	if i < 0 || session != h.casting || read != (frameStamp{h.pages[i].doc, h.casts}) {
		return
	}

	page := h.pages[i]

	meta := mustJSON(frameMeta{Page: page.target, Doc: page.doc, Made: page.made, OffsetTop: f.Metadata.OffsetTop,
		PageScale: f.Metadata.PageScaleFactor, Width: f.Metadata.DeviceWidth, Height: f.Metadata.DeviceHeight,
		ScrollX: f.Metadata.ScrollOffsetX, ScrollY: f.Metadata.ScrollOffsetY, Timestamp: f.Metadata.Timestamp, Counted: true})

	if 4+len(meta)+len(jpeg) > maxEngineFrame {
		return
	}

	payload := make([]byte, 4, 4+len(meta)+len(jpeg))
	binary.BigEndian.PutUint32(payload, uint32(len(meta)))
	payload = append(payload, meta...)
	payload = append(payload, jpeg...)
	frame := frameBytes(kindFrame, payload)

	// KEPT FOR WHOEVER JOINS NEXT: a page that does not change sends no other. And from
	// now its document takes input: someone could have seen it. BUT FOR A HELD FRAME (#2155),
	// which takes input only once its document has painted, or at its cap (#2191).
	h.last = frame

	if page.hold == holdSecond {
		// RELEASED BY ITS DOCUMENT'S FIRST PAINT (#2191): now, if it was read before this frame, or
		// when it is; and at the cap whatever.
		if page.painted {
			time.AfterFunc(firstPaintMargin, func() { h.releaseHeld(session, read.doc, false) })
		}

		time.AfterFunc(firstFrameCap, func() { h.releaseHeld(session, read.doc, true) })
	} else {
		h.pages[i].shown = true
	}

	for v := range h.viewers {
		latest(v.frame, frame)
	}
}

// notePress has note change what is known of the presses sent to document ev.
func (h *hub) notePress(ev inputTarget, note func(*presses)) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if p, ok := h.castingLocked(); ok && p.target == ev.page && p.doc == ev.doc {
		note(&h.presses)
	}
}

// pollFocus reads the watched page's focused field in the engine's own world, making
// the world first when the page has none (a navigation takes it), and tells viewers
// when it changed.
func (h *hub) pollFocus(ctx context.Context) {
	h.mu.Lock()
	session, world, cast := h.casting, h.world, h.casts
	// ONCE IT IS IN FRONT: a page brought forward may move its focus, and says nothing of it here.
	watched := len(h.viewers) > 0 && !h.closed && session == h.lastCast
	page, _ := h.castingLocked()
	h.mu.Unlock()

	if session == "" || !watched {
		return
	}

	if world == 0 {
		var err error

		making, cancel := context.WithTimeout(ctx, castCallBound)
		world, err = h.makeWorld(making, session)

		cancel()

		if err != nil {
			return
		}
	}

	asked := time.Now()

	// THE TOUCHES SETTLED BEFORE IT WAS ASKED: one that ends while the page is read is the next
	// reading's.
	h.mu.Lock()
	holder, settled, keys := h.holder, touchCount{}, keyCount{}
	if holder != nil {
		keys = holder.keys
		settled = holder.settled
		if asked.Sub(holder.touchedAt) >= touchSettle {
			settled = holder.touches
		}
	}
	h.mu.Unlock()

	reading, cancel := context.WithTimeout(ctx, castCallBound)
	value, err := h.readFocus(reading, session, world)

	cancel()

	h.mu.Lock()
	defer h.mu.Unlock()

	// THE SAME DOCUMENT IN THE SAME CAST, OR NOTHING: a page that committed another while this was
	// read, or was left and shown again, is not told what it had in focus before.
	if now, ok := h.castingLocked(); cast != h.casts || !ok || now.doc != page.doc {
		return
	}

	if err != nil {
		// THE WORLD WENT WITH A NAVIGATION: made again on the next look.
		h.world = 0

		return
	}

	h.world = world

	// THE FIELD NAMES ITS DOCUMENT: a new document's field is told even when it is of the
	// same kind as the last one's.
	f := parseFocus(value)
	if f.Tag != "" {
		f.Page, f.Doc, f.Made = page.target, page.doc, page.made
	}

	// A HOLDER REPLACED WHILE IT WAS READ leaves the next one's own count.
	if holder != nil && holder == h.holder {
		holder.settled, holder.read = settled, keys
	}

	count := h.settledLocked()
	f.Touches, f.Dropped = count.ended, count.dropped
	f.Typed = h.readKeysLocked()
	f.Unheard = h.presses.look(world, value, asked, time.Now())

	if f != h.focus {
		h.focus = f
		h.tellFocusLocked()
	}
}

// makeWorld makes the engine's own world on session's page, waited for as long as ctx lasts.
func (h *hub) makeWorld(ctx context.Context, session string) (int64, error) {
	var tree struct {
		FrameTree struct {
			Frame struct {
				ID string `json:"id"`
			} `json:"frame"`
		} `json:"frameTree"`
	}

	if err := h.cdp.Call(ctx, session, "Page.getFrameTree", nil, &tree); err != nil {
		return 0, err
	}

	var made struct {
		ExecutionContextID int64 `json:"executionContextId"`
	}

	if tree.FrameTree.Frame.ID == "" {
		return 0, errNoWorld
	}

	if err := h.cdp.Call(ctx, session, "Page.createIsolatedWorld",
		map[string]any{"frameId": tree.FrameTree.Frame.ID, "worldName": liveWorld}, &made); err != nil {
		return 0, err
	}

	if made.ExecutionContextID == 0 {
		return 0, errNoWorld
	}

	return made.ExecutionContextID, nil
}

// readFocus is one reading of what session's page has in focus, made in world, waited for as long as ctx lasts.
func (h *hub) readFocus(ctx context.Context, session string, world int64) (string, error) {
	var answer struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}

	err := h.cdp.Call(ctx, session, "Runtime.evaluate",
		map[string]any{"expression": focusExpression, "contextId": world, "returnByValue": true}, &answer)

	return answer.Result.Value, err
}

// join adds a viewer in room of its own port's, answering it or why it was turned away
// (kindEnded, kindRefused). On InputPort it takes input from whoever held it: the
// newest joiner holds input, so where the port is full the oldest input viewer that
// does not hold it is ended to make room. A view never waits on input.
func (h *hub) join(input bool) (*viewer, byte) {
	if input {
		h.handoff.Lock()
		defer h.handoff.Unlock()
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.closed {
		return nil, kindEnded
	}

	if !input && len(h.viewers)-h.inputs >= maxViewers {
		return nil, kindRefused
	}

	if input && h.inputs >= maxInputViewers {
		var oldest *viewer

		for v := range h.viewers {
			if v.input && v != h.holder && (oldest == nil || v.seq < oldest.seq) {
				oldest = v
			}
		}

		if oldest == nil {
			return nil, kindRefused
		}

		oldest.sendCtrl(frameBytes(kindEnded, nil))
		h.removeLocked(oldest)
	}

	// WHAT THE LAST HOLDER HAD BEGUN TO WRITE IS WRITTEN, OR NEVER WILL BE, before another holds the input.
	if last := h.holder; input && last != nil {
		last.act.stop()
		h.mu.Unlock()
		last.act.settle()
		h.mu.Lock()

		if h.closed {
			return nil, kindEnded
		}
	}

	h.joined++

	v := newViewer(input)
	v.seq = h.joined
	h.viewers[v] = struct{}{}

	if input {
		h.inputs++

		if h.holder != nil {
			h.holder.sendCtrl(frameBytes(kindInput, []byte(`{"held":false}`)))
			h.forgetSignInsLocked(h.holder)
		}

		h.holder = v
		h.focus.Touches, h.focus.Dropped, h.focus.Typed = 0, 0, Typed{}
	}

	v.sendCtrl(frameBytes(kindInput, mustJSON(map[string]bool{"held": input})))
	latest(v.pages, frameBytes(kindPages, h.pagesJSONLocked()))
	latest(v.focus, h.focusFrameLocked(v))
	latest(v.dialog, frameBytes(kindDialog, h.dialogJSONLocked()))

	if h.last != nil {
		latest(v.frame, h.last)
	}

	h.poke()

	return v, 0
}

// removeLocked takes v out of the hub and ends it.
func (h *hub) removeLocked(v *viewer) {
	if _, ok := h.viewers[v]; ok {
		delete(h.viewers, v)

		if v.input {
			h.inputs--
		}
	}

	if h.holder == v {
		h.holder = nil
	}

	h.forgetSignInsLocked(v)
	v.end()
}

// leave removes a viewer, once what it had begun to write is written.
func (h *hub) leave(v *viewer) {
	v.end()
	v.act.settle()

	h.mu.Lock()
	defer h.mu.Unlock()

	h.removeLocked(v)
	h.poke()
}

// close ends every viewer: the browser is gone.
func (h *hub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.closed {
		return
	}

	h.closed = true

	for v := range h.viewers {
		v.sendCtrl(frameBytes(kindEnded, nil))
		v.end()
	}

	h.poke()
}

// choose watches the page target, if there is one and v holds input.
func (h *hub) choose(v *viewer, target string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if !v.input || !h.holdsLocked(v) {
		return
	}

	if slices.ContainsFunc(h.pages, func(p livePage) bool { return p.target == target }) {
		h.selected = target
		h.tellDialogLocked()
		h.poke()
	}
}

// dispatchTyped sends one input event from v to the page and document it names, if v holds
// input and that document is the one being watched, as the event is written. k is what it says of itself.
func (h *hub) dispatchTyped(ctx context.Context, v *viewer, ev inputTarget, method string, params any, k typedKey) {
	// COUNTED HOWEVER IT GOES, as its viewer counts each it sends: one dropped is over too, and is
	// said to be.
	reached, hides := false, false

	if p, ok := params.(map[string]any); ok && p["type"] == "touchEnd" {
		defer func() { h.touched(v, reached) }()
	}

	defer func() { h.typed(v, k, reached, hides) }()

	h.lockInput()
	defer h.unlockInput()

	h.mu.Lock()
	now, _ := h.castingLocked()
	session := now.session
	h.mu.Unlock()

	// ONE CHECK UNDER ONE LOCK, of the session the event goes to as well as its page and
	// document: two would let a change of cast come between them.
	still := func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()

		p, ok := h.castingLocked()
		_, gone := h.detached[session]

		return ok && !gone && p.session == session && p.shown && p.dialog == nil && v.input && h.holdsLocked(v) &&
			ev.page == p.target && ev.doc == p.doc
	}

	if !h.mayType(v, k) {
		return
	}

	if !still() {
		// THE HOLDER'S OWN ALONE: one replaced ends nothing of the next one's.
		h.mu.Lock()
		holds := h.holder == v
		h.mu.Unlock()

		if holds {
			h.followGesture(v, now, ev, method, params, false, nil)
		}

		return
	}

	p, _ := params.(map[string]any) //nolint:errcheck // text is no gesture's, and is none here

	if !h.settleGestures(v, now.made, ev, method, p, func(g *gesture) bool { return h.sendNeutral(ctx, session, ev, g, still) }) {
		h.pokeLeft()
		h.followGesture(v, now, ev, method, params, false, nil)

		return
	}

	// AN END IS SENT ONLY FOR WHAT GOES ON, which is v's own: any other's has just been given its end.
	if ends(p) && !h.goesOn(ev, method, p) {
		return
	}

	if p != nil {
		params = h.masked(ev, method, p)
	}

	var told []string

	// THE FRAMES ARE READ AS A BEGINNING IS WRITTEN: one that came while it waited may be what it is
	// pressed in, and one the page adds as it hears it had nothing down.
	cctx, send, done := h.sending(ctx, &v.act, session, ev, inputCallBound, func() bool {
		if !still() {
			return false
		}

		if p != nil && begins(p) {
			told = h.toldOf(session, method)
		}

		return true
	})
	defer done()

	var (
		wrote bool
		err   error
	)

	switch text, ok := p["text"].(string); {
	case k.Hidden && ok && method == "Input.insertText":
		wrote, err = h.writeHidden(cctx, session, text, send)
	default:
		// A KEY IS LOOKED AT FIRST and written after, since it is Chrome's to press: it holds nothing they typed.
		switch {
		case k.Hidden && !k.up:
			if hides = h.hidesTyping(cctx, session); !hides {
				return
			}
		case k.enters && !k.up && k.N != 0:
			look, over := context.WithTimeout(cctx, lookBound)
			hides = h.hidesTyping(look, session)

			over()
		}

		wrote, err = send(session, method, params, nil)
	}

	reached = wrote && !errors.Is(err, errCDPRefused)
	h.followGesture(v, now, ev, method, params, reached, told)

	if cause := context.Cause(cctx); errors.Is(err, errCDPNotSent) || errors.Is(cause, errDialogOpened) ||
		errors.Is(cause, errPageGone) {
		return
	}

	if err != nil {
		// THE EVENT IS NOT NAMED: it is what someone typed.
		h.log.Info("an input event was not delivered")
	}
}

// sending begins the writing of input to document ev in session, within bound and while still: it
// answers the context its writes have, how each is sent, to that session or one of its frames', and
// what ends it. by is whose doing it is, nil for the engine's own. Under the input lock.
func (h *hub) sending(ctx context.Context, by *act, session string, ev inputTarget, bound time.Duration, still func() bool) (
	context.Context, func(string, string, any, any) (bool, error), func(),
) {
	// CHECKED AGAIN WHEN IT IS WRITTEN: a commit the engine read while the event waited
	// for the pipe has made it the last document's.
	cctx, cancel := context.WithTimeout(ctx, bound)

	// AN EVENT THAT OPENS A DIALOG IS ANSWERED BY CHROME ONLY ONCE THE DIALOG IS: its wait ends when
	// the dialog opens, so the input lock is free for the person's answer.
	cctx, asked := context.WithCancelCause(cctx)

	h.mu.Lock()
	h.dispatching, h.asked = session, asked
	h.mu.Unlock()

	done := func() {
		h.mu.Lock()
		h.dispatching, h.asked = "", nil
		h.mu.Unlock()

		asked(nil)
		cancel()
	}

	// send says whether the event was written, whatever became of its reply: still is asked as it is.
	send := func(to, method string, params, answer any) (bool, error) {
		var (
			wrote bool
			at    time.Time
		)

		p, ok := params.(map[string]any)
		pressing := ok && begins(p)

		err := h.cdp.CallIf(cctx, &commit{by: by, still: func() bool {
			// NOTED BEFORE IT IS WRITTEN, by the wall clock the page reads too: its reply may be long in
			// coming.
			ok := still()
			if at = time.Now().Round(0); ok && pressing {
				h.notePress(ev, func(p *presses) { p.send(at) })
			}

			return ok
		}, done: func(whole bool) {
			// A WRITE THAT FAILED wrote nothing Chrome will act on.
			if wrote = whole; !whole && pressing {
				h.notePress(ev, func(p *presses) { p.unsend(at) })
			}
		}}, to, method, params, answer)

		// NOR WILL THE PAGE HEAR A PRESS CHROME REFUSED, which is none it lost.
		if pressing && errors.Is(err, errCDPRefused) {
			h.notePress(ev, func(p *presses) { p.unsend(at) })
		}

		return wrote, err
	}

	return cctx, send, done
}

// serveLive answers viewers on l until ctx ends: on InputPort with input true, on
// ViewPort with it false. source is the running browser's hub, or nil. When ctx ends it
// closes l and every viewer's connection, and returns once each has ended.
func serveLive(ctx context.Context, l net.Listener, source func() *hub, input bool, log *slog.Logger) error {
	conns := newConnSet(ctx, l)
	defer conns.wait()

	places := &inputPlaces{}

	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}

			if errors.Is(err, net.ErrClosed) {
				return err
			}

			log.Warn("could not accept a viewer; trying again", "error", err)
			sleepCtx(ctx, time.Second)

			continue
		}

		// THE BROWSER IS THE ONE THERE WHEN THE CONNECTION WAS ACCEPTED, or none: a
		// connection never joins a browser started after it came.
		h := source()

		if !input {
			conns.serveUpTo(conn, maxViewers+pendingViewers, func() { serveViewer(ctx, conn, h, arrival{}, log) })

			continue
		}

		place := places.take()
		if place == nil {
			_ = conn.Close()

			continue
		}

		// ITS PLACE IS ITS OWN UNTIL IT IS OVER, a connection turned away as the port ends among them.
		conns.serve(conn, func() {
			defer place.leave()
			serveInput(ctx, conn, h, place, log)
		})
	}
}

// serveInput is one connection to the input port: a viewer's, or an answer's (confirm.go).
func serveInput(ctx context.Context, conn net.Conn, h *hub, place *inputPlace, log *slog.Logger) {
	if h == nil {
		turnAway(conn, kindEnded, log)

		return
	}

	come := admitted(conn, place)

	switch {
	case come == nil:
		_ = conn.Close()
	case come.answer:
		h.answered(come.conn)

		_ = conn.Close()
	default:
		serveViewer(ctx, come.conn, h, *come, log)
	}
}

// serveViewer is one viewer's connection, until either end goes: of input when come is an admitted one's.
func serveViewer(ctx context.Context, conn net.Conn, h *hub, come arrival, log *slog.Logger) {
	if h == nil {
		turnAway(conn, kindEnded, log)

		return
	}

	input := come.conn != nil

	v, why := h.join(input)
	if v == nil {
		turnAway(conn, why, log)

		return
	}
	defer h.leave(v)

	v.confirms = come.confirms
	written := make(chan struct{})

	// THE WRITER CLOSES THE CONNECTION, once what must arrive (the ended frame among it)
	// has gone, so nothing closes it under that last write.
	go func() {
		defer close(written)
		defer conn.Close()

		writeViewer(conn, v)
	}()

	readViewer(ctx, conn, h, v)
	v.end()
	<-written
}

// arrival is what came on a connection to the input port: a view's, once it was admitted, whose edge says
// whether it answers (confirms), or an answer to be read.
type arrival struct {
	conn             net.Conn
	confirms, answer bool
}

// admitted waits until an input connection's view was admitted, or it says that it is an answer, and tells
// which with the connection to go on with, or nil once it never will be either. THE EDGE OPENS A STREAM
// BEFORE IT READS ITS VIEW'S TOKEN FOR THE LAST TIME (#2500), and resets it if that refuses the view, so a
// connection that joined as it came would take the input from the person who has it for a view nobody gets.
// kindHold, which the node sends for it (nodeapi.BrowserInputHold; the plane for a node below that wire,
// #2506), says that the edge's word will come, which is then waited for until the connection ends, since the
// edge bounds its own admission; its kindJoin is that word. An edge from before them says neither: its
// viewer's first byte lets a connection in, and so does AdmitWait without one. ONE BYTE IS READ at a time, so
// a wait that ends never ends inside a frame.
//
// ONE IN AN ANSWER'S PLACE has confirmHolds for all of it, after which no question would take it, and is a
// view's in no case.
func admitted(conn net.Conn, place *inputPlace) *arrival {
	wait := AdmitWait
	if place.answer {
		wait = confirmHolds
	}

	if err := conn.SetReadDeadline(time.Now().Add(wait)); err != nil {
		return nil
	}

	first := make([]byte, 1)

	n, err := conn.Read(first)
	if n == 0 && (place.answer || !errors.Is(err, os.ErrDeadlineExceeded)) {
		return nil
	}

	if !place.answer {
		if err := conn.SetReadDeadline(time.Time{}); err != nil {
			return nil
		}
	}

	// THE WAIT FOR THE EDGE'S WORD HAS NO BOUND HERE for a view, the rest of kindHold's own frame included.
	if n == 1 && first[0] == kindHold {
		if _, err := io.ReadFull(conn, make([]byte, 4)); err != nil {
			return nil
		}

		if _, err := io.ReadFull(conn, first); err != nil {
			return nil
		}
	}

	begun := &begunConn{Conn: conn, r: io.MultiReader(bytes.NewReader(first[:n]), conn)}

	switch {
	case n == 1 && first[0] == kindConfirmed:
		// IT NEVER HOLDS A VIEW'S PLACE while it says the rest, nor its own for longer than a yes could count.
		if !place.answers() || conn.SetReadDeadline(time.Now().Add(confirmHolds)) != nil {
			return nil
		}

		return &arrival{conn: begun, answer: true}
	case place.answer:
		return nil
	case n == 1 && first[0] == kindJoin:
		confirms, err := joins(begun)
		if err != nil {
			return nil
		}

		return &arrival{conn: conn, confirms: confirms}
	}

	return &arrival{conn: begun}
}

// begunConn is a connection whose first byte was read already, which its reads begin with.
type begunConn struct {
	net.Conn
	r io.Reader
}

func (c *begunConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// turnAway tells a viewer there is nothing to watch, or no room, and nothing more.
func turnAway(conn net.Conn, kind byte, log *slog.Logger) {
	if err := conn.SetWriteDeadline(time.Now().Add(viewerWriteBound)); err != nil {
		return
	}

	if err := writeLiveFrame(conn, kind, nil); err != nil {
		log.Info("a viewer was not told why it was turned away", "error", err)
	}
}

// writeViewer writes what v is sent until it ends or a write fails.
func writeViewer(conn net.Conn, v *viewer) {
	write := func(b []byte, bound time.Duration) bool {
		v.deadlineMu.Lock()

		deadline := time.Now().Add(bound)
		if !v.endBy.IsZero() && v.endBy.Before(deadline) {
			deadline = v.endBy
		}

		_ = conn.SetWriteDeadline(deadline) //nolint:errcheck // a failed write ends it
		v.deadlineMu.Unlock()

		_, err := conn.Write(b)

		return err == nil
	}

	// must writes what must arrive, and says whether anything follows it.
	must := func(b []byte) bool {
		if !write(b, viewerWriteBound) {
			v.end()

			return false
		}

		// THE END IS THE LAST THING SENT: nothing of the page follows it.
		return b[0] != kindEnded
	}

	// next is when a picture may go while a password is asked about, or zero while none is.
	var (
		next time.Time
		hold uint64
	)

	due := time.NewTimer(pictureHeld)
	defer due.Stop()

	look := time.NewTicker(silentLook)
	defer look.Stop()

	for {
		// IT GOES BEFORE ANY PICTURE, or a slow link would bring a question to the edge too late.
		select {
		case b := <-v.ctrl:
			if !must(b) {
				return
			}

			continue
		default:
		}

		// NO PICTURE WHILE A PASSWORD IS ASKED ABOUT, so those already on their way to a slow viewer pass and the
		// question after them reaches the edge in time. The newest one waits and goes next. NOR IS THE PERSON
		// LEFT WITH A STILL PICTURE: after pictureHeld one goes, and then one every pictureEvery.
		pictures := v.frame

		due.Stop()

		// ANOTHER PASSWORD HOLDS THEM ANEW, though the last was over while a write went on.
		if n := v.holds.Load(); n != hold {
			hold, next = n, time.Time{}
		}

		switch now := time.Now(); {
		case v.asking.Load() == 0:
			next = time.Time{}
		case next.IsZero():
			next = now.Add(pictureHeld)

			fallthrough
		case now.Before(next):
			pictures = nil

			due.Reset(next.Sub(now))
		}

		// NOR WHILE ITS VIEWER HAS YET TO CONFIRM those before it.
		if !v.confirmed.may() {
			pictures = nil
		}

		select {
		case <-v.asked:
		case <-due.C:
		case <-v.confirmed.room:
		case now := <-look.C:
			if len(v.frame) > 0 && v.confirmed.silent(now) {
				v.end()

				return
			}
		case <-v.done:
			// WHAT MUST ARRIVE AND WAS QUEUED BEFORE THE END, the ended frame among it,
			// still goes, within a short bound: an ended viewer's room is wanted back.
			for {
				select {
				case b := <-v.ctrl:
					if !write(b, endedWriteBound) {
						return
					}
				default:
					return
				}
			}
		case b := <-v.ctrl:
			if !must(b) {
				return
			}
		case b := <-v.pages:
			if !write(b, viewerWriteBound) {
				v.end()

				return
			}
		case b := <-v.focus:
			if !write(b, viewerWriteBound) {
				v.end()

				return
			}
		case b := <-v.dialog:
			if !write(b, viewerWriteBound) {
				v.end()

				return
			}
		case b := <-pictures:
			v.confirmed.sends(time.Now())

			if !write(b, viewerWriteBound) {
				v.end()

				return
			}

			if !next.IsZero() {
				next = time.Now().Add(pictureEvery)
			}
		}
	}
}

// readViewer reads v's frames until the connection ends or v does, acting on what v may
// send. An ended v's reader is woken by a deadline, never a close, so its writer can
// still send what must arrive.
func readViewer(ctx context.Context, conn net.Conn, h *hub, v *viewer) {
	go func() {
		<-v.done

		// ONE END FOR WHAT IS LEFT TO WRITE, the write under way among it, so an ended
		// viewer's room comes back within endedWriteBound.
		v.deadlineMu.Lock()
		v.endBy = time.Now().Add(endedWriteBound)
		_ = conn.SetWriteDeadline(v.endBy) //nolint:errcheck // a connection that takes none is closed by its writer
		v.deadlineMu.Unlock()

		_ = conn.SetReadDeadline(time.Now()) //nolint:errcheck // as above
	}()

	type sent struct {
		kind    byte
		payload []byte
	}

	// READ AHEAD OF WHAT IS CARRIED OUT: an input may wait for its page, and what the viewer has must not
	// wait behind it.
	ahead := make(chan sent, viewerAhead)

	go func() {
		defer close(ahead)

		for {
			kind, payload, err := readLiveFrame(conn, maxViewerFrame)
			if err != nil {
				// A CONNECTION THAT WAS CUT leaves nothing to carry out, and one that was closed what came
				// before its close.
				if !errors.Is(err, io.EOF) {
					v.end()
				}

				return
			}

			if kind == kindHas {
				var has struct {
					Pictures uint64 `json:"pictures"`
				}

				if decodeStrict(payload, &has) == nil {
					v.confirmed.has(has.Pictures, time.Now())
				}

				continue
			}

			// A VIEW THAT MAY NOT TYPE IS ONE ON ViewPort: what else it sends is read, so the
			// stream goes on, and dropped, a choice of page with the rest.
			if !v.input {
				continue
			}

			select {
			case ahead <- sent{kind, payload}:
				continue
			default:
			}

			// NOTHING IS READ UNTIL THERE IS ROOM, so what the viewer has is not known meanwhile.
			v.confirmed.deaf(true, time.Now())

			select {
			case ahead <- sent{kind, payload}:
				v.confirmed.deaf(false, time.Now())
			case <-v.done:
				return
			}
		}
	}()

	for in := range ahead {
		kind, payload := in.kind, in.payload

		if kind == kindSelect {
			var s struct {
				ID string `json:"id"`
			}

			if decodeStrict(payload, &s) == nil {
				h.choose(v, s.ID)
			}

			continue
		}

		if kind == kindAnswer {
			h.answerDialog(ctx, v, payload)

			continue
		}

		target, method, params, ok := inputEvent(kind, payload)
		if !ok {
			continue
		}

		h.dispatchTyped(ctx, v, target, method, params, typedOf(kind, payload))
	}
}

// connSet is a server's accepted connections: closed with its listener when its
// context ends, and waited for.
type connSet struct {
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
	wg     sync.WaitGroup
	stop   func() bool
	l      net.Listener
}

// newConnSet ties l and every connection it is given to ctx.
func newConnSet(ctx context.Context, l net.Listener) *connSet {
	s := &connSet{conns: map[net.Conn]struct{}{}, l: l}
	s.stop = context.AfterFunc(ctx, s.closeAll)

	return s
}

func (s *connSet) closeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.closed = true
	_ = s.l.Close()

	for c := range s.conns {
		_ = c.Close()
	}
}

// serve runs f for conn in a goroutine of its own, closing conn when f returns; a
// connection accepted after the end is closed at once.
func (s *connSet) serve(conn net.Conn, f func()) { s.serveUpTo(conn, math.MaxInt, f) }

// serveUpTo is serve while the set holds fewer than limit connections; one past it is
// closed at once, before anything is spent on it.
func (s *connSet) serveUpTo(conn net.Conn, limit int, f func()) {
	s.mu.Lock()
	if s.closed || len(s.conns) >= limit {
		s.mu.Unlock()

		_ = conn.Close()

		return
	}

	s.conns[conn] = struct{}{}
	s.mu.Unlock()

	s.wg.Go(func() {
		defer func() {
			s.mu.Lock()
			delete(s.conns, conn)
			s.mu.Unlock()

			_ = conn.Close()
		}()

		f()
	})
}

// wait closes the listener and every connection, whatever ended the server, and waits
// for every connection's work to end: a server that failed leaves no client waiting.
func (s *connSet) wait() {
	s.stop()
	s.closeAll()
	s.wg.Wait()
}

// finite says x is a number within the coordinate bound.
func finite(x float64) bool {
	return !math.IsNaN(x) && !math.IsInf(x, 0) && math.Abs(x) <= maxCoordinate
}

var (
	mouseTypes = map[string]string{"down": "mousePressed", "up": "mouseReleased", "move": "mouseMoved",
		"wheel": "mouseWheel"}
	mouseButtons = []string{"none", "left", "middle", "right", "back", "forward"}
	touchTypes   = map[string]string{"start": "touchStart", "move": "touchMove", "end": "touchEnd",
		"cancel": "touchCancel"}
	keyTypes = map[string]string{"down": "keyDown", "up": "keyUp", "raw": "rawKeyDown", "char": "char"}
)

type pointerEvent struct {
	Page      string  `json:"page"`
	Doc       uint64  `json:"doc"`
	Type      string  `json:"type"`
	X         float64 `json:"x"`
	Y         float64 `json:"y"`
	Button    string  `json:"button"`
	Buttons   int     `json:"buttons"`
	Clicks    int     `json:"clicks"`
	DeltaX    float64 `json:"dx"`
	DeltaY    float64 `json:"dy"`
	Modifiers int     `json:"modifiers"`
	numbered
}

type touchPoint struct {
	X  float64 `json:"x"`
	Y  float64 `json:"y"`
	ID int     `json:"id"`
}

type touchEvent struct {
	Page      string       `json:"page"`
	Doc       uint64       `json:"doc"`
	Type      string       `json:"type"`
	Points    []touchPoint `json:"points"`
	Modifiers int          `json:"modifiers"`
	numbered
}

type keyEvent struct {
	Page      string `json:"page"`
	Doc       uint64 `json:"doc"`
	Type      string `json:"type"`
	Key       string `json:"key"`
	Code      string `json:"code"`
	Text      string `json:"text"`
	KeyCode   int    `json:"key_code"`
	Location  int    `json:"location"`
	Modifiers int    `json:"modifiers"`
	numbered
}

type textEvent struct {
	Page string `json:"page"`
	Doc  uint64 `json:"doc"`
	Text string `json:"text"`
	numbered
}

// inputTarget is the page and document an input event names.
type inputTarget struct {
	page string
	doc  uint64
}

func (t inputTarget) named() bool { return t.page != "" && t.doc != 0 }

// inputEvent is a viewer's input frame as the page and document it names and the CDP
// command it becomes, held to bounds a person's pointer, finger or keyboard keeps to.
// Anything else, an event that names no page or document among it, is dropped.
func inputEvent(kind byte, payload []byte) (inputTarget, string, any, bool) {
	switch kind {
	case kindPointer:
		var e pointerEvent
		if decodeStrict(payload, &e) != nil {
			return inputTarget{}, "", nil, false
		}

		t, ok := mouseTypes[e.Type]
		if e.Button == "" {
			e.Button = "none"
		}

		if !ok || !(inputTarget{e.Page, e.Doc}).named() || !finite(e.X) || !finite(e.Y) || !finite(e.DeltaX) || !finite(e.DeltaY) ||
			e.X < 0 || e.Y < 0 || !slices.Contains(mouseButtons, e.Button) || e.Buttons < 0 || e.Buttons > 31 ||
			e.Clicks < 0 || e.Clicks > 3 || e.Modifiers < 0 || e.Modifiers > 15 {
			return inputTarget{}, "", nil, false
		}

		return inputTarget{e.Page, e.Doc}, "Input.dispatchMouseEvent", map[string]any{"type": t, "x": e.X, "y": e.Y,
			"button": e.Button, "buttons": e.Buttons, "clickCount": e.Clicks, "deltaX": e.DeltaX,
			"deltaY": e.DeltaY, "modifiers": e.Modifiers}, true
	case kindTouch:
		var e touchEvent
		if decodeStrict(payload, &e) != nil {
			return inputTarget{}, "", nil, false
		}

		t, ok := touchTypes[e.Type]
		ending := e.Type == "end" || e.Type == "cancel"

		if !ok || !(inputTarget{e.Page, e.Doc}).named() || len(e.Points) > maxTouchPoints || (ending && len(e.Points) != 0) ||
			(!ending && len(e.Points) == 0) || e.Modifiers < 0 || e.Modifiers > 15 {
			return inputTarget{}, "", nil, false
		}

		points := make([]map[string]any, 0, len(e.Points))

		for _, p := range e.Points {
			if !finite(p.X) || !finite(p.Y) || p.X < 0 || p.Y < 0 || p.ID < 0 || p.ID > 1<<20 {
				return inputTarget{}, "", nil, false
			}

			points = append(points, map[string]any{"x": p.X, "y": p.Y, "id": p.ID})
		}

		return inputTarget{e.Page, e.Doc}, "Input.dispatchTouchEvent", map[string]any{"type": t, "touchPoints": points,
			"modifiers": e.Modifiers}, true
	case kindKey:
		var e keyEvent
		if decodeStrict(payload, &e) != nil {
			return inputTarget{}, "", nil, false
		}

		t, ok := keyTypes[e.Type]
		if !ok || !(inputTarget{e.Page, e.Doc}).named() || len(e.Key) > maxKeyText || len(e.Code) > maxKeyText || len(e.Text) > maxKeyText ||
			!utf8.ValidString(e.Key+e.Code+e.Text) || e.KeyCode < 0 || e.KeyCode > 255 || e.Location < 0 ||
			e.Location > 3 || e.Modifiers < 0 || e.Modifiers > 15 {
			return inputTarget{}, "", nil, false
		}

		params := map[string]any{"type": t, "key": e.Key, "code": e.Code, "windowsVirtualKeyCode": e.KeyCode,
			"location": e.Location, "modifiers": e.Modifiers}
		if e.Text != "" {
			params["text"] = e.Text
		}

		return inputTarget{e.Page, e.Doc}, "Input.dispatchKeyEvent", params, true
	case kindText:
		var e textEvent
		if decodeStrict(payload, &e) != nil || !(inputTarget{e.Page, e.Doc}).named() || e.Text == "" || len(e.Text) > maxInsertText ||
			!utf8.ValidString(e.Text) {
			return inputTarget{}, "", nil, false
		}

		return inputTarget{e.Page, e.Doc}, "Input.insertText", map[string]any{"text": e.Text}, true
	}

	return inputTarget{}, "", nil, false
}
