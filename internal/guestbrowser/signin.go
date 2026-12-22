package guestbrowser

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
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
	asks   []*signIn
	given  *credential
	// tried is the request that was last given an answer: challenged again, the answer was refused.
	tried string
}

// holds says whether session holds a request whose sign-in a person is being asked.
func (s *signIns) holds(session string) bool {
	return slices.ContainsFunc(s.asks, func(a *signIn) bool { return !a.main && a.session == session })
}

// signIn is one challenge waiting for a person.
type signIn struct {
	id     uint64
	origin string
	realm  string
	frame  string
	again  bool
	// main is a page's own, already cancelled, and shown once the 401 page it left has committed;
	// a frame's is held as request on session.
	main    bool
	shown   bool
	session string
	request string
}

// credential is what a person answered a page's own sign-in with, until its reload is challenged.
// It is given to the origin and the realm that person was shown, and to no other.
type credential struct {
	origin, realm  string
	user, password string
	until          time.Time
}

// String keeps a credential out of anything that renders one.
func (credential) String() string { return "[redacted]" }

// GoString is String, for %#v.
func (credential) GoString() string { return "[redacted]" }

// signInCall is the command that answers what a sign-in session was told.
type signInCall struct {
	session, method string
	params          map[string]any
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

// joinSignIns gives page target, whose own session is page, a sign-in session of the engine's, or a
// newer one in place of the one it has, unless that one holds a sign-in a person is being asked:
// leaving it would let go of the request.
func (h *hub) joinSignIns(ctx context.Context, page, target string) error {
	h.mu.Lock()
	held := h.signIns[target] != nil && slices.ContainsFunc(h.signIns[target].joined, h.signIns[target].holds)
	h.mu.Unlock()

	if held {
		return nil
	}

	var at struct {
		SessionID string `json:"sessionId"`
	}

	if err := h.cdp.Call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": target, "flatten": true},
		&at); err != nil {
		return err
	}

	// NEVER WITHOUT A SESSION: the command that follows would be the browser's own.
	if at.SessionID == "" {
		return errors.New("guestbrowser: a page gave no sign-in session")
	}

	// KNOWN BEFORE IT TAKES ANYTHING, so nothing it is told is of no page.
	h.mu.Lock()

	s := h.signIns[target]
	if s == nil {
		s = &signIns{target: target}
		h.signIns[target] = s
	}

	s.page = page
	s.joined = append(s.joined, at.SessionID)
	h.mu.Unlock()

	// DOCUMENTS ALONE: every request taken is paused until it is let go on, and a page's others are
	// many.
	err := h.cdp.Call(ctx, at.SessionID, "Fetch.enable", map[string]any{"handleAuthRequests": true,
		"patterns": []any{map[string]any{"urlPattern": "*", "resourceType": "Document"}}}, nil)

	h.mu.Lock()

	older := slices.DeleteFunc(slices.Clone(s.joined), func(o string) bool { return o == at.SessionID })

	// THE OLDER ONE STAYS where the newer takes nothing, or it holds a sign-in begun since; and
	// whichever holds one is not left, both if both do.
	stays := err != nil || slices.ContainsFunc(older, s.holds)
	leave := slices.DeleteFunc(slices.Clone(s.joined), func(o string) bool {
		return s.holds(o) || stays == (o != at.SessionID)
	})
	s.joined = slices.DeleteFunc(s.joined, func(o string) bool { return slices.Contains(leave, o) })

	if len(s.joined) == 0 && h.signIns[target] == s {
		delete(h.signIns, target)
	}

	h.mu.Unlock()

	for _, o := range leave {
		_ = callBoundedErr(ctx, h.cdp, "", "Target.detachFromTarget", map[string]any{"sessionId": o}, castCallBound) //nolint:errcheck // it went with its page
	}

	return err
}

// rejoinSignIns joins every page's sign-ins again.
func (h *hub) rejoinSignIns(ctx context.Context) {
	h.mu.Lock()

	type page struct{ session, target string }

	pages := make([]page, 0, len(h.signIns))
	for _, s := range h.signIns {
		pages = append(pages, page{s.page, s.target})
	}

	h.mu.Unlock()

	for _, p := range pages {
		jctx, cancel := context.WithTimeout(ctx, castCallBound)
		_ = h.joinSignIns(jctx, p.session, p.target) //nolint:errcheck // a page gone, or the one it had stays
		cancel()
	}
}

// signInsGone forgets a page's sign-ins with its page.
func (h *hub) signInsGone(target string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	delete(h.signIns, target)
	h.tellDialogLocked()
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
		h.dropAsksLocked(s, func(a *signIn) bool { return a.frame == p.FrameID && a.request != p.RequestID })
	}

	return signInCall{session, "Fetch.continueRequest", map[string]any{"requestId": p.RequestID}}, true
}

// challenged is a challenge one of the engine's sign-in sessions was told of, and the command that
// answers it now, if one does.
func (h *hub) challenged(session string, params json.RawMessage) (signInCall, bool) {
	var p struct {
		RequestID string `json:"requestId"`
		FrameID   string `json:"frameId"`
		Challenge struct {
			Source string `json:"source"`
			Origin string `json:"origin"`
			Realm  string `json:"realm"`
		} `json:"authChallenge"`
	}

	if json.Unmarshal(params, &p) != nil || p.RequestID == "" {
		return signInCall{}, false
	}

	answer := func(with map[string]any) (signInCall, bool) {
		return signInCall{session, "Fetch.continueWithAuth",
			map[string]any{"requestId": p.RequestID, "authChallengeResponse": with}}, true
	}
	cancel := map[string]any{"response": "CancelAuth"}

	h.mu.Lock()
	defer h.mu.Unlock()

	s := h.signInsOfLocked(session)

	// A PROXY'S IS NO SITE'S: a person is never asked for what the session's own way out wants.
	if s == nil || p.Challenge.Source == "Proxy" {
		return answer(cancel)
	}

	main := p.FrameID == s.target || slices.ContainsFunc(h.pages, func(q livePage) bool {
		return q.target == s.target && q.mainFrame == p.FrameID
	})
	again := s.tried == p.RequestID

	if g := s.given; main && g != nil {
		s.given = nil

		if !again && g.origin == p.Challenge.Origin && g.realm == p.Challenge.Realm && time.Now().Before(g.until) {
			s.tried = p.RequestID

			return answer(provide(g.user, g.password))
		}
	}

	h.dropAsksLocked(s, func(a *signIn) bool { return a.frame == p.FrameID })

	if len(s.asks) >= maxSignIns {
		return answer(cancel)
	}

	h.dialogs++
	s.asks = append(s.asks, &signIn{id: h.dialogs, origin: p.Challenge.Origin, realm: p.Challenge.Realm,
		frame: p.FrameID, again: again, main: main, shown: !main, session: session, request: p.RequestID})

	if main {
		return answer(cancel)
	}

	h.tellDialogLocked()

	return signInCall{}, false
}

func provide(user, password string) map[string]any {
	return map[string]any{"response": "ProvideCredentials", "username": user, "password": password}
}

// dropAsksLocked forgets s's sign-ins that over says are over.
func (h *hub) dropAsksLocked(s *signIns, over func(*signIn) bool) {
	s.asks = slices.DeleteFunc(s.asks, over)
	h.tellDialogLocked()
}

// frameCommitted is a commit of frame in session's page, main its main frame's, or that frame gone.
// The first commit after a page's own sign-in is its 401 page, over which it is asked; any other is
// another document, and its sign-ins are over.
func (h *hub) frameCommitted(session, frame string, main bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	s := h.signInsOfLocked(session)
	if s == nil {
		return
	}

	if main {
		s.given = nil
	}

	h.dropAsksLocked(s, func(a *signIn) bool {
		if main && a.main && !a.shown {
			a.shown = true

			return false
		}

		return main || a.frame == frame
	})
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
	if !ok || p.dialog != nil || !v.input || h.holder != v || p.target != a.Page {
		h.mu.Unlock()

		return false
	}

	ask := h.signInLocked(p.target)
	if ask == nil || ask.id != a.ID {
		h.mu.Unlock()

		return false
	}

	// ANSWERED ONCE, whatever becomes of it.
	s := h.signIns[p.target]
	h.dropAsksLocked(s, func(o *signIn) bool { return o == ask })

	var call signInCall

	switch {
	case !ask.main:
		with := map[string]any{"response": "CancelAuth"}

		if *a.Accept {
			s.tried = ask.request
			with = provide(a.User, a.Password)
		}

		call = signInCall{ask.session, "Fetch.continueWithAuth",
			map[string]any{"requestId": ask.request, "authChallengeResponse": with}}
	case *a.Accept:
		s.given = &credential{origin: ask.origin, realm: ask.realm, user: a.User, password: a.Password,
			until: time.Now().Add(signInGiven)}

		// THE 401 PAGE ALONE IS RELOADED, never one that took its place.
		params := map[string]any{}
		if p.loader != "" {
			params["loaderId"] = p.loader
		}

		call = signInCall{p.session, "Page.reload", params}
	}

	h.mu.Unlock()

	if call.method == "" {
		return true
	}

	err := callBoundedErr(ctx, h.cdp, call.session, call.method, call.params, inputCallBound)

	// A PAGE READ AS COMMITTED IS NOT YET CHROME'S OWN CURRENT ONE for a moment, and a reload naming it
	// is refused (measured 2026-12-22, 85 µs after): asked again while it is still the page's.
	for range signInReloads {
		if err == nil || call.method != "Page.reload" {
			break
		}

		sleepCtx(ctx, signInReloadWait)

		if !h.stillAt(p) {
			break
		}

		err = callBoundedErr(ctx, h.cdp, call.session, call.method, call.params, inputCallBound)
	}

	if err != nil {
		h.mu.Lock()
		s.given = nil
		h.mu.Unlock()

		// NOTHING OF THE SIGN-IN IS NAMED: neither the site nor what a person typed.
		h.log.Info("a sign-in's answer was not delivered")
	}

	return true
}

// stillAt says whether page p shows the document it did.
func (h *hub) stillAt(p livePage) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	return slices.ContainsFunc(h.pages, func(q livePage) bool { return q.session == p.session && q.doc == p.doc })
}

// told is what a viewer is told of a sign-in: the origin that asks, as Chrome said it, and
// nothing in the site's own words, which could be anyone's.
func (a *signIn) told(page string) *toldDialog {
	return &toldDialog{Page: page, ID: a.id, Type: kindSignIn, URL: clip(a.origin), Again: a.again}
}
