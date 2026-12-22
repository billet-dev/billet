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
// Beside it, whether the document has lost the browser's focus, whether what is focused is a
// frame, and how many presses the document has seen begin, counted by listeners of the
// engine's own world on the first look (#2452).
const focusExpression = `(() => {
  const heard = globalThis.billetHeard ??= (() => {
    const s = { n: 0 };
    for (const kind of ['pointerdown', 'mousedown', 'touchstart']) {
      addEventListener(kind, (e) => { if (e.isTrusted) s.n++; }, { capture: true, passive: true });
    }
    return s;
  })();
  const at = document.activeElement;
  const presses = {
    seen: heard.n,
    away: !document.hasFocus(),
    framed: !!at && (at.tagName === 'IFRAME' || at.tagName === 'FRAME'),
  };
  let el = document.activeElement;
  for (let i = 0; i < 8 && el; i++) {
    if (el.shadowRoot && el.shadowRoot.activeElement) { el = el.shadowRoot.activeElement; continue; }
    if (el.tagName === 'IFRAME' || el.tagName === 'FRAME') {
      let doc = null;
      try { doc = el.contentDocument; } catch (e) { doc = null; }
      if (doc && doc.activeElement) { el = doc.activeElement; continue; }
    }
    break;
  }
  if (!el || !(el.tagName === 'INPUT' || el.tagName === 'TEXTAREA' || el.isContentEditable)) return JSON.stringify(presses);
  const attr = (name, n) => String(el.getAttribute(name) || '').slice(0, n);
  return JSON.stringify({
    ...presses,
    tag: el.tagName === 'INPUT' || el.tagName === 'TEXTAREA' ? el.tagName.toLowerCase() : 'contenteditable',
    type: el.tagName === 'INPUT' ? (attr('type', 32) || 'text') : '',
    inputmode: attr('inputmode', 32),
    autocomplete: attr('autocomplete', 512),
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
	// Unheard says presses sent to the watched page do not reach it (#2452).
	Unheard bool `json:"unheard,omitempty"`
}

// unheardAfter is how long a press may go unseen by its page before it counts as lost.
const unheardAfter = time.Second

// presses follows whether the presses sent to the watched document reach it (#2452). Some of
// Chrome's own windows (an HTTP sign-in, a payment sheet) take a page's input and are told of by
// no CDP event. NEITHER SIGN IS ENOUGH ALONE: the document also loses focus to a prompt that
// takes nothing (location, notifications), and a press in another origin's frame is never the
// document's to see. So a press is lost when the document lost focus since it last saw one, and
// did not see this one.
type presses struct {
	// world is the one the count was read in, and seen the count.
	world int64
	seen  int64
	away  bool
	// sent is when the first press the document has not seen was sent.
	sent time.Time
}

// look takes one reading made in world, and says whether presses are being lost.
func (p *presses) look(world int64, payload string, now time.Time) bool {
	var r struct {
		Seen   int64 `json:"seen"`
		Away   bool  `json:"away"`
		Framed bool  `json:"framed"`
	}

	if len(payload) > maxFocusPayload || json.Unmarshal([]byte(payload), &r) != nil {
		return false
	}

	if world != p.world || r.Seen != p.seen || r.Framed {
		*p = presses{world: world, seen: r.Seen}
	}

	// KEPT ONCE SEEN: the page has its focus back after a click such a window took (measured
	// 2026-12-22), and still sees none.
	p.away = p.away || r.Away

	return p.away && !p.sent.IsZero() && now.Sub(p.sent) >= unheardAfter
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
		Tag          string `json:"tag"`
		Type         string `json:"type"`
		InputMode    string `json:"inputmode"`
		Autocomplete string `json:"autocomplete"`
	}

	if json.Unmarshal([]byte(payload), &raw) != nil {
		return Focus{}
	}

	tag := strings.ToLower(raw.Tag)
	if !slices.Contains(focusTags, tag) {
		return Focus{}
	}

	f := Focus{Tag: tag}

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
