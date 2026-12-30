package guestbrowser

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"
	"unicode/utf8"
)

// THE DIALOGS A PAGE'S SCRIPT OPENS (#2452): alert, confirm, prompt, and the question a page asks
// before it is left. Chrome draws them itself, so they are in no screencast, and until one is
// answered its page runs nothing and takes no input. The engine shows the watched page's open
// dialog to every viewer and passes on the answer of the one holding input. One nobody answers
// stays open, as it would on a person's own screen, for a viewer to come or for the application's
// own CDP client, whose answer closes it here too.

// dialogKinds are the kinds of dialog Chrome names.
var dialogKinds = []string{"alert", "confirm", "prompt", "beforeunload"}

// errDialogOpened ends the wait on an input event whose page opened a dialog.
var errDialogOpened = errors.New("guestbrowser: the page opened a dialog")

// errPageGone ends the wait on an input event whose page went: Chrome may never answer one that closed
// its own window (measured 2026-12-28, Chrome 159: 22 of 120 clicks and 7 of 120 taps).
var errPageGone = errors.New("guestbrowser: the page went")

// question is what a dialog, a sign-in and a choice of account each are to whoever answers: id is the
// number an answer names, and left whether the view has ever gone from it.
type question struct {
	id   uint64
	left bool
}

// liveDialog is a page's open dialog. Its words are the page's own, bounded, and never logged.
type liveDialog struct {
	question

	kind    string
	address string
	message string
	text    string
}

// dialogOpened is a dialog Chrome opened over session's page, read in its place among the page's
// other events.
func (h *hub) dialogOpened(session string, params json.RawMessage) {
	var p struct {
		URL           string `json:"url"`
		Message       string `json:"message"`
		Type          string `json:"type"`
		DefaultPrompt string `json:"defaultPrompt"`
	}

	if json.Unmarshal(params, &p) != nil || !slices.Contains(dialogKinds, p.Type) {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	h.dialogs++
	d := &liveDialog{question: question{id: h.dialogs}, kind: p.Type, address: clip(p.URL), message: clip(p.Message)}

	// A SUGGESTION TOO LONG TO SHOW IS NOT SHOWN: its first part, sent back on OK, would be an answer
	// nobody gave.
	if len(p.DefaultPrompt) <= maxPageText {
		d.text = p.DefaultPrompt
	}

	i := slices.IndexFunc(h.pages, func(q livePage) bool { return q.session == session })
	if i < 0 {
		// A PAGE RUNS BEFORE IT IS LISTED, so its first script's dialog waits for addPageAt.
		h.early[session] = d

		return
	}

	h.pages[i].dialog = d

	if h.asked != nil && h.dispatching == session {
		h.asked(errDialogOpened)
	}

	h.tellDialogLocked()
}

// dialogClosed is session's page's dialog answered, by a viewer, by an application's own CDP client
// or by Chrome.
func (h *hub) dialogClosed(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	delete(h.early, session)

	i := slices.IndexFunc(h.pages, func(q livePage) bool { return q.session == session })
	if i < 0 || h.pages[i].dialog == nil {
		return
	}

	h.pages[i].dialog = nil
	h.pokeLeft()
	h.tellDialogLocked()
}

// toldDialog is a dialog, a sign-in or a choice of account as a viewer is told it.
type toldDialog struct {
	Page    string `json:"page"`
	ID      uint64 `json:"id"`
	Type    string `json:"type"`
	URL     string `json:"url"`
	Message string `json:"message"`
	Text    string `json:"text"`
	// Again is a sign-in whose last answer the site refused.
	Again bool `json:"again,omitempty"`
	// Stopped is a sign-in whose last answer was not given to the site: the edge did not say that its
	// person might still act.
	Stopped bool `json:"stopped,omitempty"`
	// Accounts are those a person is asked to choose from.
	Accounts []toldAccount `json:"accounts,omitempty"`
}

// dialogJSONLocked is the watched page's open dialog as a viewer is told it, or {"dialog": null}.
func (h *hub) dialogJSONLocked() []byte {
	var out struct {
		Dialog *toldDialog `json:"dialog"`
	}

	if p, ok := h.currentLocked(); ok {
		if p.dialog != nil {
			out.Dialog = &toldDialog{Page: p.target, ID: p.dialog.id, Type: p.dialog.kind, URL: p.dialog.address,
				Message: p.dialog.message, Text: p.dialog.text}
		} else if a := h.signInLocked(p.target); a != nil {
			// A SCRIPT'S DIALOG COMES FIRST: until it is answered its page runs nothing.
			out.Dialog = a.told(p.target)
		} else if a := h.accounts[p.session]; a != nil {
			out.Dialog = a.told(p)
		}
	}

	return mustJSON(out)
}

// askingLocked is the question dialogJSONLocked tells, or nil.
func (h *hub) askingLocked() *question {
	p, ok := h.currentLocked()
	if !ok {
		return nil
	}

	if p.dialog != nil {
		return &p.dialog.question
	}

	if a := h.signInLocked(p.target); a != nil {
		return &a.question
	}

	if a := h.accounts[p.session]; a != nil {
		return &a.question
	}

	return nil
}

// askedStillLocked says whether q is what is asked now, and as it was shown under id.
func (h *hub) askedStillLocked(q *question, id uint64) bool {
	return h.askingLocked() == q && q.id == id
}

// tellDialogLocked tells every viewer the watched page's dialog, if that is not what they were last
// told.
func (h *hub) tellDialogLocked() {
	// WHAT IS ASKED AGAIN, the view having gone from it, has another number: an answer still on its way
	// is to what was asked before.
	if now := h.askingLocked(); now != h.asking {
		if h.asking != nil {
			h.asking.left = true
		}

		if now != nil && now.left {
			h.dialogs++
			now.id = h.dialogs
		}

		h.asking = now
	}

	msg := frameBytes(kindDialog, h.dialogJSONLocked())
	if slices.Equal(msg, h.toldDialog) {
		return
	}

	h.toldDialog = msg

	for v := range h.viewers {
		latest(v.dialog, msg)
	}
}

// dialogAnswer is a viewer's answer to the dialog it names: accept is OK, or leaving the page; text
// is what it typed into a prompt, and user and password what it typed into a sign-in.
type dialogAnswer struct {
	Page   string `json:"page"`
	ID     uint64 `json:"id"`
	Accept *bool  `json:"accept"`
	Text   string `json:"text"`

	User     string `json:"user"`
	Password string `json:"password"`

	// Account is the account chosen, by its At.
	Account *int `json:"account"`
}

// String keeps what a person typed out of anything that renders an answer.
func (dialogAnswer) String() string { return "[redacted]" }

// GoString is String, for %#v.
func (dialogAnswer) GoString() string { return "[redacted]" }

// answerDialog answers the dialog a names for v, if v holds input and that dialog is still the open
// one of the page being watched, as Chrome last said. CHROME'S OWN COMMAND NAMES NO DIALOG, so an
// application whose CDP client answers the same one at the same moment can still have this answer
// reach the next.
func (h *hub) answerDialog(ctx context.Context, v *viewer, payload []byte) {
	var a dialogAnswer
	if decodeStrict(payload, &a) != nil || a.Page == "" || a.ID == 0 || a.Accept == nil || len(a.Text) > maxInsertText ||
		!utf8.ValidString(a.Text) {
		return
	}

	h.lockInput()
	defer h.unlockInput()

	if h.answerSignIn(ctx, v, a) || h.answerAccounts(ctx, v, a) {
		return
	}

	var session, kind string

	still := func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()

		p, ok := h.currentLocked()
		if !ok || !v.input || !h.holdsLocked(v) || p.target != a.Page || p.dialog == nil || p.dialog.id != a.ID {
			return false
		}

		session, kind = p.session, p.dialog.kind

		return true
	}

	if !still() {
		return
	}

	params := map[string]any{"accept": *a.Accept}
	if kind == "prompt" && *a.Accept {
		params["promptText"] = a.Text
	}

	cctx, cancel := context.WithTimeout(ctx, inputCallBound)
	defer cancel()

	err := h.cdp.CallIf(cctx, &commit{by: &v.act, still: still}, session, "Page.handleJavaScriptDialog", params, nil)
	if err != nil && !errors.Is(err, errCDPNotSent) {
		// NEITHER THE DIALOG NOR THE ANSWER IS NAMED: they are a page's words and a person's.
		h.log.Info("a dialog's answer was not delivered")
	}
}

// gesture is a press or a touch a page was sent the beginning of, and not yet its end. A dialog
// opened under it takes the page's input, so its end may come and not be sent: the page would then
// go on as though the button were down, and is sent that end before its next event.
type gesture struct {
	by      *viewer
	session string
	// made is its document's own number, and doc the one it was shown under as this began, neither ever
	// another page's.
	made   uint64
	doc    uint64
	method string
	button any
	// began is what its beginning was sent with, and end the end that came and was not sent, or nil
	// while it goes on.
	began map[string]any
	end   map[string]any
	// undragged is whether its drag was cancelled, and frames the sessions still to be told its end: its
	// page's, and for a button those of the page's frames of another site as it was pressed.
	undragged bool
	frames    []string
}

// begins and ends say whether an input event's parameters are a gesture's beginning or its end.
func begins(p map[string]any) bool { return p["type"] == "mousePressed" || p["type"] == "touchStart" }

func ends(p map[string]any) bool {
	return p["type"] == "mouseReleased" || p["type"] == "touchEnd" || p["type"] == "touchCancel"
}

// followGesture keeps what an input event for ev, on page as it was, did to the gestures begun:
// reached says it was written to Chrome, which did not refuse it, told the sessions the end of what it
// began goes to. An end that did not is owed, as one that is no click and no tap; so is the end of what
// goes on where a new beginning did not, or that one's end would pass for it and be a tap the page never
// had the start of (#2504). Under the input lock.
func (h *hub) followGesture(v *viewer, page livePage, ev inputTarget, method string, params any,
	reached bool, told []string,
) {
	p, ok := params.(map[string]any)
	if !ok {
		return
	}

	same := func(g gesture) bool { return g.is(ev, method, p) }

	switch {
	case reached && begins(p):
		h.gestures = append(slices.DeleteFunc(h.gestures, same),
			gesture{by: v, began: p, session: page.session, made: page.made, doc: ev.doc, method: method,
				button: p["button"], frames: told})
	case reached && ends(p):
		h.gestures = slices.DeleteFunc(h.gestures, same)
	case ends(p):
		if i := slices.IndexFunc(h.gestures, same); i >= 0 && h.gestures[i].end == nil && h.gestures[i].by == v {
			// IN THE ORDER THEY CAME, each saying which buttons were still down after it.
			g := h.gestures[i]
			g.end = neutralEnd(p)
			h.gestures = append(slices.Delete(h.gestures, i, i+1), g)
			h.pokeLeft()
		}
	case begins(p):
		if i := slices.IndexFunc(h.gestures, same); i >= 0 && h.gestures[i].end == nil {
			g := h.gestures[i]
			g.end = neutralEnd(g.began)
			h.gestures = append(slices.Delete(h.gestures, i, i+1), g)
			h.pokeLeft()
		}
	}
}

// is says whether g is the press or the touch p begins or ends in document ev.
func (g gesture) is(ev inputTarget, method string, p map[string]any) bool {
	return g.doc == ev.doc && g.method == method && g.button == p["button"]
}

// goesOn says whether what p ends in document ev was begun and has no end yet. Under the input lock.
func (h *hub) goesOn(ev inputTarget, method string, p map[string]any) bool {
	return slices.ContainsFunc(h.gestures, func(g gesture) bool { return g.end == nil && g.is(ev, method, p) })
}

// masked is p, a mouse event in document ev, saying that only the buttons the page was sent the press
// of are down: one pressed under a dialog never was, whatever its viewer holds. Under the input lock.
func (h *hub) masked(ev inputTarget, method string, p map[string]any) map[string]any {
	if method != mouseEvent {
		return p
	}

	down := 0

	if begins(p) {
		down = buttonBits[p["button"]]
	}

	for _, g := range h.gestures {
		if g.doc == ev.doc && g.end == nil && (!ends(p) || !g.is(ev, method, p)) {
			down |= buttonBits[g.button]
		}
	}

	masked := maps.Clone(p)
	masked["buttons"] = down

	return masked
}

// mouseEvent is Chrome's command for a pointer's event, a wheel's among them.
const mouseEvent = "Input.dispatchMouseEvent"

// buttonBits are the buttons a mouse event's own mask of those still down is made of.
var buttonBits = map[any]int{"left": 1, "right": 2, "middle": 4, "back": 8, "forward": 16}

// neutralEnd is the end of a press or a touch, made of either's beginning or its end, that is no
// click of what was pressed and no tap: a button is let go outside the page, since Chrome makes a
// click of one let go where it was pressed whatever its clickCount (measured 2026-12-26, Chrome 158).
func neutralEnd(of map[string]any) map[string]any {
	end := maps.Clone(of)

	switch of["type"] {
	case "mousePressed":
		end["type"], end["buttons"], end["clickCount"] = "mouseReleased", 0, 0
		end["x"], end["y"] = outside, outside
	case "mouseReleased":
		end["clickCount"], end["x"], end["y"] = 0, outside, outside
	default:
		end["type"], end["touchPoints"] = "touchCancel", []any{}
	}

	return end
}

// outside is a place left of and above every page.
const outside = -1

// toldOf is the sessions a gesture of method on session's page is ended on. WHICH FRAME OF ANOTHER SITE
// HAS A BUTTON DOWN is not known, and one is told only by its own session, so all are: one that had none
// down hears a button let go that was pressed elsewhere. (Measured as neutralEnd's was.)
func (h *hub) toldOf(session, method string) []string {
	told := []string{session}
	if method != mouseEvent {
		return told
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	for f, page := range h.frames {
		if page == session {
			told = append(told, f)
		}
	}

	return told
}

// sendNeutral sends what is left of g's end to document ev in session while still, and says whether all
// of it was written. WHAT WAS WRITTEN IS NEVER SENT AGAIN, each frame's its own. Each command's answer is
// waited for leftEndBound, so an end is written though its page answered nothing before it.
//
// A DRAG IS CANCELLED FIRST: Chrome drops one whose button is let go, wherever that is. With none going
// on the cancel does nothing, only the left button drags, and one refused keeps no button down.
func (h *hub) sendNeutral(ctx context.Context, session string, ev inputTarget, g *gesture, still func() bool) bool {
	// AT ONCE, so many frames are waited for no longer than one.
	unwritten := func(to []string, method string, params any) []string {
		_, send, done := h.sending(ctx, nil, session, ev, leftEndBound, still)
		defer done()

		var each sync.WaitGroup

		written := make([]bool, len(to))
		for i, session := range to {
			each.Go(func() { written[i], _ = send(session, method, params, nil) }) //nolint:errcheck // one not written is owed still
		}

		each.Wait()

		var left []string

		for i, session := range to {
			if !written[i] {
				left = append(left, session)
			}
		}

		return left
	}

	if g.method == mouseEvent && g.button == "left" && !g.undragged {
		if len(unwritten([]string{session}, "Input.cancelDragging", nil)) > 0 {
			return false
		}

		g.undragged = true
	}

	g.frames = unwritten(g.frames, g.method, g.end)

	return len(g.frames) == 0
}

// settleGestures sends document made, shown as ev, the ends owed to it before p, v's next event,
// through send, which says whether one was written, and forgets the gestures of documents gone. One
// begun by a viewer who has lost input since, or before the view last moved off its page, is owed its
// end too: it may be sent none. So is a button p presses again, whose release never came; a touch begun
// again is another finger of the same one. It says whether all were sent: past one that was not,
// nothing is, p included. Under the input lock.
func (h *hub) settleGestures(v *viewer, made uint64, ev inputTarget, method string, p map[string]any,
	send func(*gesture) bool,
) bool {
	h.mu.Lock()
	h.gestures = slices.DeleteFunc(h.gestures, func(g gesture) bool {
		return !slices.ContainsFunc(h.pages, func(p livePage) bool { return p.session == g.session && p.made == g.made })
	})
	h.mu.Unlock()

	endedFirst := func() {
		slices.SortStableFunc(h.gestures, func(a, b gesture) int {
			switch {
			case a.end != nil && b.end == nil:
				return -1
			case a.end == nil && b.end != nil:
				return 1
			}

			return 0
		})
	}

	// WHAT CAME FIRST, in its order, then what never came, and only then what goes on: each says which
	// buttons are down after it.
	endedFirst()

	for i := range h.gestures {
		g := &h.gestures[i]

		again := method == mouseEvent && begins(p) && g.is(ev, method, p)
		if g.made == made && g.end == nil && (g.by != v || g.doc != ev.doc || again) {
			g.end = neutralEnd(g.began)
		}
	}

	endedFirst()

	for i, down := len(h.gestures)-1, 0; i >= 0; i-- {
		g := &h.gestures[i]
		if g.made != made {
			continue
		}

		if bit := buttonBits[g.button]; bit != 0 {
			if g.end != nil {
				g.end["buttons"] = down
			}

			down |= bit
		}
	}

	settled := true

	for i := 0; i < len(h.gestures) && settled; {
		if g := &h.gestures[i]; g.end == nil || g.made != made {
			i++
		} else if settled = send(g); settled {
			h.gestures = slices.Delete(h.gestures, i, i+1)
		}
	}

	return settled
}

// watchLeft ends what is left on a page, whenever a page, a viewer or a dialog may have left one, until
// ctx ends.
func (h *hub) watchLeft(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.left:
		}

		if !h.endLeft(ctx) {
			sleepCtx(ctx, leftEndRetry)
			h.pokeLeft()
		}
	}
}

// endLeft ends the presses and touches whose own end will not come: those on a page the view has gone
// from, whose viewer has forgotten them, those of a viewer who no longer holds input, and one whose end
// came and was not sent (#2612). A page left thinking a finger is down takes the next touch on it for
// that finger moving. EACH END IS NO CLICK AND NO TAP. It says whether each was written; a page with a
// dialog open is asked of again as that closes. The input lock is let go between pages.
func (h *hub) endLeft(ctx context.Context) bool {
	h.lockInput()
	docs := make([]uint64, 0, len(h.gestures))

	for _, g := range h.gestures {
		if !slices.Contains(docs, g.made) {
			docs = append(docs, g.made)
		}
	}
	h.unlockInput()

	ended := true

	for _, made := range docs {
		if !h.endLeftOn(ctx, made) {
			ended = false
		}
	}

	return ended
}

// endLeftOn is endLeft for document made.
func (h *hub) endLeftOn(ctx context.Context, made uint64) bool {
	h.lockInput()
	defer h.unlockInput()

	type leaving struct {
		ev      inputTarget
		session string
		// holder is whose gestures there go on, those begun since the view last came to it.
		holder *viewer
	}

	page := func() (leaving, bool) {
		h.mu.Lock()
		defer h.mu.Unlock()

		i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.made == made })
		if i < 0 || h.pages[i].dialog != nil {
			return leaving{}, false
		}

		p := h.pages[i]
		if _, gone := h.detached[p.session]; gone {
			return leaving{}, false
		}

		return leaving{ev: inputTarget{page: p.target, doc: p.doc}, session: p.session, holder: h.holder}, true
	}

	l, ok := page()
	if !ok {
		return true
	}

	still := func() bool {
		now, ok := page()

		return ok && now == l
	}

	return h.settleGestures(l.holder, made, l.ev, "", nil, func(g *gesture) bool {
		return h.sendNeutral(ctx, l.session, l.ev, g, still)
	})
}
