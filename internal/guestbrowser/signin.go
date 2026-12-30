package guestbrowser

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// HTTP SIGN-IN (#2452): a document whose server asks for a user name and a password has Chrome open
// a window of its own, which is in no screencast and takes the page's clicks and keys. The engine
// takes the challenge instead, over a CDP session of its own on each page, shows it to every viewer
// as the page's dialog, and passes on what the one holding input answers.
//
// AN APPLICATION THAT ANSWERS SIGN-INS OVER CDP GOES ON DOING SO. Chrome tells a challenge to one
// client alone, the one whose session on the page is the oldest of those that take them (measured
// 2026-12-22, Chrome 159), so the engine's is kept the newest: while an application is connected,
// each page's is joined again every second.
//
// CHROME TELLS NOBODY OF A CHALLENGE TO A REQUEST whose session was left before the site answered, and the
// request waits for good (#2776, measured 2026-12-29, Chrome 159). The newer one is told of what begins after it
// joined, so the older is left once what only it was told of is over.
//
// NO NAVIGATION WAITS FOR A PERSON THAT DID NOT BEFORE. Chrome alone finishes a page's own
// navigation at once, with status 401, and leaves a frame's waiting (measured the same day). So a
// page's own challenge is cancelled at once, which shows the site's 401 page, and asked over it: the
// answer reloads the page, as Chrome's own window does, and is given to that reload's challenge. A
// frame's is held until it is answered.

const (
	// signInGiven is how long an answer waits for its reload's challenge, and is then forgotten.
	signInGiven = 30 * time.Second
	// signInReloads is how many times more a reload that was refused is asked for, signInReloadWait
	// apart.
	signInReloads    = 5
	signInReloadWait = 50 * time.Millisecond
	// signInTries is how many times a command that was not written in its time is sent.
	signInTries = 3
	// signInRejoin is how often the engine's sign-in sessions are made the newest again while an application is
	// connected.
	signInRejoin = time.Second
	// maxSignIns is how many of a page's sign-ins wait at once: one more is cancelled.
	maxSignIns = 16
	// kindSignIn is the kind of dialog a viewer is told a sign-in is.
	kindSignIn = "signin"
)

// signIns are a page's HTTP sign-ins, by its target.
type signIns struct {
	target string
	// page is the page's own session, and joined the engine's sign-in sessions on it: one, or two
	// while a newer one replaces it.
	page   string
	joined []string
	// joining is whether a join is under way, one at a time, or two would each leave the other's;
	// and replying how many answers are on their way to Chrome on each session, which is not left
	// before they are there: leaving it lets its request go on unanswered.
	joining bool
	// taking are the sessions of joined that are told of sign-ins.
	taking   []string
	replying map[string]int
	// under are the frames whose document's request each session was told of and that has not ended: neither
	// committed nor stopped, and its frame still there.
	under map[string]map[string]bool
	// moves is what each frame moves to, as its page's own session says it began.
	moves map[string]move
	asks  []*signIn
	given *credential
	// reloading is the reload of an answer's that is being written, or nil: also once another document
	// came meanwhile, whose challenges are none of it.
	reloading *reload
	// gone is whether the page's own session went: nobody is asked anything more for it.
	gone bool
	// tried is the request that was last given an answer: challenged again, the answer was refused.
	tried string
}

// holds says whether session holds a request whose sign-in a person is being asked, or one whose
// answer is on its way.
func (s *signIns) holds(session string) bool {
	return s.replying[session] > 0 || slices.ContainsFunc(s.asks, func(a *signIn) bool { return !a.main && a.session == session })
}

// move is one load of a frame's document: the loader its commit names, when it began, and the sessions that took the
// page's requests then, until one is told of its own.
type move struct {
	loader string
	begun  time.Time
	heard  []string
}

// alone says whether session was told of a request under way that no other that takes the page's was, or may yet be
// told of one. A LOAD IS SAID TO HAVE BEGUN MILLISECONDS BEFORE its request is told, and only to those that took it
// then (measured 2026-12-29, Chrome 159). AN APPLICATION THAT HOLDS THE REQUEST may keep it from them for good, and
// is asked first once they are left, so they stay for it signInRejoin at most.
func (s *signIns) alone(session string) bool {
	for _, m := range s.moves {
		if slices.Contains(m.heard, session) && time.Since(m.begun) < signInRejoin {
			return true
		}
	}

	for frame := range s.under[session] {
		if !slices.ContainsFunc(s.taking, func(o string) bool { return o != session && s.under[o][frame] }) {
			return true
		}
	}

	return false
}

// signIn is one challenge waiting for a person.
type signIn struct {
	question

	origin string
	realm  string
	frame  string
	again  bool
	// stopped is whether its last answer was not given for want of the edge's yes.
	stopped bool
	// main is a page's own, already cancelled, and shown once the 401 page it left has committed;
	// a frame's is held as request on session. address is the document it was asked for, and loader
	// the 401 page's.
	main  bool
	shown bool
	// giving is a page's own that a kept answer is on its way to, asked of nobody unless that is not given.
	giving  bool
	address string
	loader  string
	session string
	request string
}

// credential is what a person answered a page's own sign-in with, until its reload is challenged.
// It is given to the origin and the realm that person was shown, and to no other.
type credential struct {
	origin, realm  string
	user, password string
	// by is the viewer who typed it: it is forgotten once they hold the input no more.
	by *viewer
	// kept numbers the times one was kept, until is when it is given no more, and spent that it was given.
	kept  uint64
	until time.Time
	spent bool
}

// wipe drops what was typed into c, from whatever still points to it too.
func wipe(c *credential) { c.user, c.password, c.spent = "", "", true }

// reload is one reload a person's answer is typed for, and written is closed once its write has ended.
type reload struct{ written chan struct{} }

// String keeps a credential out of anything that renders one.
func (credential) String() string { return "[redacted]" }

// GoString is String, for %#v.
func (credential) GoString() string { return "[redacted]" }

// signInCall is the command that answers what a sign-in session was told.
type signInCall struct {
	session, method string
	params          map[string]any
	// of is the page whose session holds a request until this is delivered.
	of *signIns
	// by is the leave of the viewer whose answer it gives, or nil for the engine's own. still is asked as
	// this is written, when it is not nil. written is called as the whole of it was, its reply yet to
	// come, and otherwise answers what is sent instead when it was not.
	by        *act
	still     func() bool
	written   func()
	otherwise func() signInCall
	// typed is the viewer whose password it carries, whose edge is asked before it is written, or nil for one
	// that carries none; and stopped is called where that did not let it be.
	typed   *viewer
	stopped func()
}

// signInsOfLocked is the page session is of: its own session, or one of the engine's on it.
func (h *hub) signInsOfLocked(session string) *signIns {
	for _, s := range h.signIns {
		if s.page == session || slices.Contains(s.joined, session) {
			return s
		}
	}

	return nil
}

// ownSignIns makes page the session whose sign-ins are target's, known before any is taken, so nothing
// one of them is told is of no page; and kept if it is not joined, to be joined again. It answers what
// is left of the page attached before it, if any.
func (h *hub) ownSignIns(page, target string) (*signIns, string, []string) {
	s := &signIns{target: target, page: page, replying: map[string]int{},
		under: map[string]map[string]bool{}, moves: map[string]move{}, joining: true}

	h.mu.Lock()
	defer h.mu.Unlock()

	// GONE BEFORE IT WAS KNOWN HERE, it is gone all the same.
	_, s.gone = h.detached[page]

	var (
		old  string
		left []string
	)

	if was := h.signIns[target]; was != nil {
		was.forget()

		old, left = was.page, slices.Clone(was.joined)
	}

	h.signIns[target] = s
	h.tellDialogLocked()

	return s, old, left
}

// rejoinSignIns gives a page whose sign-ins are taken a newer session, and does nothing for one gone,
// or while the one it has holds a sign-in a person is being asked: leaving it would let go of the
// request. ONE KEPT BESIDE ITS NEWER is left first, once it may be, so there are never more than two.
func (h *hub) rejoinSignIns(ctx context.Context, target string) error {
	h.mu.Lock()

	s := h.signIns[target]
	if s == nil || s.joining || slices.ContainsFunc(s.joined, s.holds) {
		h.mu.Unlock()

		return nil
	}

	var kept []string

	if len(s.joined) > 1 && len(s.taking) > 0 {
		newest := s.taking[len(s.taking)-1]
		kept = slices.DeleteFunc(slices.Clone(s.joined), func(o string) bool { return o == newest })
	}

	s.joining = true
	h.mu.Unlock()

	if len(kept) > 0 {
		h.leaveSignIns(ctx, s.page, kept)
		h.mu.Lock()
		s.joining = false
		h.mu.Unlock()

		return nil
	}

	return h.takeSignIns(ctx, s)
}

// takeSignIns joins s's page, whose joining is set.
func (h *hub) takeSignIns(ctx context.Context, s *signIns) error {
	defer func() {
		h.mu.Lock()
		defer h.mu.Unlock()

		s.joining = false
	}()

	var at struct {
		SessionID string `json:"sessionId"`
	}

	if err := h.cdp.Call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": s.target, "flatten": true},
		&at); err != nil {
		return err
	}

	// NEVER WITHOUT A SESSION: the command that follows would be the browser's own.
	if at.SessionID == "" {
		return errors.New("guestbrowser: a page gave no sign-in session")
	}

	h.mu.Lock()
	s.joined = append(s.joined, at.SessionID)
	h.mu.Unlock()

	// NEVER ON A PAGE ATTACHED ANEW meanwhile, whose own are joined for it.
	owned := func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()

		return h.signIns[s.target] == s
	}

	// DOCUMENTS ALONE: every request taken is paused until it is let go on, and a page's others are
	// many.
	err := h.cdp.CallIf(ctx, while(owned), at.SessionID, "Fetch.enable", map[string]any{"handleAuthRequests": true,
		"patterns": []any{map[string]any{"urlPattern": "*", "resourceType": "Document"}}}, nil)

	h.mu.Lock()

	// ONE CHROME TOOK AWAY MEANWHILE takes nothing, whatever it answered.
	took := err == nil && slices.Contains(s.joined, at.SessionID)
	if took {
		s.taking = append(s.taking, at.SessionID)
	}

	older := slices.DeleteFunc(slices.Clone(s.joined), func(o string) bool { return o == at.SessionID })

	// THE OLDER ONE STAYS where the newer takes nothing, or it holds a sign-in begun since; and
	// whichever holds one is not left, both if both do. NONE STAYS on a page gone since.
	gone := h.signIns[s.target] != s
	stays := !took || slices.ContainsFunc(older, s.holds)
	leave := slices.DeleteFunc(slices.Clone(s.joined), func(o string) bool {
		return !gone && (s.holds(o) || stays == (o != at.SessionID))
	})
	h.mu.Unlock()

	h.leaveSignIns(ctx, s.page, leave)

	// A PAGE ATTACHED ANEW OR GONE is nothing of this one's failing.
	if errors.Is(err, errCDPNotSent) {
		return nil
	}

	return err
}

// leaveSignIns detaches sessions, the engine's own on the page whose session is page, each with its
// own bound whatever is left of ctx's, and again if it was not written.
func (h *hub) leaveSignIns(ctx context.Context, page string, sessions []string) {
	for _, o := range sessions {
		turn := false

		// ASKED AS IT IS WRITTEN: a sign-in begun while it waited keeps its session, so does A REQUEST IT ALONE
		// WAS TOLD OF, and THE LAST
		// that takes a page's sign-ins is never left, the one to take its place having gone.
		still := func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()

			turn = true

			s := h.signInsOfLocked(o)

			if s == nil || s.page != page {
				return true
			}

			another := func(p string) bool { return p != o }

			if s.holds(o) || s.alone(o) || slices.Contains(s.taking, o) && !slices.ContainsFunc(s.taking, another) {
				return false
			}

			// LEAVING, it takes no other's place, whether or not Chrome has said so yet; and a page left
			// with none is joined again.
			s.taking = slices.DeleteFunc(s.taking, func(p string) bool { return p == o })

			return true
		}

		var err error

		for range signInTries {
			turn = false
			lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), castCallBound)
			err = h.cdp.CallIf(lctx, while(still), "", "Target.detachFromTarget", map[string]any{"sessionId": o}, nil)

			cancel()

			// ONE WRITTEN is not written again: Chrome says when the session is gone.
			if turn && !errors.Is(err, errCDPClosed) {
				break
			}
		}

		if errors.Is(err, errCDPNotSent) || errors.Is(err, errCDPClosed) || errors.Is(err, context.DeadlineExceeded) {
			continue
		}

		// KNOWN UNTIL CHROME HAS LET GO OF IT: what it was told meanwhile is still its page's.
		h.signInSessionGone(o)
	}
}

// signInPages are the pages known here: every one, or those alone whose sign-ins no session takes, or one more
// than it needs.
func (h *hub) signInPages(every bool) []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	var pages []string

	for _, s := range h.signIns {
		if every || len(s.taking) == 0 || len(s.joined) > 1 {
			pages = append(pages, s.target)
		}
	}

	return pages
}

// deliver sends c, again if it was not written: a request nothing answers waits for ever. ONE WRITTEN
// IS NEVER SENT AGAIN, its reply late or not: its request may have been challenged anew.
func (h *hub) deliver(ctx context.Context, c signInCall) error {
	defer func() {
		if c.of == nil {
			return
		}

		h.mu.Lock()
		defer h.mu.Unlock()

		c.of.replying[c.session]--

		if c.of.replying[c.session] <= 0 {
			delete(c.of.replying, c.session)
		}
	}()

	var (
		written, late bool
		err           error
	)

	if c.typed == nil || !c.typed.confirms {
		written, _, err = h.write(ctx, c, time.Time{})
	} else {
		// UNTIL IT IS ALL OVER, and not only while a question is open, or a second one would follow new pictures.
		over := c.typed.holdPictures()
		defer over()

		// THE YES IS FOR NOW: a write whose turn came after it asks again, and has its time in all.
		for end := time.Now().Add(confirmWait); ; {
			var until time.Time
			if until, err = h.confirm(ctx, c.typed, end); err != nil {
				break
			}

			if written, late, err = h.write(ctx, c, until); written || !late || !time.Now().Before(end) {
				break
			}
		}
	}

	if !written && c.stopped != nil && (late || errors.Is(err, errNotConfirmed)) {
		c.stopped()
	}

	if !written && c.otherwise != nil {
		return h.deliver(ctx, c.otherwise())
	}

	return err
}

// write sends c, unless its turn comes at until or later, when that is not zero. It says whether it was
// written, and whether it was not for coming late.
func (h *hub) write(ctx context.Context, c signInCall, until time.Time) (bool, bool, error) {
	var (
		written, late bool
		err           error
	)

	still := func() bool {
		late = !until.IsZero() && !time.Now().Before(until)

		return !late && (c.still == nil || c.still())
	}

	for range signInTries {
		cctx, cancel := context.WithTimeout(ctx, inputCallBound)
		err = h.cdp.CallIf(cctx, &commit{by: c.by, still: still, done: func(whole bool) {
			if written = whole; whole && c.written != nil {
				c.written()
			}
		}}, c.session, c.method, c.params, nil)

		cancel()

		// NOTHING OF IT IS WRITTEN by a call whose turn never came, nor by a write that failed: one cut
		// short closes the connection, and what follows with it. One that no longer held never will be.
		if written || ctx.Err() != nil || errors.Is(err, errCDPNotSent) {
			break
		}
	}

	return written, late, err
}

// holdsLocked says whether v holds the input still, and may act.
func (h *hub) holdsLocked(v *viewer) bool { return h.holder == v && !h.closed && !v.act.over.Load() }

// asksLocked says whether ask still waits on the page s is of.
func (h *hub) asksLocked(s *signIns, ask *signIn) bool {
	return h.signIns[s.target] == s && slices.Contains(s.asks, ask)
}

// askedLocked takes ask from s: it was answered.
func (h *hub) askedLocked(s *signIns, ask *signIn) {
	h.dropAsksLocked(s, func(a *signIn) bool { return a == ask })
}

// forgetSignInsLocked forgets what v typed and no challenge has been given.
func (h *hub) forgetSignInsLocked(v *viewer) {
	for _, s := range h.signIns {
		if g := s.given; g != nil && g.by == v {
			s.forget()
		}
	}
}

// forget drops what s keeps of what a person typed, from whatever still points to it too.
func (s *signIns) forget() {
	s.reloading = nil

	if g := s.given; g != nil {
		wipe(g)
		s.given = nil
	}
}

// sessionDetached is Chrome's word that session is gone, as it is read. IT IS KEPT UNTIL THE SESSION IS
// FORGOTTEN, so what is only now being made for its page is known to be for one that went.
func (h *hub) sessionDetached(session string) {
	h.mu.Lock()
	h.detached[session] = struct{}{}
	h.pageWentLocked(session)
	h.mu.Unlock()

	h.signInSessionGone(session)
}

// signInSessionGone is a page's session gone, or one of the engine's sign-in sessions on it, and the
// sign-ins it held with it: Chrome let their requests go on.
func (h *hub) signInSessionGone(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	s := h.signInsOfLocked(session)
	if s == nil {
		return
	}

	// A PAGE'S OWN SESSION GONE ends what its person was asked and typed, from now: the engine's own ones
	// on it are left as the page is.
	if s.page == session {
		s.gone = true
		s.forget()
		h.dropAsksLocked(s, func(*signIn) bool { return true })

		return
	}

	s.joined = slices.DeleteFunc(s.joined, func(o string) bool { return o == session })
	s.taking = slices.DeleteFunc(s.taking, func(o string) bool { return o == session })
	delete(s.under, session)
	h.dropAsksLocked(s, func(a *signIn) bool { return (!a.main || a.giving) && a.session == session })
}

// signInsGone forgets the sign-ins of the page whose own session is page, never those of one attached
// anew in its place, and answers the sessions they were taken on, which are to be left.
func (h *hub) signInsGone(page string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	s := h.signInsOfLocked(page)
	if s == nil || s.page != page {
		return nil
	}

	s.forget()
	delete(h.signIns, s.target)
	h.tellDialogLocked()

	return slices.Clone(s.joined)
}

// documentAsked is a document one of the engine's sign-in sessions was told of before it is asked
// for, and the command that lets it go on. A FRAME ASKS FOR ONE DOCUMENT AT A TIME, so what it was
// waiting on is over.
func (h *hub) documentAsked(session string, params json.RawMessage) (signInCall, bool) {
	var p struct {
		RequestID string `json:"requestId"`
		FrameID   string `json:"frameId"`
	}

	if json.Unmarshal(params, &p) != nil || p.RequestID == "" {
		return signInCall{}, false
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if s := h.signInsOfLocked(session); s != nil {
		if s.under[session] == nil {
			s.under[session] = map[string]bool{}
		}

		s.under[session][p.FrameID] = true

		if m, moving := s.moves[p.FrameID]; moving {
			m.heard = nil
			s.moves[p.FrameID] = m
		}

		h.dropAsksLocked(s, func(a *signIn) bool { return a.frame == p.FrameID && a.request != p.RequestID })
	}

	return signInCall{session: session, method: "Fetch.continueRequest",
		params: map[string]any{"requestId": p.RequestID}}, true
}

// challenged is a challenge one of the engine's sign-in sessions was told of, and the command that
// answers it now, if one does.
func (h *hub) challenged(session string, params json.RawMessage) (signInCall, bool) {
	var p struct {
		RequestID string `json:"requestId"`
		FrameID   string `json:"frameId"`
		Request   struct {
			URL string `json:"url"`
		} `json:"request"`
		Challenge struct {
			Source string `json:"source"`
			Origin string `json:"origin"`
			Realm  string `json:"realm"`
		} `json:"authChallenge"`
	}

	if json.Unmarshal(params, &p) != nil || p.RequestID == "" {
		return signInCall{}, false
	}

	h.mu.Lock()

	// A RELOAD BEING WRITTEN IS DECIDED FIRST: this may be its challenge, read before its write was said
	// to have ended.
	if s := h.signInsOfLocked(session); s != nil && s.reloading != nil {
		written := s.reloading.written

		h.mu.Unlock()
		<-written
		h.mu.Lock()
	}
	defer h.mu.Unlock()

	s := h.signInsOfLocked(session)
	cancel := map[string]any{"response": "CancelAuth"}
	answer := func(with map[string]any) (signInCall, bool) { return s.reply(session, p.RequestID, with), true }

	// A PROXY'S IS NO SITE'S: a person is never asked for what the session's own way out wants.
	if s == nil || s.gone || p.Challenge.Source == "Proxy" {
		return answer(cancel)
	}

	main := p.FrameID == s.target || slices.ContainsFunc(h.pages, func(q livePage) bool {
		return q.target == s.target && q.mainFrame == p.FrameID
	})
	again := s.tried == p.RequestID

	ask := &signIn{origin: p.Challenge.Origin, realm: p.Challenge.Realm, frame: p.FrameID, again: again,
		main: main, shown: !main, session: session, request: p.RequestID, address: withoutFragment(p.Request.URL)}

	if g := s.given; main && g != nil {
		s.given = nil

		if !again && g.origin == ask.origin && g.realm == ask.realm && time.Now().Before(g.until) {
			return h.giveLocked(s, ask, g), true
		}
	}

	h.dropAsksLocked(s, func(a *signIn) bool { return a.frame == p.FrameID })

	if len(s.asks) >= maxSignIns {
		return answer(cancel)
	}

	h.dialogs++
	ask.id = h.dialogs
	s.asks = append(s.asks, ask)

	if main {
		return answer(cancel)
	}

	h.tellDialogLocked()

	return signInCall{}, false
}

// giveLocked is the command that gives ask, a page's own, what was kept for it. IT IS ITS VIEWER'S AND
// IN ITS TIME AS IT IS WRITTEN: one not given is asked of a person, if the page still waits on it.
func (h *hub) giveLocked(s *signIns, ask *signIn, g *credential) signInCall {
	ask.giving = true
	s.tried = ask.request
	h.dropAsksLocked(s, func(a *signIn) bool { return a.frame == ask.frame })
	s.asks = append(s.asks, ask)

	call := s.reply(ask.session, ask.request, provide(g.user, g.password))
	wipe(g)

	call.by = &g.by.act
	call.typed, call.stopped = g.by, func() { h.signInStopped(s, ask) }
	call.still = func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()

		return h.holdsLocked(g.by) && time.Now().Before(g.until) && h.asksLocked(s, ask)
	}
	call.written = func() {
		h.mu.Lock()
		defer h.mu.Unlock()

		h.askedLocked(s, ask)
	}
	call.otherwise = func() signInCall {
		h.mu.Lock()
		defer h.mu.Unlock()

		if h.asksLocked(s, ask) {
			h.dialogs++
			ask.id, ask.giving = h.dialogs, false
		}

		return s.reply(ask.session, ask.request, map[string]any{"response": "CancelAuth"})
	}

	return call
}

// reply is the command that answers request on session with with, on its way until it is delivered.
func (s *signIns) reply(session, request string, with map[string]any) signInCall {
	if s != nil {
		s.replying[session]++
	}

	return signInCall{session: session, method: "Fetch.continueWithAuth", of: s,
		params: map[string]any{"requestId": request, "authChallengeResponse": with}}
}

func withoutFragment(address string) string {
	before, _, _ := strings.Cut(address, "#")

	return before
}

func provide(user, password string) map[string]any {
	return map[string]any{"response": "ProvideCredentials", "username": user, "password": password}
}

// dropAsksLocked forgets s's sign-ins that over says are over.
func (h *hub) dropAsksLocked(s *signIns, over func(*signIn) bool) {
	s.asks = slices.DeleteFunc(s.asks, over)
	h.tellDialogLocked()
}

// frameCommitted is a commit of frame in session's page to document loader at address, main its main
// frame's; or that frame gone, or a document restored from history, at no address. The commit of a page's own sign-in's address is its
// 401 page, over which it is asked; any other is another document, and its sign-ins are over.
func (h *hub) frameCommitted(session, frame string, main bool, address, loader string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	s := h.signInsOfLocked(session)
	if s == nil {
		return
	}

	// ONE THAT CAME LATE, after its frame had begun to move on, ends no newer request (measured 2026-12-29,
	// Chrome 159: 1 of 500 pairs of navigations up to 25 ms apart).
	to := s.moves[frame].loader
	late := loader != "" && to != "" && to != loader

	// A NEW DOCUMENT has none of the last one's frames.
	if main {
		s.forget()

		for _, frames := range s.under {
			maps.DeleteFunc(frames, func(f string, _ bool) bool { return f != frame })
		}

		maps.DeleteFunc(s.moves, func(f string, _ move) bool { return f != frame })
	}

	if !late {
		s.over(frame)
	}

	h.dropAsksLocked(s, func(a *signIn) bool {
		if main && a.main && !a.shown && !a.giving && address != "" && a.address == withoutFragment(address) {
			a.shown, a.loader = true, loader

			return false
		}

		return main || a.frame == frame
	})
}

// over is the document's request of frame ended, whoever was told of it.
func (s *signIns) over(frame string) {
	for _, frames := range s.under {
		delete(frames, frame)
	}

	delete(s.moves, frame)
}

// navigating is a frame of the page whose own session is session moving to the document loader loads.
func (h *hub) navigating(session, frame, loader string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if s := h.signInsOfLocked(session); s != nil {
		s.moves[frame] = move{loader: loader, begun: time.Now(), heard: slices.Clone(s.taking)}
	}
}

// loadStopped is a frame of the page whose own session is session loading no more: what it asked for came, came
// to nothing or was given up.
func (h *hub) loadStopped(session, frame string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if s := h.signInsOfLocked(session); s != nil {
		s.over(frame)
	}
}

// signInLocked is the sign-in page target is asking a person, the first that waits, or nil.
func (h *hub) signInLocked(target string) *signIn {
	s := h.signIns[target]
	if s == nil {
		return nil
	}

	if i := slices.IndexFunc(s.asks, func(a *signIn) bool { return a.shown }); i >= 0 {
		return s.asks[i]
	}

	return nil
}

// answerSignIn answers the sign-in a names for v, if v holds input and it is the one the page being
// watched is asking: with a user name and a password, or with neither, which leaves the site's 401
// page. Under the input lock. It says whether a named a sign-in of the page's.
func (h *hub) answerSignIn(ctx context.Context, v *viewer, a dialogAnswer) bool {
	if max(len(a.User), len(a.Password)) > maxPageText || !utf8.ValidString(a.User) || !utf8.ValidString(a.Password) {
		return false
	}

	h.mu.Lock()

	p, ok := h.currentLocked()
	if !ok || p.dialog != nil || !v.input || !h.holdsLocked(v) || p.target != a.Page {
		h.mu.Unlock()

		return false
	}

	ask := h.signInLocked(p.target)
	if ask == nil || ask.id != a.ID {
		h.mu.Unlock()

		return false
	}

	// THE ASK STAYS OPEN UNTIL ITS ANSWER IS WRITTEN, so one whose viewer went first is asked of whoever
	// holds the input next; written, it was answered once, whatever becomes of it.
	s := h.signIns[p.target]

	switch {
	case !ask.main:
		with := map[string]any{"response": "CancelAuth"}

		if *a.Accept {
			with = provide(a.User, a.Password)
		}

		call := s.reply(ask.session, ask.request, with)
		call.by = &v.act

		if *a.Accept {
			call.typed, call.stopped = v, func() { h.signInStopped(s, ask) }
		}

		call.still = func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()

			if !h.holdsLocked(v) || !h.asksLocked(s, ask) || !h.askedStillLocked(&ask.question, a.ID) {
				return false
			}

			if *a.Accept {
				s.tried = ask.request
			}

			return true
		}
		call.written = func() {
			h.mu.Lock()
			defer h.mu.Unlock()

			h.askedLocked(s, ask)
		}
		h.mu.Unlock()

		if h.deliver(ctx, call) != nil {
			h.signInNotDelivered()
		}
	case *a.Accept:
		h.mu.Unlock()
		h.reloadSignedIn(ctx, p.session, s, ask, a.ID, given(v, ask, a))
	default:
		h.askedLocked(s, ask)
		h.mu.Unlock()
	}

	return true
}

// given is what v answered ask with, for its reload's challenge.
func given(v *viewer, ask *signIn, a dialogAnswer) *credential {
	return &credential{origin: ask.origin, realm: ask.realm, user: a.User, password: a.Password, by: v}
}

// signInStopped has ask asked again, as one whose last answer was not given since nobody could say that its
// person may still act.
func (h *hub) signInStopped(s *signIns, ask *signIn) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.asksLocked(s, ask) {
		h.dialogs++
		ask.id, ask.stopped = h.dialogs, true
		h.tellDialogLocked()
	}
}

// signInNotDelivered says so, and names neither the site nor what a person typed.
func (h *hub) signInNotDelivered() { h.log.Info("a sign-in's answer was not delivered") }

// reloadSignedIn loads the 401 page ask was asked over again, in session, and has given, the answer to
// it as it was shown under id, for the challenge that makes. THAT PAGE ALONE IS RELOADED, never one that took its place.
func (h *hub) reloadSignedIn(ctx context.Context, session string, s *signIns, ask *signIn, id uint64,
	given *credential,
) {
	forget := func() {
		h.mu.Lock()
		defer h.mu.Unlock()

		if s.given == given {
			s.given = nil
		}
	}

	// GIVEN ONCE THE RELOAD IS WRITTEN, not before: a challenge read until then is another request's.
	written := false

	var now *reload

	still := func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()

		if given.spent || !slices.ContainsFunc(h.pages, func(q livePage) bool {
			// A PAGE COMMITTED BEFORE IT WAS LISTED has no document named: Chrome's own check decides.
			return q.session == session && (q.loader == ask.loader || q.loader == "")
		}) || !h.holdsLocked(given.by) || !h.asksLocked(s, ask) || !h.askedStillLocked(&ask.question, id) {
			return false
		}

		now = &reload{written: make(chan struct{})}
		s.reloading = now

		return true
	}
	done := func(whole bool) {
		h.mu.Lock()
		defer h.mu.Unlock()

		pending := s.reloading == now
		if pending {
			s.reloading = nil
		}

		close(now.written)

		// NOT KEPT PAST ANOTHER DOCUMENT'S COMMIT, nor for one who may act no more, though the reload it
		// was typed for was theirs.
		if written = whole; !whole || !pending || !h.holdsLocked(given.by) {
			return
		}

		h.keeps++
		s.given = given
		given.kept, given.until = h.keeps, time.Now().Add(signInGiven)
		h.expireLocked(s, h.keeps)
	}

	params := map[string]any{}
	if ask.loader != "" {
		params["loaderId"] = ask.loader
	}

	var err error

	// A PAGE READ AS COMMITTED IS NOT YET CHROME'S OWN CURRENT ONE for a moment, and a reload naming it
	// is refused (measured 2026-12-22, 85 µs after): asked again while it is still the page's.
	for try := range 1 + signInReloads {
		if try > 0 {
			sleepCtx(ctx, signInReloadWait)
		}

		written = false
		cctx, cancel := context.WithTimeout(ctx, inputCallBound)
		err = h.cdp.CallIf(cctx, &commit{by: &given.by.act, still: still, done: done}, session, "Page.reload", params, nil)

		cancel()

		// ONE WRITTEN WHOSE REPLY IS LATE may load yet, and is never sent again: it was answered. One
		// Chrome refused every time loads nothing, and its sign-in stays open.
		if err == nil || written && errors.Is(err, context.DeadlineExceeded) {
			h.mu.Lock()
			h.askedLocked(s, ask)
			h.mu.Unlock()

			return
		}

		forget()

		if errors.Is(err, errCDPNotSent) {
			break
		}
	}

	// GIVEN UP, what was typed is kept nowhere, the timer of an earlier try among the rest.
	h.mu.Lock()
	wipe(given)
	h.mu.Unlock()

	h.signInNotDelivered()
}

// expireLocked has what s was given to keep, as kept, wiped once its time is over, asked for or not; and
// never what it was given since. IT HOLDS THE NUMBER ALONE, not what was typed.
func (h *hub) expireLocked(s *signIns, kept uint64) {
	time.AfterFunc(signInGiven, func() {
		h.mu.Lock()
		defer h.mu.Unlock()

		if g := s.given; g != nil && g.kept == kept {
			wipe(g)
			s.given = nil
		}
	})
}

// told is what a viewer is told of a sign-in: the origin that asks, as Chrome said it, and
// nothing in the site's own words, which could be anyone's.
func (a *signIn) told(page string) *toldDialog {
	return &toldDialog{Page: page, ID: a.id, Type: kindSignIn, URL: clip(a.origin), Again: a.again,
		Stopped: a.stopped}
}
