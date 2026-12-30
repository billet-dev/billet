package guestbrowser

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// WHAT IS TYPED INTO A FIELD THAT HIDES IT IS WRITTEN IN ONE STEP. The viewer says of each key and text whether
// it is one's, and the page's own process looks at the field and writes to it in the same turn. The page hears of
// it by its input event, and not beforeinput and textInput, which Chrome fires of no such writing (measured
// 2026-12-29, Chrome 159).
//
// ONCE ONE IS LOST, SO IS ALL THAT IS TYPED AFTER IT, until its person chooses a place to type again: what comes
// next was typed by one who thought it had gone, and text with a hole in it is worse than none. The viewer numbers what it types and where it chooses, and is
// told with the focus how far the engine was and what was lost last.

// focusedField finds el, the element that has the focus of the engine's own world's page, as focusExpression does.
const focusedField = `
  let el = document.activeElement;
  for (let i = 0; i < 8 && el; i++) {
    if (el.shadowRoot && el.shadowRoot.activeElement) { el = el.shadowRoot.activeElement; continue; }
    if (el.tagName === 'IFRAME' || el.tagName === 'FRAME') {
      let doc = null;
      try { doc = el.contentDocument; } catch (e) { doc = null; }
      if (doc && doc.activeElement) { el = doc.activeElement; continue; }
    }
    break;
  }`

// writeHiddenFunction types text into the field in focus if it hides what is typed, and says whether it does. WHAT THE
// FIELD MAKES OF IT IS ITS OWN: one that is full takes nothing, as from a keyboard.
const writeHiddenFunction = `function (text) {` + focusedField + `
  if (!el || el.tagName !== 'INPUT' || el.type !== 'password') return false;
  el.ownerDocument.execCommand('insertText', false, text);
  return true;
}`

// lookBound is how long an Enter not said to be for a field that hides it waits to be told where it goes: a page
// that does not answer has it all the same.
const lookBound = time.Second

// hidingType is the type of a field that hides what is typed into it, as parseFocus says it.
const hidingType = "password"

// shiftKey is Shift in an event's modifiers.
const shiftKey = 8

var errNoWorld = errors.New("guestbrowser: the page has no frame to read the focus in")

// numbered is what a viewer says beside a key, a text, a press, its release or a tap, from one told that the engine counts.
type numbered struct {
	// N is its number among them, a key's lift its press's own, and 0 from a viewer that counts none.
	N uint64 `json:"n"`
	// Hidden says it is for a field that hides it.
	Hidden bool `json:"hidden"`
}

// typedKey is what a frame says of itself: whether it is a key's lift, and whether it chooses a place to type, as
// a press, a tap and a Tab do and the release of one's button, or enters what was typed, as Enter does. The zero
// value is of one not numbered.
type typedKey struct {
	numbered
	up, chooses, releases, enters bool
}

// typedOf reads a frame that inputEvent has taken.
func typedOf(kind byte, payload []byte) typedKey {
	var e struct {
		Type      string `json:"type"`
		Key       string `json:"key"`
		Modifiers int    `json:"modifiers"`
		numbered
	}

	if json.Unmarshal(payload, &e) != nil {
		return typedKey{}
	}

	// WITH ANOTHER KEY HELD a Tab or an Enter is a shortcut, and does neither; with Shift a Tab goes the other way.
	alone := kind == kindKey && e.Modifiers&^shiftKey == 0

	return typedKey{numbered: e.numbered, up: kind == kindKey && e.Type == "up", enters: alone && e.Key == "Enter",
		releases: kind == kindPointer && e.Type == "up",
		chooses:  kind == kindPointer || kind == kindTouch || (alone && e.Key == "Tab")}
}

// Typed is what a viewer that holds the input is told of what it numbered: how far the engine was as the focus was
// read, the last of it that was lost, the last choice of a place that reached the page, and the last Enter pressed
// in a field that hides what is typed, each 0 for none. Keys is always there, so its absence is an engine before it.
type Typed struct {
	Keys    uint64 `json:"keys"`
	Refused uint64 `json:"refused,omitempty"`
	Chosen  uint64 `json:"chosen,omitempty"`
	Entered uint64 `json:"entered,omitempty"`
}

// keyCount is how far the engine is with what a viewer numbered: done is the last it is done with, lost the last
// that was lost, broken whether nothing was chosen since, unwritten the last that was not written, lost or not, and
// chosen and entered as Typed has them.
type keyCount struct {
	done, lost, unwritten, chosen, entered uint64
	broken                                 bool
}

// readKeysLocked is how far it was with the input holder's when the focus was last read, and the last that was
// lost, which waits for no reading: a page that does not answer is what loses most.
func (h *hub) readKeysLocked() Typed {
	if h.holder == nil {
		return Typed{}
	}

	read := h.holder.read

	return Typed{Keys: read.done, Refused: h.holder.keys.lost, Chosen: read.chosen, Entered: read.entered}
}

// mayType says whether v's k may be written: a key's lift if its press was, a choice always, and anything else
// while nothing was lost since v last chose.
func (h *hub) mayType(v *viewer, k typedKey) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	switch {
	case k.N == 0:
		return true
	case k.up:
		return v.keys.unwritten != k.N
	}

	return k.chooses || !v.keys.broken
}

// typed counts k as done with, reached saying whether the page had it and hides whether what had the focus as it was
// written hid what is typed, and tells its viewer at once of one lost.
func (h *hub) typed(v *viewer, k typedKey, reached, hides bool) {
	if k.N == 0 || k.up {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	c := &v.keys
	c.done = max(c.done, k.N)

	switch {
	case reached && k.releases && c.lost > c.chosen:
		// LOST WHILE THE BUTTON WAS DOWN: letting it go is no choice made after it.
	case reached:
		// A CHOICE, or nothing was lost before it.
		c.broken = false

		if k.chooses {
			c.chosen = k.N
		}

		if k.enters && hides {
			c.entered = k.N
		}
	case k.Hidden || c.broken:
		// AN ORDINARY LETTER NOT WRITTEN loses nothing after it.
		c.lost, c.unwritten, c.broken = k.N, k.N, true

		if v == h.holder {
			h.focus.Refused = c.lost
			h.tellFocusLocked()
		}
	default:
		c.unwritten = k.N
	}
}

// typingWorld is the engine's own world on session's page, made if it has none yet.
func (h *hub) typingWorld(ctx context.Context, session string) (int64, error) {
	h.mu.Lock()
	world := h.world
	h.mu.Unlock()

	if world != 0 {
		return world, nil
	}

	return h.makeWorld(ctx, session)
}

// writeHidden has session's page type text into its field in focus, if that hides it, as send writes it. It says
// whether it did; what could not be told is no, and IS NEVER WRITTEN AGAIN: a page that went as it was asked is
// answered as one that refused it, whether it had it or not (measured 2026-12-29, Chrome 159).
func (h *hub) writeHidden(ctx context.Context, session, text string, send func(string, string, any, any) (bool, error)) (bool, error) {
	world, err := h.typingWorld(ctx, session)
	if err != nil {
		return false, err
	}

	var answer struct {
		Result struct {
			Value bool `json:"value"`
		} `json:"result"`
	}

	// AN ARGUMENT, which no listener of the page's scripts is told of as it is of a script's text; and a
	// person's own act, as typing is.
	_, err = send(session, "Runtime.callFunctionOn", map[string]any{"functionDeclaration": writeHiddenFunction,
		"executionContextId": world, "arguments": []map[string]any{{"value": text}}, "returnByValue": true,
		"userGesture": true}, &answer)

	return err == nil && answer.Result.Value, err
}

// hidesTyping says whether what has the focus of session's page hides what is typed into it, read now. WHAT
// COULD NOT BE READ does not.
func (h *hub) hidesTyping(ctx context.Context, session string) bool {
	world, err := h.typingWorld(ctx, session)
	if err != nil {
		return false
	}

	value, err := h.readFocus(ctx, session, world)

	return err == nil && parseFocus(value).Type == hidingType
}
