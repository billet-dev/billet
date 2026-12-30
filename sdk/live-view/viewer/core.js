// The live view's words (#1026, ADR-050): the frames the engine and a viewer exchange
// (ADR-042: a kind byte, a four-byte big-endian length and the payload), where a point
// on the screen is on the page, which field the page has in focus and how a person
// types into it, and why a view ended. Nothing here touches the page or the network,
// so every rule is a unit test; view.js is what draws and listens.
//
// Nothing a person types or a page shows is logged or kept: what is typed is sent as
// one frame and forgotten.

export const SUBPROTOCOL = "billet.live-view.v1";
export const TOKEN_PROTOCOL = "billet.token.";
export const TOKEN_PREFIX = "blv_";

// The frame kinds: from the engine, then from a viewer holding input.
export const KIND = Object.freeze({
  frame: "f",
  focus: "c",
  pages: "t",
  input: "i",
  ended: "e",
  refused: "r",
  select: "s",
  pointer: "p",
  touch: "o",
  key: "k",
  text: "x",
  // The page's script's open dialog, from the engine, and a person's answer to it (#2452).
  dialog: "d",
  answer: "a",
  // How many pictures it has, to an engine whose pictures say that it counts them.
  has: "g",
  // From the edge alone, the first frame of every view: {"records_hosts": bool} (#1587).
  session: "n",
});

// The engine's bounds a viewer is held to: a viewer's frame, the text one insert carries,
// a key's own words, the touch points at once, and a frame's meta.
export const MAX_VIEWER_FRAME = 64 << 10;
export const MAX_INSERT_TEXT = 8192;
export const MAX_KEY_TEXT = 32;
export const MAX_TOUCH_POINTS = 10;
export const MAX_FRAME_META = 4096;

const encoder = new TextEncoder();
const decoder = new TextDecoder("utf-8", { fatal: true });

// encodeFrame is one frame of kind carrying value as JSON, or null when it would pass
// the engine's bound, which the engine would drop.
export function encodeFrame(kind, value) {
  const body = encoder.encode(JSON.stringify(value));
  if (body.length > MAX_VIEWER_FRAME) {
    return null;
  }
  const out = new Uint8Array(5 + body.length);
  out[0] = kind.charCodeAt(0);
  new DataView(out.buffer).setUint32(1, body.length, false);
  out.set(body, 5);
  return out;
}

// decodeFrame reads one message as exactly one frame: its kind and payload, or null for
// anything else, which a viewer drops.
export function decodeFrame(message) {
  const bytes = message instanceof Uint8Array ? message : new Uint8Array(message);
  if (bytes.length < 5) {
    return null;
  }
  const length = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength).getUint32(1, false);
  if (length !== bytes.length - 5) {
    return null;
  }
  return { kind: String.fromCharCode(bytes[0]), payload: bytes.subarray(5) };
}

// readJSON is a payload's JSON, or null for one that is not UTF-8 JSON.
export function readJSON(payload) {
  try {
    return JSON.parse(decoder.decode(payload));
  } catch {
    return null;
  }
}

// decodeScreen splits a screencast frame's payload into its meta and its JPEG, or null.
// The meta names the page and document a person's input must name back, and the page's
// size in CSS pixels the picture maps onto.
export function decodeScreen(payload) {
  if (payload.length < 4) {
    return null;
  }
  const n = new DataView(payload.buffer, payload.byteOffset, payload.byteLength).getUint32(0, false);
  if (n > MAX_FRAME_META || 4 + n > payload.length) {
    return null;
  }
  const meta = readJSON(payload.subarray(4, 4 + n));
  if (!meta || typeof meta.page !== "string" || !Number.isSafeInteger(meta.doc) || meta.doc <= 0 ||
      !(meta.width > 0) || !(meta.height > 0)) {
    return null;
  }
  return { meta, jpeg: payload.subarray(4 + n) };
}

// toPage is where a point on the screen, in client pixels, falls on the page the frame
// shows, in the page's CSS pixels, given where the picture is drawn (rect, as
// getBoundingClientRect answers it, after any zoom); null outside it. BY THE FRAME'S WIDTH
// AND HEIGHT ALONE: an input's coordinates are the viewport's, not the document's, as the
// picture is, so the frame's scroll offsets are not added (measured on Chrome 158 under the
// engine's emulation, which is not a mobile one, so a page's scale is 1 and its visual
// viewport its layout viewport: internal/guestbrowser's
// TestRealChromeMapsAPointOnThePictureOntoThePage, 2026-12-05).
// With clamp, a point outside the picture is taken to its nearest edge, as a press's
// release dragged off the picture is.
export function toPage(meta, rect, clientX, clientY, clamp = false) {
  if (!meta || !(rect.width > 0) || !(rect.height > 0)) {
    return null;
  }
  let fx = (clientX - rect.left) / rect.width;
  let fy = (clientY - rect.top) / rect.height;
  if (!Number.isFinite(fx) || !Number.isFinite(fy)) {
    return null;
  }
  if (clamp) {
    fx = Math.min(1, Math.max(0, fx));
    fy = Math.min(1, Math.max(0, fy));
  } else if (!(fx >= 0 && fx <= 1 && fy >= 0 && fy <= 1)) {
    return null;
  }
  return { x: round2(fx * meta.width), y: round2(fy * meta.height) };
}

function round2(v) {
  return Math.round(v * 100) / 100;
}

// The modifier bits the engine takes, as CDP's Input domain counts them.
export function modifiers(ev) {
  return (ev.altKey ? 1 : 0) | (ev.ctrlKey ? 2 : 0) | (ev.metaKey ? 4 : 0) | (ev.shiftKey ? 8 : 0);
}

// The pointer's buttons, as the engine names them.
const BUTTONS = ["left", "middle", "right", "back", "forward"];

export function buttonName(button) {
  return BUTTONS[button] || "none";
}

// pointerFrame is a mouse event on the page and document the frame showed.
export function pointerFrame(meta, type, at, ev, extra = {}) {
  return encodeFrame(KIND.pointer, {
    page: meta.page,
    doc: meta.doc,
    type,
    x: at.x,
    y: at.y,
    button: extra.button ?? "none",
    buttons: Math.max(0, Math.min(31, ev.buttons | 0)),
    clicks: Math.max(0, Math.min(3, extra.clicks | 0)),
    dx: extra.dx ?? 0,
    dy: extra.dy ?? 0,
    modifiers: modifiers(ev),
  });
}

// touchFrame is a touch on the page and document the frame showed: its points for a
// start or a move, none for an end or a cancel.
export function touchFrame(meta, type, points) {
  const ending = type === "end" || type === "cancel";
  return encodeFrame(KIND.touch, {
    page: meta.page,
    doc: meta.doc,
    type,
    points: ending ? [] : points.slice(0, MAX_TOUCH_POINTS),
    modifiers: 0,
  });
}

// textFrames is text to insert into the page's focused field, as one frame each at most
// MAX_INSERT_TEXT bytes, split on a character boundary.
export function textFrames(meta, text) {
  const out = [];
  let chunk = "";
  let bytes = 0;
  // BY CODE POINT, so no frame ends between a surrogate pair's halves, which would send
  // text that is not UTF-8.
  for (const ch of text) {
    const n = encoder.encode(ch).length;
    if (bytes + n > MAX_INSERT_TEXT) {
      out.push(encodeFrame(KIND.text, { page: meta.page, doc: meta.doc, text: chunk }));
      chunk = "";
      bytes = 0;
    }
    chunk += ch;
    bytes += n;
  }
  if (chunk !== "") {
    out.push(encodeFrame(KIND.text, { page: meta.page, doc: meta.doc, text: chunk }));
  }
  return out;
}

// Typed numbers what a person types and where they chose to type, for an engine that counts it and says so with
// the page's focus: each frame's number (a key's lift its press's own), and whether it is for a field that hides
// it, which the engine writes in one step (#1022). The engine loses all that follows one it lost, until
// they choose again. To an engine that counts nothing each goes as it is.
export class Typed {
  constructor() {
    // heard is the last number the engine was done with as it last read the focus, or null from one that counts
    // none, and lost the last of those that were lost.
    this.heard = null;
    this.lost = 0;
    // chosen is the last choice that reached the page, and entered the last Enter pressed in a field that hides
    // what is typed.
    this.chosen = 0;
    this.entered = 0;
    // last is the last number given, acted that of the last thing that may have moved the focus, and chose that of
    // the last that chose where to type.
    this.last = 0;
    this.acted = 0;
    this.chose = 0;
  }

  // hears takes a focus report, and says whether more was lost than the last one said.
  hears(v) {
    const count = (n) => Number.isSafeInteger(n) && n >= 0;
    const before = this.lost;
    // WHAT COULD NOT BE READ says nothing of how far the engine is.
    if (!v) {
      return false;
    }
    this.heard = count(v.keys) ? v.keys : null;
    const said = (n) => (this.heard !== null && count(n) ? n : 0);
    this.lost = said(v.refused);
    this.chosen = said(v.chosen);
    this.entered = said(v.entered);
    return this.lost > before;
  }

  // asks says whether nothing they type is taken until they choose where, a choice that was lost itself being none.
  asks() {
    return this.lost > 0 && this.lost >= this.chose;
  }

  // hides says whether what the page's field hides may be marked so: only while its word is newer than what may have
  // moved the focus.
  hides(secret) {
    return secret && this.heard !== null && this.heard >= this.acted;
  }

  // number is frames as they go. secret says the page's field in focus hides what is typed, fill that their platform
  // typed them for one that does, acts that they may move the focus, and chooses that they choose where to type.
  number(frames, { secret = false, fill = false, acts = false, chooses = false } = {}) {
    if (this.heard === null) {
      return frames || [];
    }
    const hidden = !chooses && (fill || this.hides(secret));
    const out = [];
    for (const f of frames || []) {
      const { kind, payload } = decodeFrame(f);
      const v = readJSON(payload);
      // A KEY'S LIFT IS ITS PRESS'S; a button's is an act of its own, since a page may do what it asks as it ends.
      if (kind !== KIND.key || v.type !== "up") {
        this.last++;
      }
      out.push(encodeFrame(kind, hidden ? { ...v, n: this.last, hidden } : { ...v, n: this.last }));
    }
    if (acts || chooses) {
      this.acted = this.last;
    }
    if (chooses) {
      this.chose = this.last;
    }
    return out;
  }
}

// Place is where a person types, for the fields whose typing goes in one step: from the moment the page's focus
// comes to one, or something is typed for one, until they press Enter in it or choose another place, they are in it.
// AFTER A FIELD ENDS THE VIEW WAITS for them to choose where to type: one that goes from under them, or whose page
// does, takes nothing more of theirs anywhere until they did.
//
// It draws and sends nothing. Its words are the numbers the viewer gave what a person did (Typed), and the
// engine's of them: the last it was done with, the last choice that reached the page, and the last Enter it
// pressed in such a field. test/place.test.js goes through every order of them within bounds it names.
export class Place {
  constructor() {
    // inside is the document of the field they are in, or "", and gone whether it went from under them.
    this.inside = "";
    this.gone = false;
    // at is the document whose such field the page last said has the focus, or "", and shown the one shown.
    this.at = "";
    this.shown = "";
    // typed is the last thing typed, and asked the last choice or Enter not answered yet, or 0, entry the document
    // the last Enter was sent to.
    this.typed = 0;
    this.asked = 0;
    this.entry = "";
    // The engine's last words of each.
    this.chosen = 0;
    this.entered = 0;
  }

  // types is something typed, hidden saying it is for such a field of the document shown.
  types(n, hidden) {
    this.typed = n;
    if (hidden) {
      this.inside = this.shown;
    }
  }

  // asks is a click, a tap, a Tab or an Enter, whose answer the next reports bring.
  asks(n, enters = false) {
    this.asked = n;
    if (enters) {
      this.entry = this.shown;
    }
  }

  // shows is the document of the newest picture. ONLY A PICTURE THAT LEAVES the document they are in ends it: a
  // report may come before its own picture, and before an older one is drawn.
  shows(doc) {
    this.gone = this.gone || (this.inside !== "" && this.inside === this.shown && this.inside !== doc);
    this.shown = doc;
  }

  // hears takes one report, at being the document whose such field has the focus, or "".
  hears({ done, chosen, entered, at }) {
    const was = this.at;
    this.at = at;
    if (done >= this.asked) {
      this.asked = 0;
    }
    if (chosen > this.chosen && chosen > entered) {
      // THEIR OWN CHOICE: the first report after it says where they are.
      this.gone = false;
      this.inside = at;
    } else if (entered > this.entered) {
      // THEY FINISHED IT. That it still has the focus until the page goes on begins nothing, but typing in it
      // does, once a report covers what was typed: before that none says which field it was for.
      this.gone = false;
      this.inside = at === this.entry && !(this.typed > entered && this.typed <= done) ? "" : at;
    } else if (this.inside !== "") {
      this.gone = this.gone || at !== this.inside;
    } else if (at !== was || (this.typed > this.entered && this.typed <= done)) {
      // A field new to them, or the one they had finished with and type in again.
      this.inside = at;
    }
    this.chosen = Math.max(this.chosen, chosen);
    this.entered = Math.max(this.entered, entered);
  }

  // may says whether what is typed now is to be sent ("yes"), is dropped and said to be ("no"), or is held for
  // the answer to what they did last ("wait").
  may() {
    return !this.gone ? "yes" : this.asked > 0 ? "wait" : "no";
  }
}

// The keys a viewer sends as keys rather than text: what they are to CDP. Enter carries
// its text, so a form submits as it does from a keyboard.
const KEYS = Object.freeze({
  Backspace: { code: "Backspace", keyCode: 8 },
  Tab: { code: "Tab", keyCode: 9 },
  Enter: { code: "Enter", keyCode: 13, text: "\r" },
  Escape: { code: "Escape", keyCode: 27 },
  PageUp: { code: "PageUp", keyCode: 33 },
  PageDown: { code: "PageDown", keyCode: 34 },
  End: { code: "End", keyCode: 35 },
  Home: { code: "Home", keyCode: 36 },
  ArrowLeft: { code: "ArrowLeft", keyCode: 37 },
  ArrowUp: { code: "ArrowUp", keyCode: 38 },
  ArrowRight: { code: "ArrowRight", keyCode: 39 },
  ArrowDown: { code: "ArrowDown", keyCode: 40 },
  Delete: { code: "Delete", keyCode: 46 },
});

// keyPress is a named key pressed and let go, as two frames, or null for a key the
// viewer does not send as a key.
export function keyPress(meta, key, mods = 0) {
  const k = KEYS[key];
  if (!k) {
    return null;
  }
  const base = { page: meta.page, doc: meta.doc, key, code: k.code, key_code: k.keyCode, location: 0, modifiers: mods };
  // A KEY THAT TYPES (Enter) TYPES WITH SHIFT TOO, as a form submits on Shift+Enter; with
  // any other modifier it is the key alone.
  const down = k.text && (mods & ~8) === 0 ? { ...base, type: "down", text: k.text } : { ...base, type: "raw" };
  return [encodeFrame(KIND.key, down), encodeFrame(KIND.key, { ...base, type: "up" })];
}

// keyFromEvent is a desktop keyboard's key as the frames it becomes: a named key as a
// key; a character typed with Control or Meta (a shortcut, select-all or copy) as the
// key itself, by its code; and a plain character as text, which is what insertText
// types. null is a key nothing is sent for, and paste is the paste event's, not a key's.
export function keyFromEvent(meta, ev) {
  if (ev.isComposing) {
    return null;
  }
  const mods = modifiers(ev);
  if (KEYS[ev.key]) {
    return keyPress(meta, ev.key, mods);
  }
  if (typeof ev.key !== "string" || [...ev.key].length !== 1) {
    return null;
  }
  // ALTGR TYPES A CHARACTER: by the AltGraph state where the browser reports it, and
  // otherwise, Control and Alt together making a character that is no letter of any
  // script (@, €, {): a Control-Alt shortcut is of a letter, whatever the layout.
  const altGr = (typeof ev.getModifierState === "function" && ev.getModifierState("AltGraph")) ||
    (ev.ctrlKey && ev.altKey && !ev.metaKey && !/\p{L}/u.test(ev.key));
  if (altGr) {
    return textFrames(meta, ev.key);
  }
  if (ev.ctrlKey || ev.metaKey) {
    // PASTE IS THE PASTE EVENT'S, as the browser decides it: Control or Meta and the key
    // that types v (Dvorak's and Workman's v sit elsewhere), or the key at V's place where
    // the layout types no Latin letter there (Cyrillic); never with Alt, a shortcut.
    if (!ev.altKey && (ev.key.toLowerCase() === "v" || (ev.code === "KeyV" && !/^[a-z]$/i.test(ev.key)))) {
      return null;
    }
    // THE VIRTUAL KEY OF THE LETTER THE LAYOUT TYPES, as a page's shortcut reads keyCode
    // (Dvorak's c sits on KeyV and is c); a key that types no Latin letter goes by its place.
    const keyCode = /^[a-z]$/i.test(ev.key) ? ev.key.toUpperCase().charCodeAt(0)
      : /^Key[A-Z]$/.test(ev.code || "") ? ev.code.charCodeAt(3) : 0;
    if (keyCode === 0 || ev.key.length > MAX_KEY_TEXT) {
      return null;
    }
    const base = { page: meta.page, doc: meta.doc, key: ev.key, code: ev.code, key_code: keyCode, location: 0,
      modifiers: mods };
    return [encodeFrame(KIND.key, { ...base, type: "raw" }), encodeFrame(KIND.key, { ...base, type: "up" })];
  }
  return textFrames(meta, ev.key);
}

// The input types the mirrored field takes as they are: the rest of the page's types
// are text to type (a date typed as the page reads it), or nothing typed at all (a
// checkbox, a button, a file).
const MIRRORED_TYPES = new Set(["text", "password", "email", "tel", "url", "search"]);
const TYPED_AS_TEXT = new Set(["date", "datetime-local", "month", "time", "week"]);

// mirrorFor is the native field a viewer shows for the page's focused field (#1026):
// its element and type, inputmode and autocomplete (each already held by the engine to
// a closed vocabulary), and the words that label it; null when nothing typed is focused.
// INPUT_MODES and AUTOFILL are the inputmode values and autocomplete tokens a mirrored
// field takes, the engine's own vocabulary held again here, since the engine runs in the
// guest; webauthn is not among them, as no passkey belongs to the control plane's origin.
const INPUT_MODES = new Set(["none", "text", "decimal", "numeric", "tel", "search", "email", "url"]);
const AUTOFILL = new Set(["on", "off", "shipping", "billing", "home", "work", "mobile", "fax", "pager",
  "name", "honorific-prefix", "given-name", "additional-name", "family-name", "honorific-suffix",
  "nickname", "username", "new-password", "current-password", "one-time-code", "organization-title",
  "organization", "street-address", "address-line1", "address-line2", "address-line3",
  "address-level4", "address-level3", "address-level2", "address-level1", "country", "country-name",
  "postal-code", "cc-name", "cc-given-name", "cc-additional-name", "cc-family-name", "cc-number",
  "cc-exp", "cc-exp-month", "cc-exp-year", "cc-csc", "cc-type", "transaction-currency",
  "transaction-amount", "language", "bday", "bday-day", "bday-month", "bday-year", "sex", "url",
  "photo", "tel", "tel-country-code", "tel-national", "tel-area-code", "tel-local", "tel-local-prefix",
  "tel-local-suffix", "tel-extension", "email", "impp"]);

export function mirrorFor(focus) {
  if (!focus || typeof focus.tag !== "string") {
    return null;
  }
  const inputmode = typeof focus.inputmode === "string" && INPUT_MODES.has(focus.inputmode) ? focus.inputmode : "";
  const autocomplete = typeof focus.autocomplete === "string" && focus.autocomplete.length <= 512
    ? focus.autocomplete.split(" ").filter((t) => AUTOFILL.has(t)).join(" ") : "";
  if (focus.tag === "textarea" || focus.tag === "contenteditable") {
    return { element: "textarea", type: "", inputmode, autocomplete, label: "Type into the page's text area" };
  }
  if (focus.tag !== "input") {
    return null;
  }
  let type = focus.type || "text";
  let mode = inputmode;
  let label = "";
  if (type === "number") {
    // A NUMBER IS TYPED IN A TEXT FIELD WITH A NUMBER KEYBOARD: a native number field
    // empties any value that is not a number, the mirror's one character among them.
    type = "text";
    mode = inputmode || "decimal";
    label = "Type into the page's number field";
  } else if (TYPED_AS_TEXT.has(type)) {
    type = "text";
  } else if (!MIRRORED_TYPES.has(type)) {
    return null;
  }
  const words = {
    password: "Type the page's password",
    email: "Type into the page's email field",
    tel: "Type into the page's phone field",
    url: "Type into the page's address field",
    search: "Type into the page's search field",
  };
  return { element: "input", type, inputmode: mode, autocomplete,
    label: label || words[type] || "Type into the page's field" };
}

// SENTINEL is what the mirrored field holds while a person is not typing: one character
// a Backspace can take, since a phone's keyboard sends nothing for a Backspace in an
// empty field.
export const SENTINEL = "​";

// CLICK_GAP and CLICK_SLOP are how near in time (milliseconds) and place (CSS pixels)
// a press must be to the last one to count as its next click.
export const CLICK_GAP = 500;
export const CLICK_SLOP = 4;

// Clicks counts a press's clicks, one to three, as a platform counts a double or triple
// click: a press of the same button on the same document near in time and place to the
// last one counts on from it, any other press counts one, and reset (a press cancelled,
// a document left, input lost) starts again. A pointer event's own detail is always 0.
export class Clicks {
  constructor() {
    this.last = null;
  }

  press(button, x, y, now, doc) {
    const l = this.last;
    const same = !!l && !!doc && l.page === doc.page && l.doc === doc.doc;
    const count = same && l.button === button && now - l.at <= CLICK_GAP &&
      Math.abs(x - l.x) <= CLICK_SLOP && Math.abs(y - l.y) <= CLICK_SLOP ? (l.count % 3) + 1 : 1;
    this.last = { button, x, y, at: now, count, page: doc ? doc.page : "", doc: doc ? doc.doc : 0 };
    return count;
  }

  reset() {
    this.last = null;
  }
}

// COMMIT_WAIT is how long after a composition's end its trailing commit is waited for,
// in milliseconds, unless the person types a key first.
export const COMMIT_WAIT = 1000;

// withoutSentinel is value without the mirrored field's own character at either end.
function withoutSentinel(value) {
  if (value.startsWith(SENTINEL)) {
    return value.slice(SENTINEL.length);
  }
  return value.endsWith(SENTINEL) ? value.slice(0, -SENTINEL.length) : value;
}

// Mirror is the mirrored field's state machine: it is given the field's value after
// each input event and whether an IME composition is under way, and says what to send
// (text, or a Backspace) and what the field holds afterwards. Nothing typed stays in it.
export class Mirror {
  constructor() {
    this.composing = false;
    this.discarding = "";
    this.commit = "";
    this.endedAt = 0;
    this.discarded = false;
  }

  // compositionStart begins a composition: nothing is sent until it ends.
  compositionStart() {
    // A NEW COMPOSITION ends any wait for the last one's commit, and forgets it.
    this.endWait();
    this.composing = true;
  }

  // discard drops the composition under way when the field it was begun for changed: its
  // updates, its end and the one input that commits it after its end send nothing.
  discard() {
    this.discarding = "composing";
  }

  // settle ends the wait for a composition's trailing commit (the person typed a key of
  // their own), so the next thing typed is theirs.
  settle() {
    if (this.discarding === "ended") {
      this.endWait();
    }
  }

  // endWait ends the wait for a commit, and forgets what it was waiting for.
  endWait() {
    this.discarding = "";
    this.commit = "";
    this.endedAt = 0;
    this.discarded = false;
  }

  // settleAfter ends that wait once COMMIT_WAIT has passed since the composition ended, at
  // now: a timer armed for an earlier composition never ends a later one's.
  settleAfter(now) {
    if (this.discarding === "ended" && now - this.endedAt >= COMMIT_WAIT) {
      this.endWait();
    }
  }

  // compositionEnd ends one at now; the value is then read as any input's.
  compositionEnd(value, now = 0) {
    if (this.discarding) {
      this.composing = false;
      this.waitForCommit("", now, true);
      return { send: null, backspace: false, reset: true };
    }
    // A COMPOSITION THIS MIRROR NEVER SAW BEGIN (one begun for a field since changed) ends
    // with nothing sent, and the field reset.
    if (!this.composing) {
      return { send: null, backspace: false, reset: true };
    }
    this.composing = false;
    const step = this.input(value, false);
    // ONE SEND A COMPOSITION: the commit a browser may still write after its end (Safari's
    // order) is the same text again, and is dropped as a discarded one's is.
    this.waitForCommit(step.send || "", now, false);
    return step;
  }

  // waitForCommit drops the one edit after a composition's end that is its commit, until
  // the person's next key or COMMIT_WAIT: for a composition sent, an edit repeating what
  // it sent; for one discarded (whose text the field never kept), the first edit at all.
  waitForCommit(text, now, discarded) {
    this.discarding = "ended";
    this.commit = text;
    this.endedAt = now;
    this.discarded = discarded;
  }

  // repeatsCommit says an edit carrying text is a composition's trailing commit, which is
  // dropped; any other ends the wait for one. While a discarded composition runs, every
  // edit is its own.
  repeatsCommit(text) {
    if (this.discarding === "composing") {
      return true;
    }
    if (this.discarding === "ended") {
      // AN EDIT THAT INSERTS NO TEXT (a paste, a deletion: text null) is the person's on
      // every path, after a composition sent or discarded alike.
      const repeat = typeof text === "string" && (this.discarded || text === this.commit);
      this.endWait();
      return repeat;
    }
    return false;
  }

  // input is the field's value after an input event. While a composition runs, the
  // field keeps what the keyboard is composing and nothing is sent.
  input(value, isComposing, inputType = "") {
    // WHAT A DISCARDED COMPOSITION STILL WRITES is dropped while it runs; after a
    // composition's end, the one input repeating what it composed is dropped, and any other
    // is the person's.
    if (this.discarding === "composing" || (this.discarding === "ended" && isComposing)) {
      return { send: null, backspace: false, reset: true };
    }
    // THE FIELD HOLDING ITS OWN CHARACTER ALONE says nothing yet; the wait goes on. An edit
    // a browser names as a paste or a replacement is the person's, and ends the wait.
    if (this.discarding === "ended" && value !== SENTINEL) {
      const named = inputType !== "" && !/^insert(Text|CompositionText|FromComposition)$/.test(inputType);
      if (named) {
        this.endWait();
      } else if (this.repeatsCommit(withoutSentinel(value))) {
        return { send: null, backspace: false, reset: true };
      }
    }
    if (this.composing || isComposing) {
      return { send: null, backspace: false, reset: false };
    }
    if (value === SENTINEL) {
      return { send: null, backspace: false, reset: false };
    }
    if (value === "") {
      return { send: null, backspace: true, reset: true };
    }
    // ONLY THE FIELD'S OWN CHARACTER IS DROPPED: what was typed or pasted went in before
    // it or after it, wherever the caret was, so it is at one end; one pasted is the
    // person's.
    let text = value;
    if (text.startsWith(SENTINEL)) {
      text = text.slice(SENTINEL.length);
    } else if (text.endsWith(SENTINEL)) {
      text = text.slice(0, -SENTINEL.length);
    }
    return { send: text === "" ? null : text, backspace: false, reset: true };
  }
}

// pinchZoom is the picture's zoom during a pinch: from start, the zoom when it began,
// with the picture's untransformed centre, the fingers' middle and their distance then,
// to their middle and distance now, keeping the point that was under the middle under it.
// The picture is scaled about its centre, at least once and at most four times.
export function pinchZoom(start, centre, mid0, dist0, mid, dist) {
  const scale = Math.max(1, Math.min(4, start.scale * (dist / dist0)));
  const k = scale / start.scale;
  return {
    scale,
    x: mid.x - centre.x - k * (mid0.x - centre.x - start.x),
    y: mid.y - centre.y - k * (mid0.y - centre.y - start.y),
  };
}

// Arm is the mirrored field's authority (#1026, ADR-050): a person's tap arms it for one
// page and document, WAITING until the page names the field the tap focused, then
// CONFIRMED for that field's kind (what the platform would offer to fill in it). The
// page's focus leaving every field ends a confirmed arm, and so does its focus moving to
// a field of another kind once the tap's own time has passed (a report a moment stale may
// name the field before); a waiting arm no field takes ends at its time. So a page can
// never raise a field, a password's or an address's, but under the person's own tap on
// it. Each method takes the time, so a test steers the clock.
export class Arm {
  constructor(wait) {
    this.wait = wait;
    this.state = null;
  }

  // tap arms it for doc ({page, doc}) at now. current is the kind of the field the page
  // already has in focus, or "": the page reports its focus only when it changes, so a
  // tap on a field already focused (an autofocused one, or the field tapped again) brings
  // no report, and is confirmed for that field at once; a tap that moves the focus is
  // still answered within the tap's own time.
  // after is the tap's place among the touches ended on this view, which a report's count
  // reaches once it is newer than the tap (#1347); null for a press of the keyboard button,
  // which is on no place of the picture and is ended by no report that nothing is focused.
  tap(doc, now, current = "", after = null) {
    this.state = { page: doc.page, doc: doc.doc, at: now, phase: current ? "confirmed" : "waiting", kind: current, after,
      first: after, judged: false };
  }

  // holds says it is armed for doc.
  holds(doc) {
    return !!this.state && !!doc && this.state.page === doc.page && this.state.doc === doc.doc;
  }

  // focus is the page's report of the field it has in focus, by its kind ("" for none),
  // on doc at now: "show" to mirror it, "end" to end the arm, or "" for nothing. word is
  // what an engine that counts touches says besides (#1347), null from one before it:
  // touches, how many had ended and settled when the focus was read; dropped, the last of them
  // the page never had the end of (#2504), 0 for none; inside, whether the
  // tap landed on the field or its label; and fills, whether the platform would fill it.
  // A TAP IS JUDGED BY THE FIRST REPORT NEWER THAN IT, and by none before: where a field was
  // then may be scrolled away. The field the tap landed on is shown, and any other but one
  // the platform would fill; nothing focused ends it at once. Once judged, a field of the
  // same kind stays, wherever it is: it may move, and a code typed one box at a time goes
  // from field to field; one of another kind the platform would fill ends it, though it
  // takes the first one's place.
  focus(kind, doc, now, word = null) {
    const s = this.state;
    // THE PAGE NEVER HAD THE TAP, or had a later touch dropped before it was answered: whatever is
    // focused is no answer to it, in any document, since the count is this view's and not a document's.
    if (s && word && s.after !== null && !s.judged && word.touches >= s.first && word.dropped >= s.first) {
      this.state = null;
      return "end";
    }
    if (!s || !this.holds(doc)) {
      return "";
    }
    // A WAITING ARM PAST ITS TIME is over, whether or not its timer has run yet.
    if (s.phase === "waiting" && now - s.at >= this.wait) {
      this.state = null;
      return "end";
    }
    if (word && s.after !== null && word.touches < s.after) {
      return "";
    }
    if (kind === "") {
      if (s.phase === "confirmed") {
        this.state = null;
        return "end";
      }
      if (word && s.after !== null) {
        this.state = null;
        return "end";
      }
      return "";
    }
    if (s.phase === "confirmed" && kind !== s.kind && now - s.at >= this.wait) {
      this.state = null;
      return "end";
    }
    // A PASSWORD'S FIELD ends with its kind, however soon.
    if (word && s.judged && s.secret && kind !== s.kind) {
      this.state = null;
      return "end";
    }
    const same = s.phase === "confirmed" && kind === s.kind && (s.judged || s.after === null);
    if (word && word.fills && !same && (s.judged || !word.inside)) {
      this.state = null;
      return "end";
    }
    s.judged = true;
    s.secret = !!word && word.secret;
    s.phase = "confirmed";
    s.kind = kind;
    return "show";
  }

  // asks says the tap waits for the answer of an engine that counts touches.
  asks() {
    return !!this.state && this.state.after !== null && !this.state.judged;
  }

  // again has the tap wait for the answer to a later touch too, the after'th; its own place stays first.
  again(after) {
    if (this.asks()) {
      this.state.after = after;
    }
  }

  // expire ends a waiting arm whose time has passed at now: "end", or "".
  expire(now) {
    const s = this.state;
    if (s && s.phase === "waiting" && now - s.at >= this.wait) {
      this.state = null;
      return "end";
    }
    return "";
  }

  end() {
    this.state = null;
  }
}

// TAP_SLOP is how far outside a field, in the page's CSS pixels, a tap still lands on it.
export const TAP_SLOP = 8;

// tapInside says a tap at ({x, y}, in the page's viewport) landed in one of boxes, a focus
// report's [left, top, width, height] of the field and its labels. No boxes is no field there.
export function tapInside(at, boxes) {
  if (!at || !Array.isArray(boxes)) {
    return false;
  }
  return boxes.slice(0, 4).some((b) => Array.isArray(b) && b.length === 4 && b.every(Number.isFinite) &&
    b[2] > 0 && b[3] > 0 && at.x >= b[0] - TAP_SLOP && at.x <= b[0] + b[2] + TAP_SLOP &&
    at.y >= b[1] - TAP_SLOP && at.y <= b[1] + b[3] + TAP_SLOP);
}

// FIELD_WIDTH and FIELD_HEIGHT are the least a field may be on the screen, in CSS pixels, to have ours
// laid over it: one smaller (a page's hidden one) could not be pressed.
export const FIELD_WIDTH = 16;
export const FIELD_HEIGHT = 10;

// toScreen is where a rectangle of the page ([left, top, width, height] in its viewport) is on the
// screen, given where the picture is drawn (rect): the part of it in the picture, or null for one that
// is not in it, or too small to press.
export function toScreen(meta, rect, box) {
  if (!meta || !(rect.width > 0) || !(rect.height > 0) || !Array.isArray(box) || box.length !== 4 ||
      !box.every(Number.isFinite) || !(box[2] > 0) || !(box[3] > 0)) {
    return null;
  }
  const x = (v) => rect.left + (Math.min(meta.width, Math.max(0, v)) / meta.width) * rect.width;
  const y = (v) => rect.top + (Math.min(meta.height, Math.max(0, v)) / meta.height) * rect.height;
  const at = { left: x(box[0]), top: y(box[1]), width: 0, height: 0 };
  at.width = x(box[0] + box[2]) - at.left;
  at.height = y(box[1] + box[3]) - at.top;
  return at.width >= FIELD_WIDTH && at.height >= FIELD_HEIGHT ? at : null;
}

// SLIDE_GAP is the room left between the field typed into and the keyboard, in CSS pixels.
export const SLIDE_GAP = 16;

// slideFor is how far to move the picture down (up, below zero) for what is typed into (band) to be in
// what of the view is seen above the keyboard (seen), each a top and a bottom on the screen as the
// picture now lies: the least that does it, and none that leaves an edge of the picture inside seen
// where it could cover it.
export function slideFor(picture, band, seen) {
  let by = Math.min(0, seen.bottom - SLIDE_GAP - band.bottom);
  // ITS TOP FIRST, where all of it cannot be seen.
  if (band.top + by < seen.top + SLIDE_GAP) {
    by = seen.top + SLIDE_GAP - band.top;
  }
  return slideWithin(picture, by, seen);
}

// slideWithin is by, held so that no edge of the picture is left inside seen where it could cover it.
export function slideWithin(picture, by, seen) {
  const low = seen.bottom - picture.bottom;
  const high = seen.top - picture.top;
  return Math.max(Math.min(low, high), Math.min(Math.max(low, high), by));
}

// replacesField says the field the person's tap focused is replaced by a new one, rather than changed in
// place, as the page names what it focused: iOS offers to fill a password only for a field that was a
// password's when it took the focus (measured on iOS 27.2, 2026-12-24), and a React Native WebView on
// Android raises no keyboard for the first field focused in it, but does for the next (measured on Android 16's
// WebView 133, 2026-12-24). So for a field the platform would fill, and for any while no keyboard is up (keys,
// which a web page's frame is never told, and says yes).
// ONLY UNDER THE TAP ITSELF, as the page's own word says (inside, #1347), so none is made that no tap asked
// for; and never while the person composes in it, which would end what they are composing. An Android emulator
// loses the first key pressed soon after a tap on another field, as its keyboard follows, whether the field is
// then made anew or not (11 of 30 and 10 of 30, 2026-12-27).
export function replacesField({ provisional, focused, composing, inside, keys }, want) {
  return provisional && focused && !composing && inside && !!want && (fillsField(want) || !keys);
}

// fillsField says the platform would offer to fill a mirrored field of want: a password's, or
// one whose autocomplete names what it holds.
export function fillsField(want) {
  return !!want && (want.type === "password" ||
    (want.autocomplete || "").split(" ").some((t) => t !== "" && t !== "on" && t !== "off"));
}

// kindOf is a mirrored field's kind: what the platform would offer to fill in it.
export function kindOf(want) {
  return want ? `${want.element}:${want.type}:${want.autocomplete}` : "";
}

// DISPLAY_WAIT is how long a view that connected may show no picture of a page there
// is before it ends as no-picture, in milliseconds (#1332): a decode that fails on every
// frame, or an engine that sends none, would otherwise leave its embedder told it
// connected and never that it ended. It holds the engine's start of its screencast on its
// third attempt, about 73 seconds: the first attempt's three calls (stopping the last
// page's cast, bringing this page to the front, starting its cast), each retry's two, each
// call bounded at ten seconds, and the one and two seconds' waits between
// (internal/guestbrowser/live.go). A cast that fails a third time is a browser unwell.
export const DISPLAY_WAIT = 90000;

// DECODE_GRACE is how long, once a wait, a frame being decoded as it ends is given.
export const DECODE_GRACE = 1000;

// Display is whether a view has shown the page since it connected. Its wait runs only
// while the browser has a page and the view's own page is visible (a view whose pages
// were all closed waits for the next as it always did, and a page in the background may
// have its script frozen or throttled, so its frames may not come or be decoded),
// starting again when both hold; drawn ends it for good. Each method takes the
// time, so a test steers the clock.
export class Display {
  constructor(wait = DISPLAY_WAIT) {
    this.wait = wait;
    this.since = null;
    this.shown = false;
    this.open = false;
    this.paged = true;
    this.seen = true;
    this.asked = false;
    this.graceUntil = null;
  }

  connected(now) {
    this.open = true;
    this.restart(now);
  }

  // starting is a session whose browser does not run yet (#2453): there is no page to show, and
  // connected starts the wait once it does.
  starting() {
    this.open = false;
    this.since = null;
    this.graceUntil = null;
  }

  // pages is the count of pages a list names, at now: none pauses the wait, and the
  // first after none starts it again.
  pages(count, now) {
    const was = this.paged;
    this.paged = count > 0;
    if (!this.paged) {
      this.since = null;
    } else if (!was) {
      this.restart(now);
    }
  }

  // asking is whether the page has a dialog open, at now: its script waits on the answer and
  // may draw nothing, so the wait pauses, and once it is answered starts again.
  asking(open, now) {
    const was = this.asked;
    this.asked = open;
    if (open) {
      this.since = null;
    } else if (was) {
      this.restart(now);
    }
  }

  // visible is whether the view's own page is shown, at now: hidden pauses the wait, and
  // shown again starts it again.
  visible(shown, now) {
    const was = this.seen;
    this.seen = shown;
    if (!shown) {
      this.since = null;
    } else if (!was) {
      this.restart(now);
    }
  }

  restart(now) {
    if (this.open && !this.shown && this.paged && this.seen && !this.asked) {
      this.since = now;
      this.graceUntil = null;
    }
  }

  drawn() {
    this.shown = true;
  }

  // check says at now what the view does: "done" once a picture was shown, "paused" while
  // its wait does not run (asked again when it does), "end" once its wait has passed with
  // none shown, and "wait" otherwise, with in how many milliseconds to ask again. A frame
  // being decoded as the wait ends is given DECODE_GRACE from then, once: a decode that
  // never settles ends the view all the same.
  check(now, decoding) {
    if (this.shown) {
      return { step: "done", after: 0 };
    }
    if (this.since === null) {
      return { step: "paused", after: 0 };
    }
    const left = this.wait - (now - this.since);
    if (left > 0) {
      return { step: "wait", after: left };
    }
    if (decoding && this.graceUntil === null) {
      this.graceUntil = now + DECODE_GRACE;
    }
    if (this.graceUntil !== null && this.graceUntil > now) {
      return { step: "wait", after: this.graceUntil - now };
    }
    return { step: "end", after: 0 };
  }
}

// keepsField says the mirrored field of element, in role (focused or not), is kept for a
// page's field want (as mirrorFor answers it), rather than made anew: one of the same
// element, or an input the person's tap focused taking a text area's role (#1332), since a
// field made outside the gesture does not raise a phone's keyboard. Never the other way: a
// field the page names as an input (a password's, an email's) is made as one, for what the
// platform offers to fill in it; AND AN INPUT IN A TEXT AREA'S ROLE becomes in place only a
// plain text field, never one the platform fills, as a text area never did.
export function keepsField(element, role, focused, want) {
  if (element === "input" && role === "textarea" && want.element === "input") {
    return want.type === "text" && !want.autocomplete;
  }
  return element === want.element || (focused && element === "input" && want.element === "textarea");
}

// fieldTypeFor is the type of a mirrored field of tag (its element, upper case as the DOM names
// it) for want: an input taking a text area's role is a plain text field; anything but an
// input has none.
export function fieldTypeFor(tag, want) {
  if (tag !== "INPUT") {
    return "";
  }
  return want.element === "input" ? want.type : "text";
}

// autocompleteFor is the autocomplete a mirrored field of tag carries for want: the page's own,
// but none on an input taking a text area's role, which a text area is not offered either.
export function autocompleteFor(tag, want) {
  if (tag === "INPUT" && want.element === "textarea") {
    return "off";
  }
  return want.autocomplete || "off";
}

// keepsComposition says a composition under way in a kept field goes on into the page's
// field of want: only in the field a tap made for no field yet named (provisional),
// focused, taking a text area's role, since it is the field the person began on. A field
// shaped for another of the page's fields drops it, so what was composed for one field
// never reaches another.
export function keepsComposition(provisional, focused, element, want) {
  return provisional && focused && element === "input" && want === "textarea";
}

// enterTypesNewLine says Enter in a field of role types a new line into the page's, rather than
// pressing Enter there: a text area's, whatever element mirrors it.
export function enterTypesNewLine(role) {
  return role === "textarea";
}

// OPEN is the one message a framed viewer takes its token from.
export const OPEN = "billet.live-view.open";

// openFromPort is the token a message on the viewer's own port carries, or null: only
// the party the port was given to (whoever framed this document when it said ready) can
// send on it, and only the first token is taken.
export function openFromPort(ev, taken) {
  const d = ev && ev.data;
  if (taken || !d || d.type !== OPEN || !validToken(d.token)) {
    return null;
  }
  return d.token;
}

// How a view ended, in words a person reads, from the close the edge sent (#1022's
// codes) or none.
export function endedWords(code, opened) {
  switch (code) {
    case 4401:
      return { why: "revoked", words: "This view's access has ended." };
    case 4409:
      return { why: "session-ended", words: "The browser session has ended." };
    case 4502:
      return { why: "engine-lost", words: "The connection to the browser was lost." };
    case 1001:
      return { why: "restarting", words: "The service is restarting. Try again in a moment." };
    case 1000:
      return { why: "closed", words: "The view has closed." };
    default:
      return opened
        ? { why: "lost", words: "The connection was lost." }
        : { why: "unavailable", words: "This view could not be opened. Its link may have expired." };
  }
}

// sessionFromPath is the session a viewer page's path names, or null.
export function sessionFromPath(path) {
  const m = /^\/browser\/sessions\/([0-9a-f]{32})\/live$/.exec(path);
  return m ? m[1] : null;
}

// viewSocketURL is the session's view, a WebSocket on the page's own origin.
export function viewSocketURL(location, session) {
  const scheme = location.protocol === "https:" ? "wss:" : "ws:";
  return `${scheme}//${location.host}/api/v1/browser/sessions/${session}/view`;
}

// validToken says token is a whole live-view token: its prefix and 43 characters of
// the URL-safe alphabet, which the edge alone judges.
export function validToken(token) {
  return typeof token === "string" && /^blv_[A-Za-z0-9_-]{43}$/.test(token);
}

// MAX_SIGN_IN is how many bytes of a user name, and of a password, the engine takes.
const MAX_SIGN_IN = 2048;

// The dialogs a page's script opens (#2452): what each asks, and what its answers are called.
const DIALOGS = Object.freeze({
  alert: { ok: "OK", cancel: "" },
  confirm: { ok: "OK", cancel: "Cancel" },
  prompt: { ok: "OK", cancel: "Cancel" },
  beforeunload: { ok: "Leave", cancel: "Stay" },
  // A site's own HTTP sign-in, which is no script's: the engine takes it from Chrome.
  signin: { ok: "Sign in", cancel: "Cancel" },
  // Chrome's own choice of an account to sign in with, and a provider's refusal of the one chosen.
  accounts: { ok: "", cancel: "Cancel" },
  accounterror: { ok: "OK", cancel: "" },
});

// readDialog is the dialog a report says the page has open, as it is shown, or null for none or
// one that cannot be read. Its message and its text are the page's own words; who says them is the
// page's host, so a page cannot speak as the view.
export function readDialog(v) {
  const d = v && v.dialog;
  if (!d || typeof d.page !== "string" || d.page === "" || !Number.isSafeInteger(d.id) || d.id <= 0 ||
    !Object.hasOwn(DIALOGS, d.type)) {
    return null;
  }
  let host = "";
  try {
    host = new URL(d.url).host;
  } catch {
    // a page with no address is said as one
  }
  let from = `${host || "This page"} says`;
  let message = String(d.message ?? "");
  if (d.type === "beforeunload") {
    from = "Leave this page?";
    message = `Changes you made${host ? ` on ${host}` : ""} may not be saved.`;
  } else if (d.type === "signin") {
    // NAMED BY ITS HOST AND NOTHING THE SITE WROTE; one with no host is no site to give a password to.
    if (!host) {
      return null;
    }
    from = `Sign in to ${host}`;
    message = [
      d.stopped === true
        ? "The last sign-in was stopped, and its password was not given to the site: billet could not check in time that this view still has access. You can try again."
        : d.again === true ? "The site did not accept that user name and password." : "This site asks for a user name and password.",
      /^http:/i.test(d.url) ? "Your connection to this site is not private." : "",
    ].filter(Boolean).join(" ");
  }
  const accounts = d.type === "accounts" ? readAccounts(d.accounts) : [];
  if (d.type === "accounts") {
    from = "Choose an account";
    // WHAT CHOOSING A NEW ONE GIVES AWAY is said before it is chosen, as Chrome's own window says it.
    const by = [...new Set(accounts.filter((a) => a.fresh).map((a) => a.provider))].join(", ");
    message += by ? `\n\nWith an account you have not used here before, ${by} shares your name, email address and profile picture with this site.` : "";
    if (accounts.length === 0) {
      message += "\n\nNone of the accounts can be shown here.";
    }
  } else if (d.type === "accounterror") {
    from = "The sign-in did not work";
  }
  return {
    page: d.page,
    id: d.id,
    type: d.type,
    accounts,
    from,
    message,
    text: d.type === "prompt" ? String(d.text ?? "") : null,
    signin: d.type === "signin",
    ...DIALOGS[d.type],
  };
}

// readAccounts are the accounts a report offers, each by its place among Chrome's.
function readAccounts(v) {
  return (Array.isArray(v) ? v : []).filter((a) => a && Number.isSafeInteger(a.at) && a.at >= 0).map((a) => {
    const name = String(a.name ?? "");
    const email = String(a.email ?? "");
    return { at: a.at, name: name || email || `Account ${a.at + 1}`, email: name ? email : "", provider: String(a.provider ?? ""),
      fresh: a.new === true };
  });
}

// signInTooLong says whether a user name or a password is more than an answer carries.
export const signInTooLong = (v) => encoder.encode(v).length > MAX_SIGN_IN;

// answerFrame is a person's answer to dialog, or null for one too long to send.
export function answerFrame(dialog, accept, text, user = "", password = "", account = null) {
  if (account !== null) {
    return encodeFrame(KIND.answer, { page: dialog.page, id: dialog.id, accept, text: "", account });
  }
  if (dialog.signin) {
    const given = accept ? { user, password } : { user: "", password: "" };
    if (Object.values(given).some(signInTooLong)) {
      return null;
    }
    return encodeFrame(KIND.answer, { page: dialog.page, id: dialog.id, accept, text: "", ...given });
  }
  const typed = accept && dialog.text !== null ? text : "";
  if (encoder.encode(typed).length > MAX_INSERT_TEXT) {
    return null;
  }
  return encodeFrame(KIND.answer, { page: dialog.page, id: dialog.id, accept, text: typed });
}
