package guestbrowser

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// THE FOCUSED FIELD IS READ FROM A WORLD THE PAGE CANNOT SEE, so a viewer can offer a
// native input of the same kind (#1026). While anyone watches, the engine evaluates
// focusExpression four times a second in an isolated world of its own on the watched
// page, which the page's scripts cannot reach. A binding a page's world could not see
// reported nothing without Runtime.enable (Chrome 158, measured 2026-12-01), and
// Runtime.enable is the engine's to avoid: it floods the pipe with what pages log, and
// it is a tell a page can detect. Polling also needs no focus event, which a page in a
// window without the display's focus does not get (Xvfb with no window manager,
// measured). What is read is the field's attributes, which the page controls, so each
// is held to a closed vocabulary here and anything else reads empty; a field's value is
// never read.

// liveWorld names the engine's isolated world.
const liveWorld = "billet-live"

// focusExpression is the focused field's tag, type, inputmode and autocomplete, as JSON,
// each attribute cut short in the page before it is serialized: what a page puts in an
// attribute is not to grow the engine's one CDP connection past its bound. The focus is
// followed into open shadow roots and frames of the page's own origin, a few levels at
// most; a frame of another origin is a document the engine's world cannot read, and is
// nothing editable focused as far as a viewer is told.
//
// WHERE IT IS (#1347) is its rectangle and its first labels', a tap on a label being a tap on its
// field: in the pixels of the watched page's viewport, as an input's coordinates are, so a frame's
// place is added to what is inside it, and cut to what the viewport and its frames show of it.
//
// Beside it, whether the document has lost the browser's focus, whether what is focused is a
// frame, and how many presses the document has seen begin, counted by listeners of the
// engine's own world (#2452). They are added again at every look, which adds none twice, since
// document.open takes a window's listeners away; the counter is under a symbol, which no element
// of the page's can be named for.
const focusExpression = `(() => {
  const key = Symbol.for('billet.presses');
  const heard = globalThis[key] ??= { n: 0, last: 0 };
  heard.hear ??= (e) => { if (e.isTrusted) { heard.n++; heard.last = Date.now(); } };
  for (const kind of ['pointerdown', 'mousedown', 'touchstart']) {
    addEventListener(kind, heard.hear, { capture: true, passive: true });
  }
  const presses = { seen: heard.n, last: heard.last, away: !document.hasFocus(), framed: false };
  let el = document.activeElement;
  let left = 0, top = 0;
  let clip = [0, 0, innerWidth, innerHeight];
  let i = 0;
  for (; i < 8 && el; i++) {
    if (el.shadowRoot && el.shadowRoot.activeElement) { el = el.shadowRoot.activeElement; continue; }
    if (el.tagName === 'IFRAME' || el.tagName === 'FRAME') {
      presses.framed = true;
      let doc = null;
      try { doc = el.contentDocument; } catch (e) { doc = null; }
      if (doc && doc.activeElement) {
        const at = el.getBoundingClientRect(), css = getComputedStyle(el);
        left += at.left + el.clientLeft + (parseFloat(css.paddingLeft) || 0);
        top += at.top + el.clientTop + (parseFloat(css.paddingTop) || 0);
        const view = doc.defaultView;
        clip = [Math.max(clip[0], left), Math.max(clip[1], top),
          Math.min(clip[2], left + view.innerWidth), Math.min(clip[3], top + view.innerHeight)];
        el = doc.activeElement;
        continue;
      }
    }
    break;
  }
  // DEEPER THAN IT IS FOLLOWED, what is focused may be a frame.
  if (i === 8) presses.framed = true;
  if (!el || !(el.tagName === 'INPUT' || el.tagName === 'TEXTAREA' || el.isContentEditable)) return JSON.stringify(presses);
  const attr = (name, n) => String(el.getAttribute(name) || '').slice(0, n);
  const labels = el.labels || [];
  const boxes = [el, labels[0], labels[1], labels[2]].filter(Boolean).map((e) => {
    const b = e.getBoundingClientRect();
    const x = Math.max(b.left + left, clip[0]), y = Math.max(b.top + top, clip[1]);
    return [x, y, Math.min(b.right + left, clip[2]) - x, Math.min(b.bottom + top, clip[3]) - y].map(Math.round);
  });
  return JSON.stringify({
    ...presses,
    tag: el.tagName === 'INPUT' || el.tagName === 'TEXTAREA' ? el.tagName.toLowerCase() : 'contenteditable',
    type: el.tagName === 'INPUT' ? (attr('type', 32) || 'text') : '',
    inputmode: attr('inputmode', 32),
    autocomplete: attr('autocomplete', 512),
    boxes,
  });
})()`

// Focus is the focused field as a viewer is told it: every string one of its vocabulary
// or empty. An empty Tag is nothing editable focused. Page and Doc name the page and the
// document the field is in (#1026), as a screencast frame's meta names them, so a viewer
// never takes one document's field for another's: a viewer's own frames are drawn on its
// own time, and a report can come before the frame of its document. Absent from an engine
// before them, and from nothing focused.
type Focus struct {
	Tag          string `json:"tag"`
	Type         string `json:"type"`
	InputMode    string `json:"inputmode"`
	Autocomplete string `json:"autocomplete"`
	Page         string `json:"page,omitempty"`
	Doc          uint64 `json:"doc,omitempty"`
	// Made is the number that document keeps for as long as it is loaded, as a frame's meta has it.
	Made uint64 `json:"made,omitempty"`
	// Boxes is where the field and its labels are, and Touches how many of the input holder's touches
	// had ended, and what they focused settled, before this was read (#1347): with them a viewer
	// matches its person's tap to the field it landed on. Touches is always there, so its absence
	// is an engine before it.
	Boxes   boxList `json:"boxes,omitempty"`
	Touches uint64  `json:"touches"`
	// Dropped is the last of those touches, by its place, that the page never had the end of (#2504):
	// it answers no tap at or before it.
	Dropped uint64 `json:"dropped,omitempty"`
	Typed
	// Unheard says presses sent to the watched page do not reach it (#2452).
	Unheard bool `json:"unheard,omitempty"`
}

// maxBoxes is a field's own rectangle and three labels'.
const maxBoxes = 4

// boxList is a field's rectangles as the JSON a viewer is told, [[left, top, width, height], ...],
// or empty for none: a string, so a Focus compares.
type boxList string

// MarshalJSON writes the rectangles as they are held.
func (b boxList) MarshalJSON() ([]byte, error) {
	if b == "" {
		return []byte("[]"), nil
	}

	return []byte(b), nil
}

// UnmarshalJSON holds what the page's rectangles read as to at most maxBoxes of four whole numbers
// within the coordinate bound, none empty. Anything else is no rectangle, never a reading refused.
func (b *boxList) UnmarshalJSON(data []byte) error {
	*b = ""

	var read [][]float64
	if json.Unmarshal(data, &read) != nil {
		return nil //nolint:nilerr // what a page answers for its rectangles is no reason to lose the focus read with them
	}

	var kept [][4]int

	for _, r := range read[:min(len(read), maxBoxes)] {
		if len(r) != 4 || slices.ContainsFunc(r, func(x float64) bool { return !finite(x) }) || r[2] <= 0 || r[3] <= 0 {
			continue
		}

		kept = append(kept, [4]int{int(r[0]), int(r[1]), int(r[2]), int(r[3])})
	}

	if len(kept) > 0 {
		*b = boxList(mustJSON(kept))
	}

	return nil
}

// touchSettle is how long after a touch's end was answered what it focused is taken as settled.
// Measured on Chrome 158, 2026-12-23: a field, its label and a button whose click focuses a field at
// once had the focus by the answer, each of 15 times; one focused on the click's next animation frame
// had it within 18 ms after.
const touchSettle = 150 * time.Millisecond

// unheardAfter is how long a press may go unseen by its page before it counts as lost.
const unheardAfter = time.Second

// presses follows whether the presses sent to the watched document reach it (#2452). Some of
// Chrome's own windows (an HTTP sign-in, a payment sheet) take a page's input and are told of by
// no CDP event. NEITHER SIGN IS ENOUGH ALONE: the document also loses focus to a prompt that
// takes nothing (location, notifications), and a press in another origin's frame is never the
// document's to see. So a press is lost when the document lost focus since it last saw one, and
// did not see this one.
type presses struct {
	// world is the one the count was read in, seen the count, and heard when the document last saw a
	// press.
	world int64
	seen  int64
	heard time.Time
	away  bool
	// sent is when each press the document has not seen was sent, in order.
	sent []time.Time
}

// maxUnseen bounds the presses kept: the oldest is what says they are lost.
const maxUnseen = 64

// send notes a press as it is written at a time.
func (p *presses) send(at time.Time) {
	if at.After(p.heard) && len(p.sent) < maxUnseen {
		p.sent = append(p.sent, at)
	}
}

// unsend forgets a press noted at a time and never written.
func (p *presses) unsend(at time.Time) {
	p.sent = slices.DeleteFunc(p.sent, at.Equal)
}

// look takes one reading made in world, asked for at asked and answered at answered, and says
// whether presses are being lost.
func (p *presses) look(world int64, payload string, asked, answered time.Time) bool {
	var r struct {
		Seen   *int64 `json:"seen"`
		Last   int64  `json:"last"`
		Away   bool   `json:"away"`
		Framed bool   `json:"framed"`
	}

	if len(payload) > maxFocusPayload || json.Unmarshal([]byte(payload), &r) != nil || r.Seen == nil {
		return false
	}

	switch {
	case world != p.world || r.Framed:
		*p = presses{world: world, seen: *r.Seen, heard: answered}
	case *r.Seen != p.seen:
		// ONLY WHAT WAS SENT BY THEN was seen: a press after it may be one a window took. The browser
		// reads the engine's own clock, and cuts it to the millisecond.
		heard := time.UnixMilli(r.Last + 1)
		if heard.After(answered) {
			heard = answered
		}

		sent := slices.DeleteFunc(p.sent, func(at time.Time) bool { return !at.After(heard) })
		*p = presses{world: world, seen: *r.Seen, heard: heard, sent: sent}
	}

	// KEPT ONCE SEEN: the page has its focus back after a click such a window took (measured
	// 2026-12-22), and still sees none.
	p.away = p.away || r.Away

	return p.away && len(p.sent) > 0 && asked.Sub(p.sent[0]) >= unheardAfter
}

var (
	focusTags  = []string{"input", "textarea", "contenteditable"}
	inputTypes = []string{
		"text", "password", "email", "tel", "url", "number", "search", "date", "datetime-local", "month",
		"time", "week", "color", "checkbox", "radio", "file", "range", "hidden", "submit", "button", "reset",
		"image",
	}
	inputModes = []string{"none", "text", "decimal", "numeric", "tel", "search", "email", "url"}
	// autofillTokens are the HTML standard's autofill detail tokens, without a
	// section-* name, which is the page's own free text.
	autofillTokens = []string{
		"on", "off", "shipping", "billing", "home", "work", "mobile", "fax", "pager", "webauthn",
		"name", "honorific-prefix", "given-name", "additional-name", "family-name", "honorific-suffix",
		"nickname", "username", "new-password", "current-password", "one-time-code", "organization-title",
		"organization", "street-address", "address-line1", "address-line2", "address-line3",
		"address-level4", "address-level3", "address-level2", "address-level1", "country", "country-name",
		"postal-code", "cc-name", "cc-given-name", "cc-additional-name", "cc-family-name", "cc-number",
		"cc-exp", "cc-exp-month", "cc-exp-year", "cc-csc", "cc-type", "transaction-currency",
		"transaction-amount", "language", "bday", "bday-day", "bday-month", "bday-year", "sex", "url",
		"photo", "tel", "tel-country-code", "tel-national", "tel-area-code", "tel-local", "tel-local-prefix",
		"tel-local-suffix", "tel-extension", "email", "impp",
	}
)

// maxFocusPayload bounds what one reading of the focused field may carry.
const maxFocusPayload = 2048

// parseFocus is one reading of the focused field held to the vocabularies.
func parseFocus(payload string) Focus {
	if len(payload) > maxFocusPayload {
		return Focus{}
	}

	var raw struct {
		Tag          string  `json:"tag"`
		Type         string  `json:"type"`
		InputMode    string  `json:"inputmode"`
		Autocomplete string  `json:"autocomplete"`
		Boxes        boxList `json:"boxes"`
	}

	if json.Unmarshal([]byte(payload), &raw) != nil {
		return Focus{}
	}

	tag := strings.ToLower(raw.Tag)
	if !slices.Contains(focusTags, tag) {
		return Focus{}
	}

	f := Focus{Tag: tag, Boxes: raw.Boxes}

	if tag == "input" {
		f.Type = held(strings.ToLower(strings.TrimSpace(raw.Type)), inputTypes)
		if f.Type == "" {
			// AN UNKNOWN TYPE IS A TEXT FIELD, as the HTML standard reads it.
			f.Type = "text"
		}
	}

	f.InputMode = held(strings.ToLower(strings.TrimSpace(raw.InputMode)), inputModes)

	var tokens []string

	for _, t := range strings.Fields(strings.ToLower(raw.Autocomplete)) {
		if slices.Contains(autofillTokens, t) && !slices.Contains(tokens, t) {
			tokens = append(tokens, t)
		}
	}

	f.Autocomplete = strings.Join(tokens, " ")

	return f
}

// held is s when it is one of vocab, and empty otherwise.
func held(s string, vocab []string) string {
	if slices.Contains(vocab, s) {
		return s
	}

	return ""
}
