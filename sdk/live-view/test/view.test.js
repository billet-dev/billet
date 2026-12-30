// The viewer's LiveView, driven without a browser (#1332): a document, a WebSocket, a
// decoder and a clock of the test's own, so what view.js does with core's decisions is
// held, not only the decisions.
import { test, beforeEach, afterEach, mock } from "node:test";
import assert from "node:assert/strict";

import { DECODE_GRACE, DISPLAY_WAIT, KIND, Place, SENTINEL, decodeFrame, encodeFrame, mirrorFor, readJSON, textFrames } from "../viewer/core.js";
import { LiveView } from "../viewer/view.js";

let now = 0;
let doc;
let decode;
let realPerformance;
// watched is what each view would have told of its being hidden or shown.
let watched = [];
let realWebSocket;
let decodes;

class Classes {
  constructor() {
    this.set = new Set();
  }
  add(...c) {
    c.forEach((x) => this.set.add(x));
  }
  remove(...c) {
    c.forEach((x) => this.set.delete(x));
  }
  toggle(c, on) {
    if (on === undefined ? !this.set.has(c) : on) {
      this.set.add(c);
    } else {
      this.set.delete(c);
    }
  }
  contains(c) {
    return this.set.has(c);
  }
}

class El {
  constructor(tag) {
    this.tagName = tag.toUpperCase();
    this.dataset = {};
    this.attrs = {};
    this.style = {};
    this.children = [];
    this.listeners = {};
    this.parentNode = null;
    this.textContent = "";
    this.value = "";
    this.type = tag === "input" ? "text" : undefined;
    this.classList = new Classes();
    this.width = 0;
    this.height = 0;
    this.found = new Map();
  }
  querySelector(sel) {
    if (!this.found.has(sel)) {
      this.found.set(sel, new El(sel.startsWith("#") ? "div" : sel));
    }
    return this.found.get(sel);
  }
  addEventListener(type, fn) {
    (this.listeners[type] ||= []).push(fn);
  }
  removeEventListener(type, fn) {
    this.listeners[type] = (this.listeners[type] || []).filter((f) => f !== fn);
  }
  dispatch(type, ev = {}) {
    for (const fn of this.listeners[type] || []) {
      fn(ev);
    }
  }
  setAttribute(k, v) {
    this.attrs[k] = String(v);
  }
  getAttribute(k) {
    return k in this.attrs ? this.attrs[k] : null;
  }
  removeAttribute(k) {
    delete this.attrs[k];
  }
  append(...children) {
    for (const c of children) {
      c.parentNode = this;
      this.children.push(c);
    }
  }
  replaceChildren() {
    this.children = [];
  }
  insertBefore(next, before) {
    this.children.splice(this.children.indexOf(before), 0, next);
    next.parentNode = this;
  }
  replaceWith(next) {
    const p = this.parentNode;
    p.children[p.children.indexOf(this)] = next;
    next.parentNode = p;
    this.parentNode = null;
    // A FOCUSED ELEMENT TAKEN FROM THE DOCUMENT is focused no more, as in a browser.
    if (doc.activeElement === this) {
      doc.activeElement = null;
    }
  }
  remove() {
    if (this.parentNode) {
      this.parentNode.children = this.parentNode.children.filter((c) => c !== this);
      this.parentNode = null;
    }
    if (doc.activeElement === this) {
      doc.activeElement = null;
    }
  }
  focus() {
    doc.activeElement = this;
  }
  blur() {
    if (doc.activeElement === this) {
      doc.activeElement = null;
    }
  }
  getContext() {
    return { drawImage() {} };
  }
  getBoundingClientRect() {
    return { left: 0, top: 0, width: 400, height: 800 };
  }
  setSelectionRange() {}
}

class FakeSocket {
  static OPEN = 1;
  static last = null;
  constructor(url, protocols) {
    this.url = url;
    this.protocols = protocols;
    this.readyState = 0;
    this.listeners = {};
    this.sent = [];
    FakeSocket.last = this;
  }
  addEventListener(type, fn) {
    (this.listeners[type] ||= []).push(fn);
  }
  open() {
    this.readyState = 1;
    for (const fn of this.listeners.open || []) {
      fn({});
    }
  }
  send(frame) {
    this.sent.push(frame);
  }
  close(code = 1000) {
    if (this.readyState === 3) {
      return;
    }
    this.readyState = 3;
    for (const fn of this.listeners.close || []) {
      fn({ code });
    }
  }
}

beforeEach(() => {
  now = 1000;
  doc = new El("document");
  doc.hidden = false;
  doc.activeElement = null;
  doc.body = new El("body");
  doc.createElement = (tag) => new El(tag);
  globalThis.document = doc;
  globalThis.window = { addEventListener() {} };
  globalThis.window.top = globalThis.window;
  globalThis.getComputedStyle = () => ({ paddingBottom: "" });
  watched = [];
  globalThis.IntersectionObserver = class {
    constructor(told) {
      this.told = told;
    }
    observe(el) {
      watched.push({ el, told: this.told });
    }
  };
  realWebSocket = Object.getOwnPropertyDescriptor(globalThis, "WebSocket");
  Object.defineProperty(globalThis, "WebSocket", { value: FakeSocket, configurable: true, writable: true });
  decode = () => Promise.resolve({ width: 10, height: 10, close() {} });
  decodes = 0;
  globalThis.createImageBitmap = (blob) => {
    decodes++;
    return decode(blob);
  };
  realPerformance = Object.getOwnPropertyDescriptor(globalThis, "performance");
  Object.defineProperty(globalThis, "performance", { value: { now: () => now }, configurable: true, writable: true });
  mock.timers.enable({ apis: ["setTimeout"] });
});

afterEach(() => {
  mock.timers.reset();
  Object.defineProperty(globalThis, "performance", realPerformance);
  delete globalThis.document;
  delete globalThis.window;
  delete globalThis.getComputedStyle;
  delete globalThis.IntersectionObserver;
  if (realWebSocket) {
    Object.defineProperty(globalThis, "WebSocket", realWebSocket);
  } else {
    delete globalThis.WebSocket;
  }
  delete globalThis.createImageBitmap;
});

// STEP is the test clock's grain: a timer runs within STEP of when it was due, reading
// the time it ran at.
const STEP = 5;

// tick moves the test's clock and its timers together, a step at a time.
function tick(ms) {
  for (let left = ms; left > 0; left -= STEP) {
    const d = Math.min(STEP, left);
    now += d;
    mock.timers.tick(d);
  }
}

// settle lets the promises a draw began run out.
async function settle() {
  for (let i = 0; i < 5; i++) {
    await new Promise((resolve) => setImmediate(resolve));
  }
}

// connected opens a view and its socket, and answers the view and what it told its
// embedder.
function connected() {
  const events = [];
  const view = new LiveView(new El("main"), (type, v) => events.push({ type, ...v }));
  view.open("wss://plane.example/view", "token");
  FakeSocket.last.open();
  const ended = () => events.filter((e) => e.type === "ended");
  return { view, events, ended };
}

const META = { page: "p", doc: 1, width: 10, height: 10 };

const screen = (meta = META) => ({ jpeg: new Uint8Array([0xff, 0xd8]), meta: { ...meta } });

// message is a frame of kind carrying value, as the socket delivers it.
const message = (kind, value) => {
  const f = encodeFrame(kind, value);
  return f.buffer.slice(f.byteOffset, f.byteOffset + f.byteLength);
};

// sent is what the view sent on its socket, decoded.
const sent = () => FakeSocket.last.sent.map((f) => {
  const frame = decodeFrame(f);
  return { kind: frame.kind, value: readJSON(frame.payload) };
});

test("a view that connected and shows no picture ends as no-picture at its wait, and not before", () => {
  const { ended } = connected();
  tick(DISPLAY_WAIT - 100);
  assert.deepEqual(ended(), [], "within the wait it waits");
  tick(200);
  assert.deepEqual(ended(), [{ type: "ended", why: "no-picture", code: 0 }], "said once, its socket's close after it saying nothing");
  assert.equal(FakeSocket.last.readyState, 3, "its socket is closed");
});

test("a view that drew a frame never ends for want of one", async () => {
  const { view, ended } = connected();
  view.draw(screen());
  await settle();
  tick(DISPLAY_WAIT * 3);
  assert.deepEqual(ended(), []);
});

test("a decoder that throws at once fails its frame as a decode does, and the view still ends", async () => {
  decode = () => {
    throw new TypeError("createImageBitmap is not a function");
  };
  const { view, ended } = connected();
  view.draw(screen());
  await settle();
  assert.equal(view.drawing, false, "drawing ends with the failed frame");
  tick(DISPLAY_WAIT + 100);
  assert.deepEqual(ended().map((e) => e.why), ["no-picture"], "at its wait, given no grace: nothing is being decoded");
});

test("a decode that never settles is given its grace once, and the view ends", () => {
  decode = () => new Promise(() => {});
  const { view, ended } = connected();
  view.draw(screen());
  tick(DISPLAY_WAIT + 50);
  assert.deepEqual(ended(), [], "the frame being decoded is given its moment");
  tick(DECODE_GRACE + 50);
  assert.deepEqual(ended().map((e) => e.why), ["no-picture"]);
});

test("a view whose browser has no page waits for one, and ends a whole wait after it comes", () => {
  const { view, ended } = connected();
  view.onPages({ pages: [] });
  tick(DISPLAY_WAIT * 2);
  assert.deepEqual(ended(), [], "a view of no page never ends for it");
  view.onPages({ pages: [{ id: "a", title: "A" }] });
  tick(DISPLAY_WAIT - 100);
  assert.deepEqual(ended(), [], "the wait starts with the page");
  tick(200);
  assert.deepEqual(ended().map((e) => e.why), ["no-picture"], "and ends a whole wait after it");
});

test("a page list that could not be read, whole or in any entry, does not pause the wait", () => {
  const { view, ended } = connected();
  tick(DISPLAY_WAIT / 2);
  view.onPages(null);
  tick(DISPLAY_WAIT / 2 + 100);
  assert.deepEqual(ended().map((e) => e.why), ["no-picture"], "an unreadable list says nothing of pages");

  const second = connected();
  second.view.onPages({ pages: [{ title: "no id" }] });
  tick(DISPLAY_WAIT + 100);
  assert.deepEqual(second.ended().map((e) => e.why), ["no-picture"], "an entry it cannot read says nothing of pages");

  const paused = connected();
  paused.view.onPages({ pages: [] });
  paused.view.onPages({ pages: [{ title: "no id" }] });
  tick(DISPLAY_WAIT * 2);
  assert.deepEqual(paused.ended(), [], "nor does it say a page came");
  paused.view.onPages({ pages: [{ id: "a" }, { title: "no id" }] });
  tick(DISPLAY_WAIT - 100);
  assert.deepEqual(paused.ended(), []);
  tick(200);
  assert.deepEqual(paused.ended().map((e) => e.why), ["no-picture"], "a page it can read among them does");
});

test("a view that goes to the background as it waits waits again until it shows", () => {
  const { ended } = connected();
  tick(DISPLAY_WAIT / 2);
  doc.hidden = true;
  doc.dispatch("visibilitychange");
  tick(DISPLAY_WAIT * 2);
  assert.deepEqual(ended(), [], "hidden, it does not end for want of a picture");
  doc.hidden = false;
  doc.dispatch("visibilitychange");
  tick(DISPLAY_WAIT - 100);
  assert.deepEqual(ended(), [], "shown again, a whole wait starts");
  tick(200);
  assert.deepEqual(ended().map((e) => e.why), ["no-picture"]);
});

test("a view in the background waits until it shows", () => {
  doc.hidden = true;
  const { ended } = connected();
  tick(DISPLAY_WAIT * 3);
  assert.deepEqual(ended(), [], "a hidden view does not end for want of a picture");
  doc.hidden = false;
  doc.dispatch("visibilitychange");
  tick(DISPLAY_WAIT - 100);
  assert.deepEqual(ended(), []);
  tick(200);
  assert.deepEqual(ended().map((e) => e.why), ["no-picture"], "a whole wait after it shows");
});

test("a view the engine said ended is left to that end, not ended for want of a picture", () => {
  const { view, ended } = connected();
  tick(DISPLAY_WAIT - 1000);
  view.onMessage(message(KIND.ended, {}));
  tick(1500);
  assert.deepEqual(ended(), [], "the wait passing says nothing once the engine has");
  tick(5000);
  assert.deepEqual(ended().map((e) => e.why), ["ended"], "the engine's end is the one said");
});

test("a view that ended reads nothing more, and a decode settling after shows and says nothing", async () => {
  let resolve;
  decode = () => new Promise((r) => {
    resolve = r;
  });
  const { view, events } = connected();
  view.draw(screen());
  view.draw(screen());
  view.draw(screen());
  tick(DISPLAY_WAIT + DECODE_GRACE + 100);
  assert.deepEqual(events.filter((e) => e.type === "ended").map((e) => e.why), ["no-picture"]);
  const status = view.status.textContent;
  view.onMessage(message(KIND.input, { held: true }));
  assert.equal(view.held, false, "a message after the end is not read");
  let closed = 0;
  resolve({ width: 10, height: 10, close: () => closed++ });
  await settle();
  assert.equal(closed, 1, "the late picture is let go");
  assert.equal(decodes, 1, "the frame waiting behind it is never decoded");
  assert.equal(view.status.textContent, status, "the late picture says nothing");
  assert.equal(view.root.classList.contains("showing"), false, "and shows nothing");
  assert.deepEqual(events.filter((e) => e.type === "input"), [], "nor tells the embedder anything");
  assert.deepEqual(doc.listeners.visibilitychange || [], [], "its visibility is heard no more");
});

test("a decode failing after the view ended says nothing", async () => {
  let reject;
  decode = () => new Promise((_, r) => {
    reject = r;
  });
  const { view } = connected();
  view.draw(screen());
  tick(DISPLAY_WAIT + DECODE_GRACE + 100);
  assert.equal(view.over, true);
  const status = view.status.textContent;
  reject(new Error("not a picture"));
  await settle();
  assert.equal(view.status.textContent, status);
});

test("a page list read as the view ends writes nothing more", () => {
  const { view, ended } = connected();
  view.onPages({ pages: [] });
  // THE WAIT STARTS WITH A PAGE AND PASSES before any timer asks: the list that ends it is read.
  view.display.pages(1, now);
  now += DISPLAY_WAIT + 1;
  view.onPages({ pages: [{ id: "a" }, { id: "b" }] });
  assert.deepEqual(ended().map((e) => e.why), ["no-picture"]);
  assert.deepEqual(view.pagesSelect.children, [], "no page is listed on an ended view");
  assert.equal(view.root.classList.contains("tabs"), false);
});

test("a view shows its page menu for two pages it can read, never for one", () => {
  const { view } = connected();
  view.onPages({ pages: [{ id: "a" }, { title: "no id" }] });
  assert.equal(view.root.classList.contains("tabs"), false, "one page it can read");
  view.onPages({ pages: [{ id: "a" }, { id: "b" }] });
  assert.equal(view.root.classList.contains("tabs"), true, "two");
  assert.equal(view.pagesSelect.children.length, 2);
});

test("a view's end keeps no timer for its first display", () => {
  const { view, ended } = connected();
  view.onMessage(message(KIND.refused, {}));
  assert.deepEqual(ended().map((e) => e.why), ["refused"]);
  let checked = 0;
  const check = view.checkDisplay.bind(view);
  view.checkDisplay = () => {
    checked++;
    check();
  };
  tick(DISPLAY_WAIT * 2);
  assert.equal(checked, 0, "no first-display check runs after the end");
});

// tapped is a view connected and holding input, showing a document, whose person has
// tapped the picture before the page names any field: the tap's own field focused.
// compose begins a composition in the field, as the field's own event does.
function tapped() {
  const { view } = connected();
  view.onMessage(message(KIND.input, { held: true }));
  view.meta = { ...META };
  view.focusMirror();
  const field = view.field;
  const compose = () => {
    view.field.dispatch("compositionstart");
  };
  // focus is the page's report of the field it has in focus, on the document shown.
  const focus = (v) => view.onFocus({ ...v, page: META.page, doc: META.doc });
  return { view, field, compose, focus };
}

test("the tap's own field takes a text area's role in place and keeps what is being composed in it", () => {
  const { view, field, compose, focus } = tapped();
  assert.equal(field.dataset.provisional, "1");
  assert.equal(doc.activeElement, field);
  compose();
  const mirror = view.mirror;
  field.value = SENTINEL + "\u3042";
  focus({ tag: "textarea" });
  assert.equal(view.field, field, "the field the tap focused is kept");
  assert.equal(view.mirror, mirror, "and the mirror carrying the composition");
  assert.equal(view.mirror.composing, true, "it goes on");
  assert.equal(view.mirror.discarding, "", "undropped");
  assert.equal(field.value, SENTINEL + "\u3042", "with what was composed");
  assert.equal(field.dataset.role, "textarea");
  assert.equal(field.dataset.provisional, undefined, "named by the page, it is no longer the tap's own");
  assert.equal(field.type, "text");
  assert.equal(field.getAttribute("autocomplete"), "off");
  assert.equal(field.getAttribute("aria-multiline"), "true");
  assert.equal(field.getAttribute("enterkeyhint"), "enter");
});

test("an input in a text area's role types a new line on Enter, and an input's Enter is a key", () => {
  const { view, field, focus } = tapped();
  focus({ tag: "textarea" });
  let prevented = 0;
  field.dispatch("keydown", { key: "Enter", isComposing: false, preventDefault: () => prevented++ });
  assert.equal(prevented, 1);
  const typed = sent().filter((f) => f.kind === KIND.text || f.kind === KIND.key);
  assert.deepEqual(typed.map((f) => f.kind), [KIND.text], "a new line, typed");
  assert.equal(typed[0].value.text, "\n");

  const other = tapped();
  other.focus({ tag: "input", type: "text" });
  other.field.dispatch("keydown", { key: "Enter", isComposing: false, preventDefault() {} });
  const keys = sent().filter((f) => f.kind === KIND.text || f.kind === KIND.key);
  assert.deepEqual(keys.map((f) => f.kind).filter((k) => k === KIND.text), [], "no new line typed into an input");
  assert.ok(keys.some((f) => f.kind === KIND.key), "Enter pressed");
});

test("a field shaped for one of the page's fields drops its composition when a text area takes it", () => {
  const { view, field, compose, focus } = tapped();
  focus({ tag: "input", type: "email" });
  assert.equal(field.type, "email");
  assert.equal(field.dataset.provisional, undefined);
  compose();
  field.value = SENTINEL + "\u3042";
  focus({ tag: "textarea" });
  assert.equal(view.field, field, "the focused input is kept, for the keyboard");
  assert.equal(view.mirror.discarding, "composing", "what was composed for the email field is dropped");
  assert.equal(field.value, SENTINEL, "and the field emptied");
  assert.equal(field.type, "text");
  assert.equal(field.getAttribute("aria-multiline"), "true");
});

test("a second text area of another kind drops what was composed for the first", () => {
  const { view, field, compose, focus } = tapped();
  focus({ tag: "textarea" });
  compose();
  field.value = SENTINEL + "\u3042";
  focus({ tag: "textarea", autocomplete: "street-address" });
  assert.equal(view.field, field);
  assert.equal(view.mirror.discarding, "composing");
  assert.equal(field.value, SENTINEL);
  assert.equal(field.getAttribute("autocomplete"), "off", "an input in a text area's role offers nothing to fill");
});

test("an input that was a text area's is an input's again: Enter is a key, one line, its own role", () => {
  const { view, field, focus } = tapped();
  focus({ tag: "textarea" });
  focus({ tag: "input", type: "text" });
  assert.equal(view.field, field);
  assert.equal(field.dataset.role, "input");
  assert.equal(field.getAttribute("enterkeyhint"), "go");
  assert.equal(field.getAttribute("aria-multiline"), null);
  field.dispatch("keydown", { key: "Enter", isComposing: false, preventDefault() {} });
  const typed = sent().filter((f) => f.kind === KIND.text || f.kind === KIND.key);
  assert.deepEqual(typed.filter((f) => f.kind === KIND.text), [], "no new line typed");
  assert.ok(typed.some((f) => f.kind === KIND.key), "Enter pressed");
});

test("an input in a text area's role is never made a password field in place", () => {
  const { view, field, focus } = tapped();
  focus({ tag: "textarea" });
  focus({ tag: "input", type: "password", autocomplete: "current-password" });
  assert.notEqual(view.field, field, "a password field is made anew, as one");
  assert.equal(view.field.type, "password");
  assert.equal(field.parentNode, null, "in the old one's place");
});

test("a second tap before the page names a field drops what the first's was composing", () => {
  const { view, field, compose, focus } = tapped();
  compose();
  field.value = SENTINEL + "\u3042";
  view.focusMirror();
  assert.equal(view.field, field, "the same plain field, for the same keyboard");
  assert.equal(view.mirror.discarding, "composing", "what was composed for the first tap is dropped");
  assert.equal(view.mirror.composing, false);
  assert.equal(field.value, SENTINEL, "and the field emptied");
  assert.equal(field.dataset.provisional, "1", "and the field is the second tap's own");
  focus({ tag: "textarea" });
  assert.equal(view.field, field);
  assert.equal(view.mirror.discarding, "composing", "never carried into the text area the second names");
});

test("a second tap with nothing being composed drops nothing, and what is typed next is sent", () => {
  const { view, field } = tapped();
  view.focusMirror();
  assert.equal(view.mirror.discarding, "", "nothing waits to be dropped");
  let prevented = 0;
  field.dispatch("beforeinput", { inputType: "insertText", data: "a", isComposing: false, cancelable: true,
    preventDefault: () => prevented++ });
  const typed = sent().filter((f) => f.kind === KIND.text);
  assert.equal(typed.length, 1, "the person's typing is sent");
  assert.equal(typed[0].value.text, "a");
});

test("what is composed after a second tap goes on into the text area it names", () => {
  const { view, field, compose, focus } = tapped();
  view.focusMirror();
  compose();
  const mirror = view.mirror;
  field.value = SENTINEL + "\u3042";
  focus({ tag: "textarea" });
  assert.equal(view.field, field);
  assert.equal(view.mirror, mirror, "the mirror carrying it is kept");
  assert.equal(view.mirror.composing, true);
  assert.equal(view.mirror.discarding, "");
  assert.equal(field.value, SENTINEL + "\u3042");
});

test("a tap that names no field makes the kept field plain again", () => {
  const { view, field, focus } = tapped();
  focus({ tag: "input", type: "number" });
  assert.equal(field.getAttribute("inputmode"), "decimal");
  // THE PAGE'S FOCUS NAMES ANOTHER DOCUMENT before its frame: the tap names no field.
  view.onFocus({ tag: "input", type: "number", page: META.page, doc: META.doc + 1 });
  view.focusMirror();
  assert.equal(view.field, field, "a field of the same kind is kept");
  assert.equal(field.getAttribute("inputmode"), null, "with no number keyboard");
  assert.equal(view.mirrorWrap.querySelector("label").textContent, mirrorFor({ tag: "input", type: "text" }).label);
});

test("a field shaped for one of the page's fields is never focused again for a tap that names none", () => {
  const { view, field, focus } = tapped();
  focus({ tag: "input", type: "password", autocomplete: "current-password" });
  assert.equal(view.field.type, "password");
  // THE PAGE'S FOCUS NAMES ANOTHER DOCUMENT before its frame: the tap names no field.
  view.onFocus({ tag: "input", type: "password", page: META.page, doc: META.doc + 1 });
  view.focusMirror();
  assert.notEqual(view.field, field, "a plain field is made in its place");
  assert.equal(view.field.type, "text");
  assert.equal(view.field.getAttribute("autocomplete"), "off");
  assert.equal(view.field.dataset.provisional, "1");
  assert.equal(doc.activeElement, view.field);
  assert.equal(view.arm.state.phase, "waiting", "the tap waits for the page to name its field");
  assert.equal(view.mirrorWrap.querySelector("label").textContent, mirrorFor({ tag: "input", type: "text" }).label,
    "under a plain field's words");
});

test("a tap on a field the page named is labelled for it", () => {
  const { view } = connected();
  view.onMessage(message(KIND.input, { held: true }));
  view.meta = { ...META };
  view.onFocus({ tag: "textarea", page: META.page, doc: META.doc });
  view.focusMirror();
  assert.equal(view.mirrorWrap.querySelector("label").textContent, mirrorFor({ tag: "textarea" }).label);
});

test("a tap on a field the page has already named makes no field of the tap's own", () => {
  const { view } = connected();
  view.onMessage(message(KIND.input, { held: true }));
  view.meta = { ...META };
  view.onFocus({ tag: "input", type: "email", page: META.page, doc: META.doc });
  view.focusMirror();
  assert.equal(view.field.type, "email");
  assert.equal(view.field.dataset.provisional, undefined);
});

test("a field nobody is typing into is made anew for a text area, in its place", () => {
  const { view, field, focus } = tapped();
  const wrap = field.parentNode;
  wrap.append(new El("span"));
  field.blur();
  focus({ tag: "textarea" });
  assert.notEqual(view.field, field, "an input not focused does not take a text area's role");
  assert.equal(view.field.tagName, "TEXTAREA");
  assert.equal(wrap.children.length, 2, "the old field goes as the new one comes");
  assert.equal(wrap.children[0], view.field, "the new field is where the old one was, before what follows it");
  assert.equal(field.parentNode, null);
});

// A DISCARDED COMPOSITION STAYS DISCARDED ACROSS A SECOND CHANGE OF FIELD KIND (#1348): what was
// composed for the first field is dropped when a second takes it, stays dropped when a third
// takes the second (clearField carries it), its end and its trailing commit (by beforeinput)
// send nothing, and what the person types next is sent.
test("a composition dropped for one change of field kind stays dropped through a second", () => {
  const { view, field, compose, focus } = tapped();
  focus({ tag: "input", type: "email" });
  compose();
  field.value = SENTINEL + "\u3042";
  focus({ tag: "textarea" });
  assert.equal(view.mirror.discarding, "composing", "dropped at the first change");

  focus({ tag: "textarea", autocomplete: "street-address" });
  assert.equal(view.field, field, "the same field, for the keyboard");
  assert.equal(view.mirror.discarding, "composing", "still dropped at the second change, never begun again");

  // ITS END SENDS NOTHING, and its commit is awaited to be dropped.
  field.value = SENTINEL + "\u3042";
  field.dispatch("compositionend");
  assert.equal(view.mirror.discarding, "ended");

  // A THIRD CHANGE, THE COMPOSITION OVER: what waits for its commit is carried whole (that it was
  // discarded among it), never begun again as a composition being dropped.
  focus({ tag: "textarea", autocomplete: "address-line1" });
  assert.equal(view.field, field);
  assert.equal(view.mirror.discarding, "ended", "still waiting for the commit, not dropping a composition again");

  // ITS TRAILING COMMIT, as beforeinput describes it, is stopped and not sent.
  let prevented = 0;
  field.dispatch("beforeinput", { inputType: "insertText", data: "\u3042", isComposing: false, cancelable: true,
    preventDefault: () => prevented++ });
  assert.equal(prevented, 1, "the commit is stopped");
  assert.deepEqual(sent().filter((f) => f.kind === KIND.text), [], "nothing composed for another field is sent");

  // WHAT THE PERSON TYPES NEXT IS THEIRS.
  field.dispatch("beforeinput", { inputType: "insertText", data: "b", isComposing: false, cancelable: true,
    preventDefault() {} });
  assert.deepEqual(sent().filter((f) => f.kind === KIND.text).map((f) => f.value.text), ["b"]);
});

// A FIELD REPLACED SAYS NOTHING MORE (#1348): a late event of the old field (its input, its
// beforeinput, a composition ending as it leaves the page) reaches neither the new field's
// state nor the page.
test("a replaced field's late events reach neither the new field's state nor the page", () => {
  const { view, field, focus } = tapped();
  focus({ tag: "textarea" });
  focus({ tag: "input", type: "password", autocomplete: "current-password" });
  assert.notEqual(view.field, field, "replaced");
  assert.equal(view.field.type, "password", "by the page's password field, not ended");
  const mirror = view.mirror;

  // THE NEW FIELD COMPOSING: the old field's composition ending as it leaves must not end it.
  view.field.dispatch("compositionstart");

  field.dispatch("compositionstart");
  field.value = SENTINEL + "x";
  field.dispatch("input", { isComposing: false, inputType: "insertText" });
  field.dispatch("beforeinput", { inputType: "insertText", data: "y", isComposing: false, cancelable: true,
    preventDefault() {} });
  field.dispatch("compositionend");
  field.dispatch("keydown", { key: "Enter", isComposing: false, preventDefault() {} });

  assert.equal(view.mirror, mirror, "the new field's state is its own");
  assert.equal(view.mirror.composing, true, "the new field's composition goes on");
  assert.equal(view.mirror.discarding, "");
  assert.deepEqual(sent().filter((f) => f.kind === KIND.text || f.kind === KIND.key), [], "nothing is sent");

  // THE NEW FIELD'S OWN TYPING IS SENT, once its composition ends: the view sends in this state.
  view.field.value = SENTINEL;
  view.field.dispatch("compositionend");
  view.field.dispatch("beforeinput", { inputType: "insertText", data: "z", isComposing: false, cancelable: true,
    preventDefault() {} });
  assert.deepEqual(sent().filter((f) => f.kind === KIND.text).map((f) => f.value.text), ["z"]);
});

// pointing is a view connected and holding input, showing a document, whose picture is drawn at
// 400 by 800 client pixels; press, move and release are a mouse's events on its surface.
function pointing() {
  const { view } = connected();
  view.onMessage(message(KIND.input, { held: true }));
  view.meta = { ...META };
  const box = () => ({ left: 0, top: 0, right: 400, bottom: 800, width: 400, height: 800 });
  view.canvas.getBoundingClientRect = box;
  view.stage.getBoundingClientRect = box;
  const captured = [];
  view.surface.setPointerCapture = (id) => captured.push(id);
  const event = (id, x, y, buttons) => ({ pointerId: id, pointerType: "mouse", button: 0, buttons, clientX: x,
    clientY: y, preventDefault() {} });
  const press = (id, x, y) => view.surface.dispatch("pointerdown", event(id, x, y, 1));
  const move = (id, x, y, buttons = 0) => view.surface.dispatch("pointermove", event(id, x, y, buttons));
  const release = (id, x, y) => view.surface.dispatch("pointerup", event(id, x, y, 0));
  const pointers = () => sent().filter((f) => f.kind === KIND.pointer).map((f) => f.value);
  return { view, press, move, release, pointers, captured };
}

// THE CLICK COUNT IS THE VIEWER'S OWN (#1348): presses near in time and place count up, the count
// sent on the press and carried by its release; one late or far counts from one.
test("a press carries its click count, and its release the same", () => {
  const { press, release, pointers, captured } = pointing();
  const click = (x, y) => {
    press(1, x, y);
    release(1, x, y);
  };
  // ONE; FAR AWAY, one again; NEAR, two; LATE, one again; NEAR AND SOON, two then three. Neither
  // the far press nor the late one follows a third, so no count wraps to one by itself.
  click(100, 100);
  tick(100);
  click(300, 600);
  tick(100);
  click(302, 601);
  tick(1000);
  click(301, 600);
  tick(100);
  click(300, 600);
  tick(100);
  click(301, 601);
  assert.deepEqual(pointers().map((p) => [p.type, p.clicks]),
    [["down", 1], ["up", 1], ["down", 1], ["up", 1], ["down", 2], ["up", 2], ["down", 1], ["up", 1],
      ["down", 2], ["up", 2], ["down", 3], ["up", 3]]);
  assert.ok(captured.length > 0 && captured.every((id) => id === 1), `each press captured its own pointer: ${captured}`);
});

// A HOVER IS HELD BACK WHILE ANOTHER POINTER'S PRESS IS LIVE (#1348): the remote page has one
// mouse, which that press's drag is making; once it is released, a hover goes again.
test("a hover is held back while another pointer's press is live", () => {
  const { view, press, move, release, pointers } = pointing();
  move(2, 50, 50);
  press(1, 100, 100);
  move(2, 60, 60);
  move(2, 70, 70);
  release(1, 100, 100);
  move(2, 80, 80);
  assert.deepEqual(pointers().map((p) => [p.type, p.button]),
    [["move", "none"], ["down", "left"], ["up", "left"], ["move", "none"]]);

  // A PRESS DROPPED (input let go and held again) holds no hover back: the remote mouse is no
  // longer its.
  press(1, 100, 100);
  view.onMessage(message(KIND.input, { held: false }));
  view.onMessage(message(KIND.input, { held: true }));
  const before = pointers().length;
  move(2, 90, 90);
  assert.deepEqual(pointers().slice(before).map((p) => [p.type, p.button]), [["move", "none"]]);
});

test("the edge's first frame says whether the session records the sites it loads, and only the first", () => {
  const { view, events } = connected();
  view.onMessage(message(KIND.session, { records_hosts: true }));
  assert.deepEqual(events.filter((e) => e.type === "session"), [{ type: "session", records_hosts: true }]);
  assert.equal(view.recordingNote.hidden, false, "the notice shows");

  // ONE LATER IS NOT THE EDGE'S: it changes nothing, and is told nobody.
  view.onMessage(message(KIND.input, { held: false }));
  view.onMessage(message(KIND.session, { records_hosts: false }));
  assert.equal(events.filter((e) => e.type === "session").length, 1);
  assert.equal(view.recordingNote.hidden, false, "the notice still shows");

  const other = connected();
  other.view.onMessage(message(KIND.session, { records_hosts: "yes" }));
  assert.deepEqual(other.events.filter((e) => e.type === "session"), [{ type: "session", records_hosts: false }]);
  assert.equal(other.view.recordingNote.hidden, true, "a session that does not record shows no notice");
});

test("a view of a session still starting says so and gives up on no picture until its browser runs", () => {
  const { view, events, ended } = connected();
  view.onMessage(message(KIND.session, { records_hosts: true, starting: true }));
  assert.equal(view.status.textContent, "The browser is starting…");
  assert.equal(view.recordingNote.hidden, false, "what the session records is said at once");
  assert.equal(view.display.check(1e12, false).step, "paused", "a start is no page that shows nothing");

  view.onMessage(message(KIND.session, { records_hosts: true, starting: true }));
  assert.equal(view.status.textContent, "The browser is starting…");

  view.onMessage(message(KIND.session, { records_hosts: true }));
  assert.equal(view.status.textContent, "Waiting for the page…");
  assert.equal(view.display.check(1e12, false).step, "end", "the wait for a picture runs from here");
  assert.equal(events.filter((e) => e.type === "session").length, 1, "its page is told of the session once");
  assert.equal(ended().length, 0);
});

test("the edge's session kind is none the engine or a viewer speaks", () => {
  const kinds = Object.values(KIND);
  assert.equal(new Set(kinds).size, kinds.length, "every kind is one letter of its own");
  assert.equal(KIND.session, "n");
});

// A PAGE'S DIALOG IS SHOWN AND ANSWERED (#2452): while one is open nothing is the page's, and the
// answer names the dialog it was given to.
const ask = (dialog) => message(KIND.dialog, { dialog });
const CONFIRM = { page: "p", id: 7, type: "confirm", url: "https://shop.example/a", message: "Delete <b>it</b>?", text: "" };

const buttons = (view) => view.dialogButtons.children;
const press = (view, words) => buttons(view).find((b) => b.textContent === words).dispatch("click");

test("a dialog is shown to a viewer and answered by the one holding input", () => {
  const { view } = connected();
  view.onMessage(message(KIND.input, { held: false }));
  view.onMessage(ask(CONFIRM));
  assert.equal(view.root.classList.contains("asking"), true);
  assert.equal(view.dialogFrom.textContent, "shop.example says");
  assert.equal(view.dialogMessage.textContent, "Delete <b>it</b>?");
  press(view, "OK");
  assert.deepEqual(sent(), [], "a viewer without input answered");

  view.onMessage(message(KIND.input, { held: true }));
  assert.equal(doc.activeElement, buttons(view)[1]);
  press(view, "OK");
  press(view, "Cancel");
  assert.deepEqual(sent(), [
    { kind: KIND.answer, value: { page: "p", id: 7, accept: true, text: "" } },
    { kind: KIND.answer, value: { page: "p", id: 7, accept: false, text: "" } },
  ]);

  view.onMessage(message(KIND.dialog, { dialog: null }));
  assert.equal(view.root.classList.contains("asking"), false);
  assert.equal(view.surface.inert, false);
  assert.equal(view.dialogMessage.textContent, "");
});

test("a prompt sends what was typed, and nothing of it outlives the dialog", () => {
  const { view } = connected();
  view.onMessage(message(KIND.input, { held: true }));
  view.onMessage(ask({ ...CONFIRM, type: "prompt", text: "before" }));
  assert.equal(doc.activeElement, view.dialogText);
  assert.equal(view.dialogText.value, "before");
  view.dialogText.value = "typed";
  // THE SAME REPORT AGAIN takes nothing a person typed.
  view.onMessage(ask({ ...CONFIRM, type: "prompt", text: "before" }));
  view.root.dispatch("keydown", { key: "Enter", target: view.dialogText, preventDefault() {} });
  view.root.dispatch("keydown", { key: "Escape", target: view.dialogText, preventDefault() {} });
  assert.deepEqual(sent().map((f) => f.value), [
    { page: "p", id: 7, accept: true, text: "typed" },
    { page: "p", id: 7, accept: false, text: "" },
  ]);
  view.onMessage(message(KIND.dialog, { dialog: null }));
  assert.equal(view.dialogText.value, "");
});

const SIGN_IN = { page: "p", id: 9, type: "signin", url: "https://shop.example", message: "", text: "" };

test("a site's sign-in is asked for and answered with a user name and a password", () => {
  const { view } = connected();
  view.onMessage(message(KIND.input, { held: true }));
  view.onMessage(ask(SIGN_IN));
  assert.equal(view.dialogFrom.textContent, "Sign in to shop.example");
  assert.equal(view.dialogMessage.textContent, "This site asks for a user name and password.");
  assert.deepEqual([view.dialogText.hidden, view.dialogUser.hidden, view.dialogPassword.hidden], [true, false, false]);
  assert.equal(doc.activeElement, view.dialogUser);
  const enter = (target) => view.root.dispatch("keydown", { key: "Enter", target, preventDefault() {} });
  view.dialogUser.value = "someone";
  enter(view.dialogUser);
  assert.equal(doc.activeElement, view.dialogPassword);
  assert.deepEqual(sent(), [], "a user name alone was sent");
  view.dialogPassword.value = "secret";
  enter(view.dialogPassword);
  press(view, "Cancel");
  assert.deepEqual(sent().map((f) => f.value), [
    { page: "p", id: 9, accept: true, text: "", user: "someone", password: "secret" },
    { page: "p", id: 9, accept: false, text: "", user: "", password: "" },
  ]);

  // ASKED AGAIN, it is another sign-in, and carries nothing typed into the last.
  view.onMessage(ask({ ...SIGN_IN, id: 10, url: "http://shop.example", again: true }));
  assert.equal(view.dialogMessage.textContent,
    "The site did not accept that user name and password. Your connection to this site is not private.");
  assert.deepEqual([view.dialogUser.value, view.dialogPassword.value], ["", ""]);

  // STOPPED BEFORE ITS PASSWORD WAS GIVEN, that is what a person reads, and not that the site refused it.
  view.onMessage(ask({ ...SIGN_IN, id: 11, url: "https://shop.example", again: true, stopped: true }));
  assert.match(view.dialogMessage.textContent, /^The last sign-in was stopped, and its password was not given to the site/);
  assert.doesNotMatch(view.dialogMessage.textContent, /did not accept/);

  // NOTHING TYPED OUTLIVES HOLDING INPUT, OR THE SIGN-IN.
  view.dialogPassword.value = "secret";
  view.onMessage(message(KIND.input, { held: false }));
  assert.equal(view.dialogPassword.value, "");
  assert.equal(view.dialogPassword.readOnly, true);
  view.onMessage(message(KIND.input, { held: true }));
  view.dialogUser.value = "someone";
  view.dialogPassword.value = "secret";
  view.onMessage(message(KIND.dialog, { dialog: null }));
  assert.deepEqual([view.dialogUser.value, view.dialogPassword.value], ["", ""]);
  view.onMessage(ask(CONFIRM));
  assert.deepEqual([view.dialogUser.hidden, view.dialogPassword.hidden], [true, true]);
});

test("what is typed into a sign-in that goes away reaches no page and no other dialog", async () => {
  const { view } = connected();
  view.onMessage(message(KIND.input, { held: true }));
  view.draw(screen());
  await settle();
  const type = () => {
    view.root.dispatch("keydown", { key: "a", code: "KeyA", target: view.surface, preventDefault() {} });
    view.root.dispatch("paste", { target: view.surface, preventDefault() {}, clipboardData: { getData: () => "secret" } });
  };
  const typed = () => sent().filter((f) => f.kind === KIND.key || f.kind === KIND.text).length;
  type();
  const each = typed();
  assert.ok(each > 0, "a key reached no page with no sign-in");

  view.onMessage(ask(SIGN_IN));
  view.dialogPassword.focus();
  view.onMessage(message(KIND.dialog, { dialog: null }));
  assert.notEqual(doc.activeElement, view.surface);
  assert.notEqual(doc.activeElement, view.dialogPassword);
  type();
  assert.equal(typed(), each, "the rest of a password was typed into the page");
  view.root.dispatch("pointerdown");
  type();
  assert.equal(typed(), 2 * each, "after a click the page takes no keys");

  // ANOTHER IN ITS PLACE takes no focus from it, nor the rest of what is typed.
  view.onMessage(ask({ ...SIGN_IN, id: 11 }));
  view.dialogPassword.focus();
  view.onMessage(ask({ ...SIGN_IN, id: 12, url: "https://other.example" }));
  assert.notEqual(doc.activeElement, view.dialogPassword);
  assert.notEqual(doc.activeElement, view.dialogUser);

  // ONE THIS PERSON ANSWERED gives the page its keys back.
  view.root.dispatch("pointerdown");
  view.dialogPassword.focus();
  press(view, "Sign in");
  view.onMessage(message(KIND.dialog, { dialog: null }));
  assert.equal(doc.activeElement, view.surface);
});

test("a sign-in too long to send, or to no site, is not sent or shown", () => {
  const { view } = connected();
  view.onMessage(message(KIND.input, { held: true }));
  view.onMessage(ask({ ...SIGN_IN, url: "" }));
  assert.equal(view.root.classList.contains("asking"), false);
  view.onMessage(ask(SIGN_IN));
  view.dialogUser.value = "someone";
  view.dialogPassword.value = "é".repeat(1025);
  view.dialogButtons.children[1].focus();
  press(view, "Sign in");
  assert.deepEqual(sent(), []);

  // NOT SENT, IT IS NOT ANSWERED: gone while its person still types, the page takes no key of it.
  assert.equal(doc.activeElement, view.dialogPassword);
  view.dialogUser.value = "é".repeat(1025);
  press(view, "Sign in");
  assert.equal(doc.activeElement, view.dialogUser);
  view.onMessage(message(KIND.dialog, { dialog: null }));
  assert.notEqual(doc.activeElement, view.surface);

  // NOR IS ONE EDITED SINCE IT WAS SENT.
  view.onMessage(ask({ ...SIGN_IN, id: 21 }));
  view.dialogPassword.focus();
  press(view, "Sign in");
  assert.equal(view.astray, false, "an answer sent leaves the page without its keys");
  view.dialogPassword.focus();
  view.dialogPassword.dispatch("input");
  view.onMessage(message(KIND.dialog, { dialog: null }));
  assert.notEqual(doc.activeElement, view.surface);
});

test("while a dialog is open no key is the page's, and a key still held answers nothing", async () => {
  const { view } = connected();
  view.onMessage(message(KIND.input, { held: true }));
  view.draw(screen());
  await settle();
  const key = (k, repeat = false) => {
    let stopped = false;
    view.root.dispatch("keydown", { key: k, code: k, repeat, target: view.surface, preventDefault() {
      stopped = true;
    } });
    return stopped;
  };
  key("Tab");
  const before = sent().length;
  assert.ok(before > 0, "a key reached no page with no dialog open");
  view.onMessage(ask({ ...CONFIRM, type: "alert" }));
  key("Tab");
  assert.equal(key("Enter", true), true, "a held Enter would press OK");
  assert.equal(key("Enter"), false);
  assert.equal(sent().length, before);
});

test("a page that opened with a dialog is not a view with no picture", () => {
  const { view, ended } = connected();
  view.onMessage(message(KIND.pages, { pages: [{ id: "p", url: "u", title: "t", watched: true }] }));
  view.onMessage(ask(CONFIRM));
  tick(DISPLAY_WAIT * 2);
  assert.equal(ended().length, 0);
  view.onMessage(message(KIND.dialog, { dialog: null }));
  tick(DISPLAY_WAIT + 2 * STEP + 20);
  assert.equal(ended().length, 1);
});

test("a dialog of no kind it knows, or naming none, is not shown", () => {
  const { view } = connected();
  for (const d of [null, { ...CONFIRM, type: "toString" }, { ...CONFIRM, id: 0 }, { ...CONFIRM, page: "" }]) {
    view.onMessage(ask(d));
    assert.equal(view.root.classList.contains("asking"), false);
  }
  view.onMessage(ask({ ...CONFIRM, type: "beforeunload", message: "stay, or else" }));
  assert.equal(view.dialogFrom.textContent, "Leave this page?");
  assert.equal(view.dialogMessage.textContent.includes("or else"), false);
  assert.equal(view.dialogMessage.textContent, "Changes you made on shop.example may not be saved.");
  assert.deepEqual(buttons(view).map((b) => b.textContent), ["Stay", "Leave"]);
});

test("a press begun on one dialog answers no other, and a held Escape none", () => {
  const { view } = connected();
  view.onMessage(message(KIND.input, { held: true }));
  view.onMessage(ask(CONFIRM));
  const ok = buttons(view)[1];
  view.onMessage(ask({ ...CONFIRM, id: 8 }));
  ok.dispatch("click");
  view.root.dispatch("keydown", { key: "Escape", repeat: true, target: view.surface, preventDefault() {} });
  view.root.dispatch("keydown", { key: "Escape", target: view.pagesSelect, preventDefault() {} });
  assert.deepEqual(sent(), []);
  press(view, "OK");
  assert.deepEqual(sent().map((f) => f.value.id), [8]);
});

test("what one person typed into a prompt is not the next one's to read", () => {
  const { view } = connected();
  view.onMessage(message(KIND.input, { held: true }));
  view.onMessage(ask({ ...CONFIRM, type: "prompt", text: "before" }));
  view.dialogText.value = "secret";
  view.onMessage(message(KIND.input, { held: false }));
  assert.equal(view.dialogText.value, "before");
  assert.equal(view.dialogText.readOnly, true);
  view.onMessage(message(KIND.input, { held: true }));
  assert.equal(view.dialogText.readOnly, false);
  view.dialogText.value = "secret";
  FakeSocket.last.close();
  assert.equal(view.dialogText.value, "");
  assert.equal(view.root.classList.contains("asking"), false);
});

test("a press the page saw begin is ended when a dialog opens, and another page's picture is not shown", async () => {
  const { view } = connected();
  view.onMessage(message(KIND.input, { held: true }));
  view.draw(screen());
  await settle();
  view.surface.setPointerCapture = () => {};
  view.onPointer({ pointerType: "mouse", pointerId: 1, button: 0, buttons: 1, clientX: 5, clientY: 5, preventDefault() {} }, "down");
  view.onMessage(ask(CONFIRM));
  assert.deepEqual(sent().map((f) => f.value.type), ["down", "up"]);
  assert.equal(view.root.classList.contains("showing"), true);
  view.onMessage(ask({ ...CONFIRM, page: "other" }));
  assert.equal(view.root.classList.contains("showing"), false);
  // A FRAME OF THE FIRST PAGE, decoded late, is not shown under the other's dialog.
  view.draw(screen());
  await settle();
  assert.equal(view.root.classList.contains("showing"), false);
  view.focusMirror();
  assert.equal(view.field, null, "a field was raised over a dialog");
  // BACK ON THE FIRST PAGE, whose picture may never be sent again.
  view.onMessage(message(KIND.dialog, { dialog: null }));
  assert.equal(view.root.classList.contains("showing"), true);
  assert.equal(doc.activeElement, view.surface);
});

test("a dialog takes no focus from a person choosing another page", () => {
  const { view } = connected();
  view.onMessage(message(KIND.input, { held: true }));
  view.pagesSelect.focus();
  view.onMessage(ask(CONFIRM));
  assert.equal(doc.activeElement, view.pagesSelect);
  view.onMessage(message(KIND.dialog, { dialog: null }));
  assert.equal(doc.activeElement, view.pagesSelect);
});

test("a viewer is told while clicks do not reach the page, and no longer", () => {
  const { view } = connected();
  const told = () => view.root.classList.contains("unheard");
  view.onMessage(message(KIND.focus, { tag: "", unheard: true }));
  assert.equal(told(), true);
  view.onMessage(message(KIND.focus, { tag: "" }));
  assert.equal(told(), false);
  view.onMessage(message(KIND.focus, { tag: "", unheard: true }));
  FakeSocket.last.close();
  assert.equal(told(), false);
});

// at is an event as a browser gives it, made now.
const at = (ev = {}) => ({ timeStamp: performance.now(), detail: 0, ...ev });

test("an account is chosen by the one holding input, and none by a key", () => {
  const { view } = connected();
  const account = (at, name, email, provider, fresh) => ({ at, name, email, provider, new: fresh });
  const accounts = [account(0, "One", "one@b.example", "b.example", true), account(2, "", "two@c.example", "c.example", false)];
  view.onMessage(ask({ page: "p", id: 9, type: "accounts", url: "https://a.example/", message: "Sign in to a.example", text: "", accounts }));
  const offered = () => view.dialogAccounts.children;
  assert.equal(view.dialogFrom.textContent, "Choose an account");
  assert.match(view.dialogMessage.textContent, /^Sign in to a\.example\n\nWith an account you have not used here before, b\.example shares/);
  assert.deepEqual(offered().map((b) => b.textContent), ["One\none@b.example\nb.example", "two@c.example\nc.example"]);
  view.onMessage(message(KIND.input, { held: false }));
  assert.deepEqual(offered().map((b) => b.disabled), [true, true], "a viewer without input can press an account");
  tick(1000);
  offered()[1].dispatch("click", at());
  assert.deepEqual(sent(), [], "a viewer without input chose");

  // A KEY MEANT FOR THE PAGE CHOOSES NOBODY'S ACCOUNT: the button it would press is the one that cancels.
  view.onMessage(message(KIND.input, { held: true }));
  assert.deepEqual(buttons(view).map((b) => b.textContent), ["Cancel"]);
  assert.equal(doc.activeElement, buttons(view)[0]);
  assert.deepEqual(offered().map((b) => b.disabled), [false, false]);
  tick(600);
  offered()[1].dispatch("click", at());
  press(view, "Cancel");
  assert.deepEqual(sent(), [
    { kind: KIND.answer, value: { page: "p", id: 9, accept: true, text: "", account: 2 } },
    { kind: KIND.answer, value: { page: "p", id: 9, accept: false, text: "" } },
  ]);

  view.onMessage(ask({ page: "p", id: 10, type: "accounterror", url: "https://a.example/", message: "Refused", text: "" }));
  assert.equal(offered().length, 0);
  assert.equal(view.dialogFrom.textContent, "The sign-in did not work");
  press(view, "OK");
  assert.deepEqual(sent().slice(2), [{ kind: KIND.answer, value: { page: "p", id: 10, accept: true, text: "" } }]);

  view.onMessage(ask({ page: "p", id: 11, type: "accounts", url: "https://a.example/", message: "", text: "", accounts }));
  view.onMessage(message(KIND.dialog, { dialog: null }));
  assert.equal(offered().length, 0);
});

test("a click meant for the page chooses no account that opened under it", () => {
  const { view } = connected();
  const accounts = [{ at: 0, name: "One", email: "one@b.example", provider: "b.example", new: false }];
  view.onMessage(message(KIND.input, { held: true }));
  view.onMessage(ask({ page: "p", id: 9, type: "accounts", url: "https://a.example/", message: "", text: "", accounts }));
  const one = view.dialogAccounts.children[0];

  // EACH CLICK STARTS THE WAIT AGAIN, so someone clicking on and on chooses nothing.
  for (let i = 0; i < 4; i++) {
    tick(300);
    one.dispatch("click", at());
  }
  assert.deepEqual(sent(), []);
  assert.equal(one.disabled, false);

  // A PRESS BEGUN TOO SOON IS NONE, however late it ends, and gives the account no focus.
  const press = (hold) => {
    let focused = true;
    one.dispatch("pointerdown", at());
    one.dispatch("mousedown", at({ preventDefault: () => (focused = false) }));
    tick(hold);
    one.dispatch("click", at({ detail: 1 }));
    return focused;
  };
  tick(400);
  assert.equal(press(300), false);
  assert.deepEqual(sent(), []);

  tick(600);
  assert.equal(press(50), true);
  assert.deepEqual(sent(), [{ kind: KIND.answer, value: { page: "p", id: 9, accept: true, text: "", account: 0 } }]);

  // A KEY HELD ACROSS THE WAIT, repeating or not, began before it.
  view.onMessage(ask({ page: "p", id: 12, type: "accounts", url: "https://a.example/", message: "", text: "", accounts }));
  let held = view.dialogAccounts.children[0];
  tick(400);
  held.dispatch("keydown", at({ key: " " }));
  tick(300);
  held.dispatch("keydown", at({ key: " ", repeat: true }));
  held.dispatch("click", at());
  assert.equal(sent().length, 1);

  // THAT KEY IS OVER: a click of none, as assistive technology makes one, is judged alone.
  const by = view.dialogAccounts.children[0];
  tick(600);
  by.dispatch("click", at());
  assert.equal(sent().length, 2);
  FakeSocket.last.sent.pop();

  // NOR DOES ANOTHER KEY MAKE IT A LATER ONE'S.
  view.onMessage(ask({ page: "p", id: 15, type: "accounts", url: "https://a.example/", message: "", text: "", accounts }));
  held = view.dialogAccounts.children[0];
  held.dispatch("keydown", at({ key: " " }));
  tick(600);
  held.dispatch("keydown", at({ key: "Shift" }));
  held.dispatch("click", at());
  assert.equal(sent().length, 1);

  // A PRESS A BUSY PAGE HANDLED LATE began when it was made.
  view.onMessage(ask({ page: "p", id: 16, type: "accounts", url: "https://a.example/", message: "", text: "", accounts }));
  held = view.dialogAccounts.children[0];
  const early = at({ detail: 1 });
  tick(600);
  held.dispatch("pointerdown", early);
  held.dispatch("click", at({ detail: 1 }));
  assert.equal(sent().length, 1);

  // HIDDEN BY ITS EMBEDDER AND SHOWN AGAIN, it has been in front of nobody either.
  tick(5000);
  watched.find((w) => w.el === view.stage).told();
  held.dispatch("click", at());
  assert.equal(sent().length, 1);

  // A LIST THAT CAME WHILE NOBODY LOOKED has been in front of nobody.
  view.onMessage(ask({ page: "p", id: 13, type: "accounts", url: "https://a.example/", message: "", text: "", accounts }));
  tick(5000);
  doc.dispatch("visibilitychange");
  held = view.dialogAccounts.children[0];
  held.dispatch("click", at());
  assert.equal(sent().length, 1);

  // NOR ONE WHOSE PERSON HAD NO INPUT.
  tick(5000);
  view.onMessage(message(KIND.input, { held: false }));
  view.onMessage(message(KIND.input, { held: true }));
  held.dispatch("click", at());
  assert.equal(sent().length, 1);

  // A KEY PRESSED ON IT AFTER A PRESS NOT TAKEN is one of its own.
  view.onMessage(ask({ page: "p", id: 10, type: "accounts", url: "https://a.example/", message: "", text: "", accounts }));
  const next = view.dialogAccounts.children[0];
  next.dispatch("pointerdown", at());
  tick(600);
  next.dispatch("keydown", at({ key: " " }));
  next.dispatch("click", at());
  assert.equal(sent().length, 2);

  // A PRESS NOT TAKEN IS OVER: a click of no press, as assistive technology makes one, is judged alone.
  view.onMessage(ask({ page: "p", id: 14, type: "accounts", url: "https://a.example/", message: "", text: "", accounts }));
  const last = view.dialogAccounts.children[0];
  last.dispatch("pointerdown", at());
  last.dispatch("click", at({ detail: 1 }));
  assert.equal(sent().length, 2);
  tick(600);
  last.dispatch("click", at());
  assert.equal(sent().length, 3);

  view.onMessage(ask({ page: "p", id: 11, type: "accounts", url: "https://a.example/", message: "Sign in", text: "", accounts: [] }));
  assert.match(view.dialogMessage.textContent, /None of the accounts can be shown here\.$/);
});

// A FINGER'S TAP THROUGH THE VIEW (#1347): it is counted as it is sent, and matched to the field.
function touching() {
  const { view } = connected();
  view.onMessage(message(KIND.input, { held: true }));
  view.meta = { ...META, width: 400, height: 800 };
  const rect = { left: 0, top: 0, right: 400, bottom: 800, width: 400, height: 800 };
  view.canvas.getBoundingClientRect = () => rect;
  view.stage.getBoundingClientRect = () => rect;
  const tap = (x, y) => {
    const t = { clientX: x, clientY: y, identifier: 1 };
    view.onTouch({ preventDefault() {}, touches: [t], changedTouches: [t] }, "start");
    view.onTouch({ preventDefault() {}, touches: [], changedTouches: [t] }, "end");
  };
  const report = (v) => view.onFocus(v.tag ? { ...v, page: META.page, doc: META.doc } : v);
  const swipe = () => {
    const at = (y) => ({ clientX: 200, clientY: y, identifier: 1 });
    view.onTouch({ preventDefault() {}, touches: [at(600)], changedTouches: [at(600)] }, "start");
    view.onTouch({ preventDefault() {}, touches: [at(300)], changedTouches: [at(300)] }, "move");
    view.onTouch({ preventDefault() {}, touches: [], changedTouches: [at(300)] }, "end");
  };
  return { view, tap, report, swipe };
}

const PASSWORD = { tag: "input", type: "password", autocomplete: "current-password", boxes: [[20, 30, 100, 20]] };

test("a tap away from a password field the page already had focused does not raise it", () => {
  const { view, tap, report } = touching();
  report({ ...PASSWORD, touches: 0 });
  tap(20, 200);
  assert.equal(view.touches, 1);
  assert.notEqual(view.field.type, "password", "a plain field until the page answers the tap");
  report({ ...PASSWORD, touches: 0 });
  assert.notEqual(view.field.type, "password", "a report from before the tap changes nothing");
  report({ ...PASSWORD, touches: 1 });
  assert.equal(view.field, null, "and the tap is over");
});

test("a tap on the password field raises it, at once when it was already focused", () => {
  const { view, tap, report } = touching();
  tap(40, 40);
  report({ ...PASSWORD, touches: 1 });
  assert.equal(view.field.type, "password");
  const field = view.field;
  tap(40, 40);
  assert.equal(view.field, field, "the field being typed in is kept");
  assert.equal(view.arm.state.phase, "confirmed");
});

test("where a field was before the tap raises nothing: a password field no tap has shown waits for the report", () => {
  const { view, tap, report } = touching();
  report({ ...PASSWORD, touches: 0 });
  tap(40, 40);
  assert.notEqual(view.field.type, "password", "the picture may have scrolled since");
  report({ ...PASSWORD, boxes: [[20, 500, 100, 20]], touches: 1 });
  assert.equal(view.field, null);
});

test("a tap elsewhere, then on the password field before the page answered, never leaves a plain field confirmed", () => {
  const { view, tap, report } = touching();
  tap(40, 40);
  report({ ...PASSWORD, touches: 1 });
  tap(20, 200);
  tap(40, 40);
  assert.notEqual(view.field.type, "password");
  assert.equal(view.arm.state.phase, "waiting");
  report({ ...PASSWORD, touches: 3 });
  assert.equal(view.field.type, "password");
});

test("a tap the page never had confirms no field, though the page focused the one under it (#2504)", () => {
  const { view, tap, report } = touching();
  tap(40, 40);
  report({ ...PASSWORD, touches: 1, dropped: 1 });
  assert.equal(view.field, null);
  tap(40, 40);
  report({ ...PASSWORD, touches: 2, dropped: 1 });
  assert.equal(view.field.type, "password", "the next tap, which the page had, is answered");
  tap(20, 200);
  report({ ...PASSWORD, touches: 3, dropped: 1 });
  assert.equal(view.field, null);
});

test("a tap the page never had is over on another document's report", () => {
  const { view, tap, report } = touching();
  tap(40, 40);
  report({ ...PASSWORD, touches: 1 });
  tap(40, 40);
  view.onFocus({ ...PASSWORD, page: META.page, doc: META.doc + 1, touches: 2, dropped: 2 });
  assert.equal(view.field, null, "the page went to another document, which had not the tap");
});

test("a waiting tap before a swipe the page never had is over", () => {
  const { view, tap, report, swipe } = touching();
  tap(40, 40);
  swipe();
  report({ tag: "input", type: "text", boxes: [[20, 30, 100, 20]], touches: 2, dropped: 2 });
  assert.equal(view.field, null);
});

test("a field a tap has shown is kept through a later touch the page never had", () => {
  const { view, tap, report, swipe } = touching();
  tap(40, 40);
  report({ ...PASSWORD, touches: 1 });
  swipe();
  report({ ...PASSWORD, touches: 2, dropped: 2 });
  assert.equal(view.field.type, "password");
});

test("a plain field no report has confirmed is not one being typed in: the next tap on it waits too", () => {
  const { view, tap, report } = touching();
  const plain = { tag: "input", type: "text", boxes: [[20, 30, 100, 20]] };
  tap(40, 40);
  report({ ...plain, touches: 0 });
  tap(40, 40);
  assert.equal(view.arm.state.phase, "waiting");
  report({ ...plain, touches: 2 });
  assert.equal(view.arm.state.phase, "confirmed");
  tap(40, 40);
  assert.equal(view.arm.state.phase, "confirmed", "once shown for the page's field, a tap on it keeps it");
});

test("a password field swiped under the last tap is not what that tap landed on", () => {
  const { view, tap, report, swipe } = touching();
  tap(40, 40);
  swipe();
  assert.equal(view.touches, 2);
  report({ ...PASSWORD, touches: 2 });
  assert.equal(view.field, null);
  tap(40, 40);
  report({ ...PASSWORD, touches: 3 });
  swipe();
  report({ ...PASSWORD, boxes: [[20, 500, 100, 20]], touches: 4 });
  assert.equal(view.field.type, "password", "one already shown is kept through a swipe");
});

test("the keyboard button takes the tap's own field for the page's, no longer provisional", () => {
  const { view, tap, report } = touching();
  tap(40, 40);
  const field = view.field;
  report({ tag: "input", type: "text", inputmode: "numeric", boxes: [], touches: 0 });
  view.focusMirror();
  assert.equal(view.field, field);
  assert.equal(field.dataset.provisional, undefined);
  assert.equal(field.getAttribute("inputmode"), "numeric");
});

test("the keyboard button makes its field anew for the page's, never one shaped for another", () => {
  const { view, tap, report } = touching();
  tap(20, 200);
  report({ ...PASSWORD, touches: 0 });
  assert.notEqual(view.field.type, "password");
  view.focusMirror();
  assert.equal(view.field.type, "password");
});

test("a tap on a button puts the keyboard away as soon as the page says nothing is focused", () => {
  const { view, tap, report } = touching();
  tap(20, 200);
  assert.ok(view.field);
  report({ tag: "", touches: 1 });
  assert.equal(view.field, null);
});

test("an engine that counts no touches keeps what it had", () => {
  const { view, tap, report } = touching();
  const { boxes, ...old } = PASSWORD;
  tap(20, 200);
  report({ tag: "" });
  assert.ok(view.field, "a report of nothing cannot be told from one before the tap");
  report(old);
  assert.equal(view.field.type, "password");
});

// OVER THE PAGE'S OWN FIELD (#2599): placing drives a view 400 by 800 whose picture is drawn where the
// view puts it, and whose phone's keyboard comes and goes with keys.
function placing() {
  const vv = { width: 400, height: 800, offsetTop: 0, told: [], addEventListener(_, f) {
    this.told.push(f);
  } };
  globalThis.window.visualViewport = vv;
  const t = touching();
  const { view } = t;
  const stage = { height: 800 };
  view.canvas.width = 400;
  view.canvas.height = 800;
  view.stage.getBoundingClientRect = () => ({ left: 0, top: 0, right: 400, bottom: stage.height, width: 400, height: stage.height });
  for (const [client, style] of [["clientWidth", "width"], ["clientHeight", "height"]]) {
    Object.defineProperty(view.canvas, client, { get: () => parseFloat(view.canvas.style[style]) });
  }
  view.canvas.getBoundingClientRect = () => {
    // ZOOMED ABOUT ITS MIDDLE, as its surface's transform has it.
    const { scale, y } = view.zoom;
    const width = parseFloat(view.canvas.style.width);
    const height = parseFloat(view.canvas.style.height) * scale;
    const top = (stage.height - height) / 2 + view.hold + view.slide + y;
    return { left: 0, top, right: width, bottom: top + height, width, height };
  };
  view.say("");
  // THE BAR AND THE BOX over the picture's foot, lifted as the view lifts them.
  const up = (el) => parseFloat(/-[\d.]+/.exec(el.style.transform || "")?.[0] || 0);
  view.root.getBoundingClientRect = () => ({ bottom: stage.height });
  view.bar.getBoundingClientRect = () => ({ top: stage.height - (on("typing") && !on("placed") ? 96 : 36) + up(view.bar) });
  view.fit();
  const keys = (height, shrinks = false) => {
    vv.height = 800 - height;
    stage.height = shrinks ? 800 - height : 800;
    view.fit();
    vv.told.forEach((f) => f());
  };
  function on(c) {
    return view.root.classList.contains(c);
  }
  const box = () => ["left", "top", "width", "height"].map((k) => Math.round(parseFloat(view.mirrorWrap.style[k]) * 1000) / 1000);
  return { ...t, vv, keys, box, on, stageOf: () => stage };
}

const EMAIL = { tag: "input", type: "email", autocomplete: "", boxes: [[20, 300, 200, 40]] };

test("the field is laid where the tap was, then over the page's own as each report says", () => {
  const { tap, report, box, on } = placing();
  tap(100, 310);
  assert.equal(on("placed"), true, "never a box under the picture first");
  assert.deepEqual(box(), [40, 294, 120, 32]);
  report({ ...EMAIL, touches: 1 });
  assert.deepEqual(box(), [20, 300, 200, 40]);
  report({ ...EMAIL, boxes: [[20, 250, 200, 40]], touches: 1 });
  assert.deepEqual(box(), [20, 250, 200, 40], "it follows the page's field");
});

test("a field that is off the picture, too small or in no known place is the one a person sees", () => {
  for (const boxes of [[[20, 900, 200, 40]], [[20, 300, 2, 2]], undefined, [], [[20, 300, NaN, 40]]]) {
    const { view, tap, report, on, box } = placing();
    tap(100, 310);
    report({ ...EMAIL, touches: 1 });
    const field = view.field;
    assert.equal(on("placed"), true);
    report({ ...EMAIL, boxes, touches: 1 });
    assert.equal(on("placed"), false, JSON.stringify(boxes));
    assert.ok(Number.isNaN(box()[0]), "its place taken back");
    assert.equal(view.field, field, "the same field, still typed into");
    assert.equal(doc.activeElement, field);
    report({ ...EMAIL, touches: 1 });
    assert.equal(on("placed"), true, "and over the page's again once it can be");
  }
});

test("a picture zoomed by the person has no field over it, and the keyboard button's field has no place", () => {
  const { view, tap, report, on } = placing();
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  view.zoom = { scale: 2, x: 0, y: 0 };
  view.applyZoom();
  assert.equal(on("placed"), false);

  const other = placing();
  other.view.keyboard.dispatch("click");
  assert.equal(other.on("typing"), true);
  assert.equal(other.on("placed"), false);
});

test("a password's field is made anew under the tap that asked for it, focused before the old one goes", () => {
  const { view, tap, report } = placing();
  tap(40, 40);
  const plain = view.field;

  let oldThere = null;
  const make = doc.createElement;
  doc.createElement = (tag) => {
    const el = make(tag);
    const focus = el.focus.bind(el);
    el.focus = () => {
      oldThere = plain.parentNode !== null;
      focus();
    };
    return el;
  };
  report({ ...PASSWORD, touches: 1 });
  assert.notEqual(view.field, plain);
  assert.equal(view.field.type, "password");
  assert.equal(oldThere, true, "the keyboard is never without a field");
  assert.equal(doc.activeElement, view.field);
  assert.equal(plain.parentNode, null);

  // WHAT THE OLD ONE SAYS LATE IS NOBODY'S, and what it was typed is not sent again.
  plain.value = SENTINEL + "b";
  plain.dispatch("input", { inputType: "insertText", data: "b" });
  assert.deepEqual(typed(), []);

  const field = view.field;
  report({ ...PASSWORD, touches: 1 });
  assert.equal(view.field, field, "once");
});

test("a field no tap was on, or being composed in, is never made anew", () => {
  const { view, tap, report } = placing();
  tap(40, 300);
  const plain = view.field;
  report({ ...PASSWORD, touches: 1 });
  assert.notEqual(view.field?.type, "password", "the tap was elsewhere");
  assert.equal(plain.parentNode, null);

  const other = placing();
  other.tap(40, 40);
  const composing = other.view.field;
  composing.dispatch("compositionstart");
  assert.equal(other.on("composing"), true, "what is composed is seen");
  other.report({ ...PASSWORD, touches: 1 });
  assert.equal(other.view.field, composing);
  assert.equal(composing.type, "password", "changed in place");
  composing.value = SENTINEL + "x";
  composing.dispatch("compositionend");
  assert.equal(other.on("composing"), false);

  for (const up of [true, false]) {
    const email = placing();
    email.tap(100, 310);
    const first = email.view.field;
    if (up) {
      email.keys(300);
    }
    email.report({ ...EMAIL, touches: 1 });
    assert.equal(email.view.field === first, up, "a field the platform fills nothing in is changed in place once it has its keyboard");
    assert.equal(doc.activeElement, email.view.field);
    assert.equal(email.view.field.type, "email");
  }
});

test("the picture keeps its size under the keyboard and slides only as far as the field needs", () => {
  for (const shrinks of [false, true]) {
    const { view, tap, report, keys, box } = placing();
    tap(100, 720);
    report({ ...EMAIL, boxes: [[20, 700, 200, 40]], touches: 1 });
    keys(300, shrinks);
    assert.equal(view.canvas.style.height, "800px", "the size it had");
    assert.equal(view.slide, 500 - 16 - 740);
    assert.deepEqual(box(), [20, 444, 200, 40], "above the keyboard");

    report({ ...EMAIL, boxes: [[20, 300, 200, 40]], touches: 1 });
    assert.equal(view.slide, 0, "none where it is seen already");

    // TYPING ENDS, and the picture waits for the keyboard to go.
    report({ tag: "", touches: 1 });
    assert.equal(view.field, null);
    keys(300, shrinks);
    assert.equal(view.canvas.style.height, "800px");
    tick(700);
    assert.equal(view.canvas.style.height, shrinks ? "500px" : "800px", "a stage still short then is fitted");
  }
});

test("a field as tall as the page is typed into where it was tapped", () => {
  const { view, tap, report, keys } = placing();
  tap(100, 700);
  report({ ...EMAIL, tag: "textarea", type: "", boxes: [[0, 0, 400, 800]], touches: 1 });
  keys(300);
  assert.equal(view.slide, 500 - 16 - 716);
});

test("the keyboard is offered where a tap brought none or it was put away, and asked for with a new field", () => {
  const { view, tap, report, keys, on } = placing();
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  assert.equal(on("nokeys"), false);
  tick(1100);
  assert.equal(on("nokeys"), true, "none came");
  assert.equal(on("quiet"), false);

  const old = view.field;
  view.keyboard.dispatch("click");
  assert.notEqual(view.field, old, "one already focused raises nothing");
  assert.equal(view.field.type, "email");
  assert.equal(doc.activeElement, view.field);
  assert.equal(on("placed"), true);
  keys(300);
  tick(1100);
  assert.equal(on("nokeys"), false);
  assert.equal(on("quiet"), true, "nothing to say, nothing in the way");

  keys(0);
  assert.equal(on("nokeys"), true, "put away with the field still theirs");
  report({ tag: "", touches: 1 });
  assert.equal(on("nokeys"), false);
});

test("a phone turned on its side has not raised a keyboard", () => {
  const { vv, view } = placing();
  vv.width = 800;
  vv.height = 400;
  vv.told.forEach((f) => f());
  assert.equal(view.keysUp(), false);
});

test("the bar is there while it says or offers something, and only then", () => {
  const { view, on } = placing();
  assert.equal(on("quiet"), true);
  view.say("Reconnecting");
  assert.equal(on("quiet"), false);
  view.say("");
  assert.equal(on("quiet"), true);
  view.onPages({ pages: [{ id: "a", title: "A" }, { id: "b", title: "B" }] });
  assert.equal(on("quiet"), false, "two pages to choose from");
  view.onPages({ pages: [{ id: "a", title: "A" }] });
  assert.equal(on("quiet"), true);
});

test("a finger on the field is the page's, but for one that rests on it", () => {
  const { view, tap, report } = placing();
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  const touches = () => sent().filter((f) => f.kind === KIND.touch).map((f) => f.value.type);
  const before = touches().length;
  let prevented = [];
  const ev = (y, down) => {
    const t = { clientX: 100, clientY: y, identifier: 7 };
    return { touches: down ? [t] : [], changedTouches: [t], cancelable: true, preventDefault: () => prevented.push(y) };
  };
  view.field.dispatch("touchstart", ev(320, true));
  assert.deepEqual(prevented, [], "the platform may still take it");
  view.field.dispatch("touchmove", ev(220, true));
  view.field.dispatch("touchend", ev(220, false));
  assert.deepEqual(touches().slice(before), ["start", "move", "end"]);
  assert.deepEqual(prevented, [220, 220]);

  prevented = [];
  const rested = touches().length;
  view.field.dispatch("touchstart", ev(320, true));
  tick(500);
  view.field.dispatch("touchend", ev(320, false));
  assert.deepEqual(touches().slice(rested), ["start", "cancel"], "its menu's, and no tap of the page's");
  assert.deepEqual(prevented, []);
});

test("an ended view takes back what it laid over the page", () => {
  const { view, tap, report, on } = placing();
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  view.end(4000);
  assert.equal(view.field, null);
  assert.equal(on("placed"), false);
  assert.equal(on("nokeys"), false);
  tick(2000);
  assert.equal(on("typing"), false, "and no timer of it brings anything back");
});

test("a field of a document no longer shown is not laid over the next one", () => {
  const { view, tap, report, on } = placing();
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  assert.equal(on("placed"), true);
  view.meta = { ...view.meta, doc: 2 };
  view.layout();
  assert.equal(on("placed"), false);
});

test("the field keeps its place on a page whose picture changes shape", async () => {
  const { view, tap, report, box } = placing();
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  decode = () => Promise.resolve({ width: 400, height: 1600, close() {} });
  view.draw({ jpeg: new Uint8Array([0xff, 0xd8]), meta: { ...META, width: 400, height: 1600 } });
  await settle();
  assert.equal(box()[1], 150);
});

test("the keyboard's button waits for the keyboard, and goes when it comes", () => {
  const { view, tap, report, keys, on } = placing();
  tap(100, 310);
  tick(1100);
  assert.equal(on("nokeys"), false, "the page has not said yet whether it has a field there");
  report({ ...EMAIL, touches: 1 });
  assert.equal(on("nokeys"), true);
  keys(300);
  assert.equal(on("nokeys"), false);

  const early = placing();
  early.tap(100, 310);
  early.report({ ...EMAIL, touches: 1 });
  early.keys(0);
  assert.equal(early.on("nokeys"), false, "a view that only scrolled put no keyboard away");

  // THE FIELD A PERSON SEES has its button beside it, as before.
  report({ ...EMAIL, boxes: [], touches: 1 });
  assert.equal(on("placed"), false);
  assert.equal(on("quiet"), false);
  assert.ok(view.field);
});

test("an engine that says no places has its field changed in place, and its touches are not the page's", () => {
  const { view, tap, report, on } = placing();
  tap(40, 40);
  const plain = view.field;
  report({ ...PASSWORD, boxes: undefined });
  assert.equal(view.field, plain);
  assert.equal(on("placed"), false);
  assert.equal(on("nokeys"), false);
  assert.equal(on("quiet"), false, "the field a person sees has its button beside it");
  const before = sent().length;
  const t = { clientX: 40, clientY: 700, identifier: 1 };
  view.field.dispatch("touchstart", { touches: [t], changedTouches: [t], cancelable: true, preventDefault() {} });
  view.field.dispatch("touchend", { touches: [], changedTouches: [t], cancelable: true, preventDefault() {} });
  assert.equal(sent().length, before);
});

test("a finger that moved and then rested on the field is still the page's", () => {
  const { view, tap, report } = placing();
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  const before = sent().length;
  const ev = (y, down) => {
    const t = { clientX: 100, clientY: y, identifier: 7 };
    return { touches: down ? [t] : [], changedTouches: [t], cancelable: true, preventDefault() {} };
  };
  view.field.dispatch("touchstart", ev(320, true));
  view.remoteTouch.moved = true;
  tick(500);
  view.field.dispatch("touchend", ev(220, false));
  assert.deepEqual(sent().slice(before).filter((f) => f.kind === KIND.touch).map((f) => f.value.type), ["start", "end"]);
});

test("the box and the button over the picture's foot are above the keyboard, and never over what was tapped", () => {
  const { view, tap, report, keys, on } = placing();
  tap(100, 720);
  report({ ...EMAIL, boxes: [[20, 700, 200, 40]], touches: 1 });
  assert.equal(on("placed"), true);
  report({ ...EMAIL, boxes: [], touches: 1 });
  assert.equal(on("placed"), false);
  assert.equal(view.canvas.style.height, "800px", "the picture keeps its size");
  assert.equal(view.slide, 800 - 96 - 16 - 736);
  assert.equal(view.mirrorWrap.style.transform, "");
  keys(300);
  assert.equal(view.mirrorWrap.style.transform, "translateY(-300px)");
  assert.equal(view.bar.style.transform, "translateY(-300px)");
  assert.equal(view.slide, 500 - 96 - 16 - 736);
  assert.equal(view.canvas.style.height, "800px");
  report({ ...EMAIL, boxes: [[20, 700, 200, 40]], touches: 1 });
  assert.equal(view.mirrorWrap.style.transform, "", "over the page's own, it has a place of its own");
  assert.equal(view.slide, 500 - 16 - 740);
});

test("a picture the person zoomed as they type stays where they put it", () => {
  const { view, tap, report, keys } = placing();
  tap(100, 720);
  report({ ...EMAIL, boxes: [[20, 700, 200, 40]], touches: 1 });
  keys(300);
  const slid = view.slide;
  view.zoom = { scale: 2, x: 0, y: 10 };
  view.zoomedHere = true;
  view.applyZoom();
  assert.equal(view.slide, slid);
});

test("only what stays takes room from the picture", () => {
  const { view, on } = placing();
  view.say("Watching");
  assert.equal(on("stays"), false);
  view.recordingNote.hidden = false;
  view.showBar();
  assert.equal(on("stays"), true);
  view.recordingNote.hidden = true;
  view.showBar();
  assert.equal(on("stays"), false);
  view.onPages({ pages: [{ id: "a", title: "A" }, { id: "b", title: "B" }] });
  assert.equal(on("stays"), true);
  view.onMessage(message(KIND.input, { held: false }));
  assert.equal(on("stays"), false, "the choice is not shown to one who only watches");
});

// finger holds one finger on the picture and says each of its moves.
function finger(view) {
  const at = (x, y) => ({ clientX: x, clientY: y, identifier: 1 });
  const say = (type, x, y) => view.onTouch({ preventDefault() {}, touches: type === "end" || type === "cancel" ? [] : [at(x, y)],
    changedTouches: [at(x, y)] }, type);
  return say;
}

// touchesOf says the types of the touches view sends from now.
function touchesOf(view) {
  const sent = [];
  const real = view.send;
  view.send = function (frame) {
    if (frame && frame[0] === KIND.touch.charCodeAt?.(0)) {
      sent.push(JSON.parse(new TextDecoder().decode(frame.subarray(5))).type);
    }
    return real.call(this, frame);
  };
  return () => sent;
}

const TWO = { pages: [{ id: "a", title: "A" }, { id: "b", title: "B" }] };

test("a choice of pages that appears under a finger takes its room once the finger lifts", () => {
  for (const how of ["end", "cancel"]) {
    const { view, on } = placing();
    const say = finger(view);
    say("start", 100, 700);
    view.onPages(TWO);
    assert.equal(on("tabs"), true);
    assert.equal(on("stays"), false, "the picture keeps its size under it");
    assert.equal(on("quiet"), true, "and nothing is laid over what it presses");
    say("move", 101, 701);
    assert.equal(on("stays"), false);
    say(how, 101, 701);
    assert.equal(on("stays"), true, how);
    say("start", 100, 700);
    view.onPages({ pages: [TWO.pages[0]] });
    assert.equal(on("stays"), true, "nor does it give the room back under one");
    say(how, 100, 700);
    assert.equal(on("stays"), false);
  }
});

test("a choice of pages that appears under a mouse's press waits for its release", () => {
  for (const release of ["up", "lost"]) {
    const { view, on } = placing();
    const mouse = { pointerType: "mouse", pointerId: 7, button: 0, buttons: 1, clientX: 100, clientY: 700, preventDefault() {} };
    view.surface.setPointerCapture = () => {};
    view.onPointer(mouse, "down");
    view.onPages(TWO);
    view.onPointer({ ...mouse, clientX: 101 }, "move");
    assert.equal(on("stays"), false);
    if (release === "up") {
      view.onPointer({ ...mouse, buttons: 0 }, "up");
    } else {
      view.releasePress(7);
    }
    assert.equal(on("stays"), true, release);
  }
});

test("a picture slid for its field does not move under a finger", () => {
  const { view, tap, report, keys } = placing();
  const say = finger(view);
  tap(100, 720);
  report({ ...EMAIL, boxes: [[20, 700, 200, 40]], touches: 1 });
  keys(300);
  const slid = view.slide;
  assert.equal(slid, 500 - 16 - 740);
  say("start", 100, 300);
  say("move", 100, 260);
  report({ ...EMAIL, boxes: [[20, 600, 200, 40]], touches: 1 });
  assert.equal(view.slide, slid, "though the page scrolled the field");
  assert.equal(parseFloat(view.mirrorWrap.style.top), 600 + slid, "which ours follows");
  say("end", 100, 260);
  assert.equal(view.slide, 500 - 16 - 640);
});

// onField is a finger on the unseen field, heard of by the field it began on alone.
function onField(field) {
  return (type, y, others = []) => {
    const at = { clientX: 100, clientY: y, identifier: 1 };
    field.dispatch(`touch${type}`, { touches: type === "end" || type === "cancel" ? others : [at, ...others], changedTouches: [at], preventDefault() {} });
  };
}

test("a finger on a field that goes, or is made anew, under it is still followed to its end", () => {
  const { view, tap, report, on } = placing();
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  const sent = touchesOf(view);
  const finger = onField(view.field);
  finger("start", 310);
  finger("move", 280);
  report({ tag: "", touches: 1 });
  assert.equal(view.field, null);
  view.onPages(TWO);
  assert.equal(on("stays"), false, "the picture waits for it");
  finger("end", 280);
  assert.deepEqual(sent(), ["start", "move", "end"], "the page is not left with a finger down");
  assert.equal(view.remoteTouch, null);
  assert.equal(on("stays"), true);

  // A SECOND TAP while the first's field becomes the password's.
  const two = placing();
  two.tap(100, 310);
  const first = two.view.field;
  const says = touchesOf(two.view);
  const again = onField(first);
  again("start", 310);
  two.report({ ...EMAIL, type: "password", touches: 1 });
  assert.notEqual(two.view.field, first);
  again("end", 310);
  assert.deepEqual(says(), ["start", "end"]);
  assert.equal(doc.activeElement, two.view.field, "and typed into still");
  assert.equal(two.view.field.type, "password");

  // A PINCH that ends there ends here.
  const three = placing();
  three.tap(100, 310);
  three.report({ ...EMAIL, touches: 1 });
  const pinch = onField(three.view.field);
  pinch("start", 310, [{ clientX: 200, clientY: 400, identifier: 2 }]);
  assert.ok(three.view.gesture);
  three.view.endMirror();
  pinch("end", 310);
  assert.equal(three.view.gesture, null);
});

test("a finger that rests on a field replaced under it cancels no later touch", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const { view, tap, report } = placing();
  tap(100, 310);
  const first = onField(view.field);
  first("start", 310);
  report({ ...EMAIL, type: "password", touches: 1 });
  first("end", 310);
  const sent = touchesOf(view);
  finger(view)("start", 100, 500);
  t.mock.timers.tick(450);
  assert.deepEqual(sent(), ["start"]);
});

test("a tap on a picture zoomed before it is above the keyboard each time that grows", () => {
  const { view, tap, keys } = placing();
  view.zoom = { scale: 2, x: 0, y: 0 };
  view.applyZoom();
  tap(100, 720);
  const first = view.slide;
  assert.ok(first < 0, "clear of the box");
  keys(150);
  const partly = view.slide;
  assert.equal(partly, first - 150);
  keys(300);
  assert.equal(view.slide, first - 300);
});

test("a picture zoomed as the person types is not put back as they lift", () => {
  const { view, tap, report, keys } = placing();
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  keys(300);
  assert.equal(view.slide, 0);
  view.surface.getBoundingClientRect = () => ({ left: 0, top: 0, width: 400, height: 800 });
  const at = (y, id) => ({ clientX: 200, clientY: y, identifier: id });
  const two = (type, ...ys) => view.onTouch({ preventDefault() {}, touches: ys.map((y, i) => at(y, i)), changedTouches: [] }, type);
  two("start", 300, 400);
  two("move", 500, 700);
  assert.ok(view.zoom.scale > 1.5);
  const where = view.surface.style.transform;
  two("end");
  assert.equal(view.surface.style.transform, where);
});

test("a tap on the field whose keyboard was put away makes it anew, but in a frame", () => {
  for (const framed of [false, true]) {
    const { view, tap, report, keys, on } = placing();
    globalThis.window.top = framed ? {} : globalThis.window;
    tap(100, 310);
    report({ ...EMAIL, touches: 1 });
    keys(300);
    keys(0);
    assert.equal(on("nokeys"), true);
    const field = view.field;
    tap(100, 310);
    assert.equal(view.field !== field, !framed);
    assert.equal(view.field.type, "email");
    assert.equal(doc.activeElement, view.field);
    assert.equal(on("nokeys"), framed);
    if (framed) {
      view.keyboard.dispatch("click");
      assert.notEqual(view.field, field, "there the button does");
      assert.equal(doc.activeElement, view.field);
    }
  }
});

test("a view its page makes shorter is not taken for a keyboard", () => {
  const { view, tap, report, keys, on } = placing();
  view.keepUntil = 0;
  keys(200, true);
  assert.equal(view.keysUp(), false);
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  view.askedAt = -Infinity;
  view.checkKeys();
  assert.equal(on("nokeys"), true, "so a tap that brought none is offered it");
});

test("a keyboard that never went between two fields is known to have been up", () => {
  const { view, tap, report, vv, keys, on } = placing();
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  keys(300);
  report({ tag: "", touches: 1 });
  assert.equal(view.field, null);
  assert.equal(view.keysSeen, false);
  tap(100, 310);
  report({ ...EMAIL, touches: 2 });
  assert.equal(view.keysSeen, true);
  vv.height = 800;
  vv.told.forEach((f) => f());
  assert.equal(on("nokeys"), true);
});

test("a finger beside the picture holds it only until it lifts", () => {
  const { view, on } = placing();
  const beside = { clientX: 10, clientY: 799, identifier: 5 };
  const mine = { clientX: 100, clientY: 300, identifier: 1 };
  view.onTouch({ preventDefault() {}, touches: [beside, mine], changedTouches: [mine] }, "start");
  view.onTouch({ preventDefault() {}, touches: [beside], changedTouches: [mine] }, "end");
  view.onPages(TWO);
  assert.equal(on("stays"), false);
  view.root.dispatch("touchend", { touches: [] });
  assert.equal(on("stays"), true);
  assert.equal(view.gesture, null, "and the next tap is the page's");
});

test("a picture is fitted anew under no finger, but for one of another size", () => {
  const { view, keys } = placing();
  const say = finger(view);
  say("start", 100, 300);
  keys(300, true);
  assert.equal(view.canvas.style.height, "800px");
  assert.equal(view.canvas.getBoundingClientRect().top, 0, "nor does it move");
  say("end", 100, 300);
  view.endMirror();
  view.keepUntil = 0;
  view.fit();
  assert.equal(view.canvas.style.height, "500px");

  const shorter = placing();
  const hold = finger(shorter.view);
  hold("start", 100, 300);
  shorter.keys(300, true);
  assert.equal(shorter.view.canvas.style.height, "800px");
  hold("cancel", 100, 300);
  assert.equal(shorter.view.canvas.style.height, "500px", "once it lifts");

  const other = placing();
  finger(other.view)("start", 100, 300);
  other.view.canvas.height = 400;
  other.view.fit(true);
  assert.equal(other.view.canvas.style.height, "400px");
});

test("what lies over the picture's foot is lifted from above the safe area", () => {
  const { view, tap, report, keys } = placing();
  globalThis.getComputedStyle = () => ({ paddingBottom: "34px" });
  tap(100, 310);
  report({ ...EMAIL, boxes: [], touches: 1 });
  keys(300);
  assert.equal(view.mirrorWrap.style.transform, "translateY(-266px)");
});

test("the field is over the page's own before it takes the focus", () => {
  const { tap, box, on } = placing();
  const real = El.prototype.focus;
  const at = [];
  El.prototype.focus = function (...args) {
    if (this.id === "mirror-field") {
      at.push([on("placed"), ...box()]);
    }
    return real.apply(this, args);
  };
  try {
    tap(100, 310);
  } finally {
    El.prototype.focus = real;
  }
  assert.deepEqual(at[0], [true, 40, 294, 120, 32], "or a phone scrolls to where it was");
});

test("a field that can no longer be placed is the visible box at once, a finger down or not", () => {
  const { view, tap, report, on, box } = placing();
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  finger(view)("start", 100, 600);
  report({ ...EMAIL, boxes: [], touches: 1 });
  assert.equal(on("placed"), false);
  assert.ok(Number.isNaN(box()[0]), "with no place left over from the page's");
});

test("a field typed into in a zoomed picture stays above the keyboard with no tap to go by", () => {
  for (const how of ["button", "swipe", "nowhere"]) {
    const { view, tap, report, keys } = placing();
    view.zoom = { scale: 2, x: 0, y: 0 };
    view.applyZoom();
    tap(100, 720);
    report({ ...EMAIL, boxes: [[20, 540, 200, 40]], touches: 1 });
    keys(300);
    const where = () => {
      const r = view.canvas.getBoundingClientRect();
      return r.top + (560 / 800) * r.height;
    };
    assert.ok(view.slide < 0 && where() <= 500 - 96, how);
    if (how === "button") {
      view.keyboard.dispatch("click");
    } else {
      if (how === "nowhere") {
        view.focusWord = null;
      }
      const say = finger(view);
      say("start", 100, 200);
      say("move", 100, 150);
      say("end", 100, 150);
      assert.equal(view.tapAt, null);
    }
    assert.ok(where() <= 500 - 96, `${how}: it is at ${where()}`);
    if (how !== "nowhere") {
      report({ ...EMAIL, boxes: [[20, 640, 200, 40]], touches: how === "swipe" ? 2 : 1 });
      const r = view.canvas.getBoundingClientRect();
      assert.ok(r.top + (680 / 800) * r.height <= 500 - 96, `${how}: it follows the page's field`);
    }
  }
});

// focused is a view typed into from the keyboard button, for a field the page focused itself.
function focused(boxes) {
  const t = placing();
  t.report({ ...EMAIL, boxes, touches: 0 });
  t.view.keyboard.dispatch("click");
  assert.equal(t.on("typing"), true);
  return t;
}

test("a picture with nothing to say where to slide stays where it can", () => {
  const { view, report, keys } = focused([[20, 700, 200, 40]]);
  keys(300);
  const slid = view.slide;
  assert.ok(slid < -200);
  report({ ...EMAIL, boxes: [], touches: 0 });
  assert.equal(view.slide, slid, "it stays while the keyboard does");
  keys(0);
  assert.equal(view.canvas.getBoundingClientRect().bottom, 800 - 96, "and is let down to the box as it goes");

  // ZOOMED, a field near the top may bring the picture down, which it cannot keep once it is itself again.
  const two = focused([[20, 100, 200, 40]]);
  two.view.zoom = { scale: 2, x: 0, y: 0 };
  two.view.applyZoom();
  assert.ok(two.view.slide > 100);
  two.report({ ...EMAIL, boxes: [], touches: 0 });
  two.view.zoom = { scale: 1, x: 0, y: 0 };
  two.view.applyZoom();
  assert.equal(two.view.slide, 0);
});

test("an editor as tall as the page keeps the line last tapped above the keyboard", () => {
  for (const how of ["swipe", "button"]) {
    const { view, tap, report, keys } = placing();
    tap(100, 700);
    const boxes = [[0, 0, 400, 800]];
    report({ tag: "textarea", type: "", autocomplete: "", boxes, touches: 1 });
    keys(300);
    const slid = view.slide;
    assert.ok(slid < -200);
    if (how === "button") {
      keys(0);
      view.keyboard.dispatch("click");
      keys(300);
    } else {
      const say = finger(view);
      say("start", 100, 300);
      say("move", 100, 200);
      say("end", 100, 200);
    }
    assert.equal(view.tapAt, null);
    assert.equal(view.slide, slid, how);
    view.endMirror();
    assert.equal(view.typedAt, null, "and says nothing of the next field");
  }
});

test("a tap's own field is not slid to where the last one was", () => {
  const { view, tap, report, keys } = placing();
  tap(100, 720);
  report({ ...EMAIL, boxes: [[20, 700, 200, 40]], touches: 1 });
  keys(300);
  tap(100, 100);
  assert.equal(view.field.dataset.provisional, "1");
  view.tapAt = null;
  view.layout();
  const r = view.canvas.getBoundingClientRect();
  assert.ok(r.top + 300 > 0, `the tapped place is seen, at ${r.top + 332}`);
  assert.notEqual(view.slide, 500 - 96 - 16 - 740);
});

test("the unseen field is over the page's as a keyboard comes under a finger, in the order a browser says so", () => {
  const { view, tap, report, vv, stageOf, box, on } = placing();
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  finger(view)("start", 100, 600);
  stageOf().height = 500;
  vv.height = 500;
  vv.told.forEach((f) => f());
  view.fit();
  assert.equal(view.canvas.getBoundingClientRect().top, 0);
  assert.equal(on("placed"), true);
  assert.deepEqual(box(), [20, 300, 200, 40]);
});

test("a view made narrower with no keyboard still offers one that is put away, or never comes", () => {
  const { view, tap, report, vv, on } = placing();
  const turn = (width, height) => {
    Object.assign(vv, { width, height });
    vv.told.forEach((f) => f());
  };
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  turn(300, 800);
  turn(300, 500);
  assert.equal(on("nokeys"), false);
  turn(300, 800);
  assert.equal(on("nokeys"), true, "put away");

  const next = placing();
  next.tap(100, 310);
  next.report({ ...EMAIL, touches: 1 });
  Object.assign(next.vv, { width: 300, height: 800 });
  next.vv.told.forEach((f) => f());
  next.view.endMirror();
  next.view.keepUntil = 0;
  next.tap(100, 310);
  next.report({ ...EMAIL, touches: 2 });
  next.view.askedAt = -Infinity;
  next.view.checkKeys();
  assert.equal(next.on("nokeys"), true, "a tap that brought none");
});

test("a view turned with its keyboard up says nothing of one until it grows", () => {
  const { view, tap, report, keys, vv, on } = placing();
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  keys(300);
  const turn = (width, height) => {
    Object.assign(vv, { width, height });
    vv.told.forEach((f) => f());
  };
  turn(800, 200);
  view.askedAt = -Infinity;
  view.checkKeys();
  assert.equal(on("nokeys"), false);
  turn(800, 400);
  assert.equal(on("nokeys"), true, "put away");
});

test("a second finger on the field leaves the first its end", () => {
  const { view, tap, report } = placing();
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  const sent = touchesOf(view);
  const field = view.field;
  const [a, b] = [1, 2].map((identifier) => ({ clientX: 100, clientY: 310, identifier }));
  const touch = (type, touches, changed) => field.dispatch(`touch${type}`, { touches, changedTouches: [changed], preventDefault() {} });
  touch("start", [a], a);
  report({ ...EMAIL, boxes: [], touches: 1 });
  touch("start", [a, b], b);
  touch("end", [a], b);
  touch("end", [], a);
  assert.deepEqual(sent(), ["start", "cancel"], "a pinch, and no tap");
  assert.equal(view.remoteTouch, null);
  assert.equal(view.gesture, null);
});

test("a finger that began on a box since taken away is no longer down once it lifts", () => {
  const { view, tap, report } = placing();
  tap(100, 310);
  report({ ...EMAIL, boxes: [], touches: 1 });
  const field = view.field;
  const [box, mine] = [1, 2].map((identifier) => ({ clientX: 100, clientY: 310, identifier }));
  field.dispatch("touchstart", { touches: [box], changedTouches: [box], preventDefault() {} });
  view.onTouch({ preventDefault() {}, touches: [box, mine], changedTouches: [mine] }, "start");
  view.onTouch({ preventDefault() {}, touches: [box], changedTouches: [mine] }, "end");
  view.endMirror();
  assert.equal(view.pressed(), true);
  field.dispatch("touchend", { touches: [], changedTouches: [box], preventDefault() {} });
  assert.equal(view.pressed(), false);
  assert.equal(view.gesture, null);
});

test("a finger on the visible box after one on the unseen field is the box's own", () => {
  const { view, tap, report } = placing();
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  const touch = onField(view.field);
  touch("start", 310);
  touch("cancel", 310);
  report({ ...EMAIL, boxes: [], touches: 1 });
  const sent = touchesOf(view);
  const other = { clientX: 200, clientY: 400, identifier: 2 };
  touch("start", 310, [other]);
  touch("end", 310, [other]);
  assert.equal(view.gesture, null);
  assert.deepEqual(sent(), []);
});

test("fingers lifted in either order leave nothing of the first", () => {
  const { view, tap, report } = placing();
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  const [a, b] = [1, 2].map((identifier) => ({ clientX: 100, clientY: 310, identifier }));
  view.field.dispatch("touchstart", { touches: [a], changedTouches: [a], preventDefault() {} });
  view.onTouch({ preventDefault() {}, touches: [a, b], changedTouches: [b] }, "start");
  view.field.dispatch("touchend", { touches: [b], changedTouches: [a], preventDefault() {} });
  view.onTouch({ preventDefault() {}, touches: [], changedTouches: [b] }, "end");
  assert.equal(view.overField, false);
});

test("a field placed again under a finger is laid where the picture then is", () => {
  const { view, tap, report, vv, stageOf, box } = placing();
  tap(100, 310);
  report({ ...EMAIL, boxes: [], touches: 1 });
  finger(view)("start", 100, 600);
  // THE KEYBOARD IS THERE, and the browser has not said yet that the stage is shorter.
  stageOf().height = 500;
  vv.height = 500;
  vv.told.forEach((f) => f());
  report({ ...EMAIL, touches: 1 });
  assert.equal(view.canvas.getBoundingClientRect().top, 0);
  assert.deepEqual(box(), [20, 300, 200, 40]);
});

test("a tall field no one tapped is slid to by its top", () => {
  for (const [boxes, up] of [[[[20, 520, 300, 260]], 300], [[[20, 600, 200, 100]], 640]]) {
    const { view, keys } = focused(boxes);
    keys(up);
    const top = view.canvas.getBoundingClientRect().top + boxes[0][1];
    assert.ok(top >= 0 && top < 800 - up - 20, `its top is at ${top}`);
  }
});

test("a tap says nothing of a field the page went to by itself", () => {
  const { view, tap, report, keys } = placing();
  const AREA = { tag: "textarea", type: "", autocomplete: "", touches: 1 };
  tap(100, 60);
  report({ ...AREA, boxes: [[20, 40, 300, 40]] });
  keys(300);
  assert.equal(view.slide, 0);
  report({ ...AREA, boxes: [[20, 520, 300, 260]] });
  const top = view.canvas.getBoundingClientRect().top + 520;
  assert.ok(top >= 0 && top < 480, `the next one's top is at ${top}`);
});

test("the keyboard of a dialog just answered is not taken for the view's own height", () => {
  const { view, tap, report, keys, on } = placing();
  view.onMessage(ask({ ...CONFIRM, type: "prompt", text: "" }));
  view.dialogText.focus();
  assert.equal(doc.activeElement, view.dialogText);
  keys(300);
  view.onMessage(message(KIND.dialog, { dialog: null }));
  tap(100, 310);
  report({ ...EMAIL, touches: 1 });
  view.askedAt = -Infinity;
  view.checkKeys();
  assert.equal(on("nokeys"), false, "the keyboard is still there");
});

test("a tap in an editor that types into a hidden field of its own stays above the keyboard", () => {
  for (const box of [[0, 0, 1, 1], [20, 10, 2, 20], [20, 10, 200, 2]]) {
    const { view, tap, report, keys, on } = placing();
    tap(100, 700);
    report({ tag: "textarea", type: "", autocomplete: "", boxes: [box], touches: 1 });
    keys(300);
    assert.equal(on("placed"), false);
    const y = view.canvas.getBoundingClientRect().top + 700;
    assert.ok(y > 0 && y <= 500 - 96, `the tapped line is at ${y}`);
  }
});

test("in a web page's frame a plain field keeps the focus its tap gave it", () => {
  try {
    for (const framed of [true, false]) {
      const { view, tap, report } = placing();
      globalThis.window.top = framed ? {} : globalThis.window;
      tap(100, 310);
      const field = view.field;
      report({ ...EMAIL, touches: 1 });
      assert.equal(view.field === field, framed);
    }
  } finally {
    globalThis.window.top = globalThis.window;
  }
});

test("a picture whose size a dialog's keyboard kept is fitted again once that has gone", (t) => {
  const { view, stageOf } = placing();
  view.onMessage(ask({ ...CONFIRM, type: "prompt", text: "" }));
  view.dialogText.focus();
  t.mock.timers.enable({ apis: ["setTimeout"] });
  view.onMessage(message(KIND.dialog, { dialog: null }));
  stageOf().height = 756;
  view.fit();
  view.keepUntil = 0;
  t.mock.timers.tick(700);
  assert.equal(parseFloat(view.canvas.style.height), 756);
});

// typed is the text sent to the page, and write types into field as a phone's keyboard does.
const typed = () => sent().filter((f) => f.kind === KIND.text).map((f) => f.value.text);
const write = (field, text) => {
  field.value = SENTINEL + text;
  field.dispatch("input", { inputType: "insertText", data: text });
};
const PLAIN = { tag: "input", type: "text", boxes: [[20, 500, 100, 20]] };

test("what is typed after a tap waits for the page's answer to it, and is sent once in order", () => {
  const { view, tap, report } = touching();
  tap(40, 505);
  report({ ...PLAIN, touches: 1 });
  write(view.field, "a");
  assert.deepEqual(typed(), ["a"], "answered, at once");

  // TAPPED AGAIN, in order with its keys.
  tap(40, 505);
  write(view.field, "b");
  view.field.dispatch("beforeinput", { inputType: "deleteContentBackward", cancelable: true, preventDefault() {} });
  write(view.field, "c");
  const said = () => sent().filter((f) => f.kind === KIND.text || f.kind === KIND.key)
    .map((f) => f.value.text ?? `${f.value.type} ${f.value.key}`);
  report({ ...PLAIN, touches: 1 });
  assert.deepEqual(said(), ["a"], "a report from before the tap answers nothing");
  report({ ...PLAIN, touches: 2 });
  assert.deepEqual(said(), ["a", "b", "raw Backspace", "up Backspace", "c"]);
  report({ ...PLAIN, touches: 2 });
  assert.deepEqual(typed(), ["a", "b", "c"], "once");

  // A tap answered as dropped.
  tap(40, 40);
  write(view.field, "d");
  report({ ...PLAIN, touches: 3, dropped: 3 });
  assert.equal(view.field, null);

  // Two taps.
  tap(40, 40);
  write(view.field, "e");
  tap(40, 505);
  report({ ...PLAIN, touches: 5 });
  assert.deepEqual(typed(), ["a", "b", "c"]);
});

test("what waits for the page's answer waits for the tap's time and no longer", () => {
  for (const wait of [0, 3000]) {
    const { view, tap, report } = touching();
    tap(40, 505);
    report({ ...PLAIN, touches: 1 });
    tap(40, 505);
    tick(wait);
    write(view.field, "a");
    tick(3000);
    assert.equal(view.field, null);
    report({ ...PLAIN, touches: 2 });
    assert.deepEqual(typed(), []);
  }
});

test("an engine that counts no touches is sent what is typed at once", () => {
  const { view, tap, report } = touching();
  report({ tag: "input", type: "text" });
  tap(40, 505);
  write(view.field, "a");
  assert.deepEqual(typed(), ["a"]);
});

test("a password's field ends with its kind", () => {
  const { view, tap, report } = touching();
  tap(40, 40);
  report({ ...PASSWORD, touches: 1 });
  write(view.field, "a");
  report({ ...PLAIN, touches: 1 });
  assert.equal(view.field, null);
  assert.deepEqual(typed(), ["a"]);
});

test("a field is not made anew while a composition the last tap began is still open", () => {
  const { view, tap, report } = placing();
  tap(40, 505);
  const field = view.field;
  field.dispatch("compositionstart");
  tap(40, 40);
  report({ ...PASSWORD, touches: 2 });
  assert.equal(view.field, field);
  field.value = SENTINEL + "x";
  field.dispatch("compositionend");
  assert.deepEqual(typed(), []);
});

test("what the platform fills reaches the page once, however it says so, and is not kept", () => {
  for (const events of [["change"], ["input", "change"], ["change", "input"]]) {
    const { view, tap, report } = touching();
    tap(40, 40);
    report({ ...PASSWORD, touches: 1 });
    view.field.value = "secret";
    for (const type of events) {
      view.field.dispatch(type, { inputType: "insertReplacementText" });
    }
    assert.deepEqual(typed(), ["secret"], events.join());
    assert.equal(view.field.value, SENTINEL);
  }
});

test("in an application's WebView nothing is typed on the picture before it was touched", () => {
  for (const inApp of [true, false]) {
    if (inApp) {
      globalThis.window.ReactNativeWebView = {};
    } else {
      delete globalThis.window.ReactNativeWebView;
    }
    const { view } = touching();
    const key = () => view.root.dispatch("keydown",
      { type: "keydown", key: "h", code: "KeyH", target: doc.body, preventDefault() {} });
    const paste = () => view.root.dispatch("paste",
      { target: doc.body, clipboardData: { getData: () => "p" }, preventDefault() {} });
    key();
    paste();
    assert.equal(sent().length > 0, !inApp);
    assert.equal(typed().includes("p"), !inApp);
    view.root.dispatch("pointerdown");
    const before = sent().length;
    key();
    assert.ok(sent().length > before);
    paste();
    assert.ok(typed().includes("p"));
  }
});

test("a finger on the visible box ends no other finger's touch on the page", () => {
  const { view, tap, report, on } = placing();
  tap(40, 40);
  report({ ...PLAIN, boxes: [], touches: 1 });
  assert.equal(on("placed"), false);
  const at = (x, id) => ({ clientX: x, clientY: 300, identifier: id });
  view.onTouch({ preventDefault() {}, touches: [at(40, 1)], changedTouches: [at(40, 1)] }, "start");
  const before = sent().length;
  view.field.dispatch("touchstart", { touches: [at(40, 1), at(90, 2)], changedTouches: [at(90, 2)] });
  tick(1000);
  assert.equal(sent().length, before);
});

test("a field made anew has its name as it takes the focus", () => {
  const { view, tap, report } = placing();
  tap(40, 40);
  const label = view.mirrorWrap.querySelector("label");
  const make = doc.createElement;
  let named = null;
  doc.createElement = (tag) => {
    const el = make(tag);
    const focus = el.focus.bind(el);
    el.focus = () => {
      named = label.textContent;
      focus();
    };
    return el;
  };
  report({ ...PASSWORD, touches: 1 });
  assert.equal(named, label.textContent);
  assert.notEqual(named, mirrorFor({ tag: "input", type: "text" }).label);
});

test("a field at the picture's foot slides from under the keyboard's button as that appears", () => {
  const { view, tap, report, on } = placing();
  view.bar.getBoundingClientRect = () => ({ top: 760, bottom: 800, left: 0, right: 400, width: 400, height: 40 });
  tap(40, 775);
  report({ ...PLAIN, boxes: [[20, 765, 100, 20]], touches: 1 });
  assert.equal(on("nokeys"), false);
  const before = view.slide;
  tick(3000);
  assert.equal(on("nokeys"), true);
  assert.ok(785 + view.slide <= 760, `${before} to ${view.slide}`);
});

test("what was typed in a field since made anew reaches the page once, before what the new one is typed", () => {
  const { view, tap, report } = placing();
  tap(40, 40);
  const field = view.field;
  write(field, "a");
  report({ ...PASSWORD, touches: 1 });
  assert.notEqual(view.field, field);
  write(field, "x");
  write(view.field, "b");
  assert.deepEqual(typed(), ["a", "b"]);
});

test("a later press or touch ends what waits for the page's answer", () => {
  const mouse = touching();
  mouse.view.surface.setPointerCapture = () => {};
  mouse.tap(40, 505);
  write(mouse.view.field, "a");
  mouse.view.onPointer({ pointerType: "mouse", pointerId: 7, button: 0, buttons: 1, clientX: 40, clientY: 40,
    preventDefault() {} }, "down");
  mouse.report({ ...PLAIN, touches: 1 });
  assert.equal(sent().some((f) => f.kind === KIND.pointer), true);
  assert.deepEqual(typed(), []);

  const { view, tap, report, swipe } = touching();
  tap(40, 505);
  write(view.field, "a");
  swipe();
  write(view.field, "b");
  report({ ...PLAIN, touches: 1 });
  assert.deepEqual(typed(), [], "answered before the swipe, whose own answer is awaited");
  report({ ...PLAIN, touches: 2 });
  assert.deepEqual(typed(), ["b"]);
  swipe();
  write(view.field, "c");
  assert.deepEqual(typed(), ["b", "c"], "one already answered goes on through a swipe");
});

test("what waits as a field is tapped again is for its kind", () => {
  const { view, tap, report } = touching();
  tap(40, 40);
  report({ ...PASSWORD, touches: 1 });
  tap(40, 40);
  write(view.field, "secret");
  report({ ...PLAIN, boxes: PASSWORD.boxes, touches: 2 });
  assert.deepEqual(typed(), []);
});

test("a WebView's keyboard waits for a touch each time its person is given input", () => {
  const key = (view) => view.root.dispatch("keydown",
    { type: "keydown", key: "x", code: "KeyX", target: doc.body, preventDefault() {} });
  for (const inApp of [true, false]) {
    if (inApp) {
      window.ReactNativeWebView = {};
    }
    try {
      const { view, events } = connected();
      view.meta = META;
      const given = () => {
        view.onMessage(message(KIND.input, { held: true }));
        const before = sent().length;
        key(view);
        return sent().length > before;
      };
      assert.equal(given(), !inApp);
      assert.deepEqual(events.filter((e) => e.type === "input"), [{ type: "input", held: true, waits: true }]);
      view.root.dispatch("pointerdown");
      view.onMessage(message(KIND.input, { held: false }));
      assert.equal(given(), !inApp, "given again");
    } finally {
      delete window.ReactNativeWebView;
    }
  }
});

test("a field ends with the tap that asked for it, whatever touch came after", () => {
  const { view, tap, report, swipe } = touching();
  tap(40, 505);
  swipe();
  write(view.field, "a");
  report({ ...PLAIN, touches: 2, dropped: 1 });
  assert.equal(view.field, null);
  assert.deepEqual(typed(), []);
});

test("keys and a paste on the page keep their order with what waits for its answer", () => {
  const { view, tap, report } = touching();
  tap(40, 505);
  write(view.field, "a");
  view.root.dispatch("keydown", { type: "keydown", key: "b", code: "KeyB", target: doc.body, preventDefault() {} });
  view.root.dispatch("paste", { target: doc.body, clipboardData: { getData: () => "c" }, preventDefault() {} });
  const texts = () => sent().filter((f) => f.kind === KIND.key || f.kind === KIND.text).map((f) => f.value.text).filter(Boolean);
  assert.deepEqual(texts(), []);
  report({ ...PLAIN, touches: 1 });
  assert.deepEqual(texts(), ["a", "b", "c"]);
});

test("a code typed one box at a time keeps its field as the page goes on to plain ones", () => {
  const { view, tap, report } = touching();
  tap(40, 40);
  report({ ...PLAIN, autocomplete: "one-time-code", boxes: PASSWORD.boxes, touches: 1 });
  write(view.field, "1");
  report({ ...PLAIN, touches: 1 });
  write(view.field, "2");
  assert.deepEqual(typed(), ["1", "2"]);
});

test("the tap's time is kept though no timer has run", () => {
  const { view, tap, report } = touching();
  tap(40, 505);
  report({ ...PLAIN, touches: 1 });
  tap(40, 505);
  write(view.field, "a");
  now += 2600;
  report({ ...PLAIN, touches: 2 });
  assert.deepEqual(typed(), []);
  write(view.field, "b");
  assert.deepEqual(typed(), ["b"]);
});

test("an engine first heard to count no touches is sent what was held, in its order", () => {
  const { view, tap, report } = touching();
  tap(40, 505);
  write(view.field, "a");
  report({ tag: "" });
  write(view.field, "b");
  assert.deepEqual(typed(), ["a", "b"]);
});

test("in an application's WebView a question the page asks is not answered by a key before a touch", () => {
  globalThis.window.ReactNativeWebView = {};
  const { view } = touching();
  view.onDialog({ page: "p", id: 1, type: "prompt", message: "?", text: "", accounts: [] });
  assert.notEqual(doc.activeElement, view.dialogText);
  const before = sent().length;
  const enter = () => view.root.dispatch("keydown", { type: "keydown", key: "Enter", target: view.dialogText, preventDefault() {} });
  enter();
  assert.equal(sent().length, before);
  view.root.dispatch("pointerdown");
  enter();
  assert.ok(sent().length > before);
});

test("the keyboard button waits for no answer, through a swipe too, and takes nothing typed before it", () => {
  const { view, tap, report, swipe } = touching();
  report({ ...PLAIN, touches: 0 });
  tap(40, 40);
  write(view.field, "a");
  view.focusMirror();
  swipe();
  write(view.field, "b");
  assert.deepEqual(typed(), ["b"]);
  report({ ...PLAIN, touches: 1 });
  assert.deepEqual(typed(), ["b"]);
});

test("the keyboard button ends what waits for a tap's answer", () => {
  const { view, tap, report } = touching();
  tap(40, 40);
  write(view.field, "a");
  view.focusMirror();
  report({ ...PLAIN, touches: 1 });
  assert.deepEqual(typed(), []);
});

test("a key after a tap on what is no field is the page's", () => {
  const { view, tap, report } = touching();
  tap(40, 40);
  report({ tag: "", touches: 1 });
  assert.equal(view.field, null);
  const before = sent().length;
  view.root.dispatch("keydown", { type: "keydown", key: "x", code: "KeyX", target: doc.body, preventDefault() {} });
  assert.ok(sent().length > before);
});

// counting is touching with an engine that counts what is typed: says makes its report of the field, by how far it
// was and what was lost last, typed is each thing sent as what it is, its number, and "!" where it goes to a field
// that hides it or nowhere, and told what the person reads of what was lost.
function counting() {
  const t = touching();
  const { view } = t;
  view.surface.setPointerCapture = () => {};
  view.root.querySelector("#lost");
  view.place.shows(`${META.page} ${META.doc}`);
  // THE LAST CHOICE AND THE LAST ENTER by what was sent and not said to be lost, as an engine that had them says.
  const says = (v, keys, refused, more = {}) => {
    const last = (is) => Math.max(0, ...sent().filter((f) => f.value && f.value.n <= keys && !(refused >= f.value.n) && is(f)).map((f) => f.value.n));
    t.report({ ...v, touches: view.touches, keys, ...(refused ? { refused } : {}),
      chosen: last((f) => f.kind === KIND.pointer || f.kind === KIND.touch || f.value.key === "Tab"),
      entered: last((f) => f.value.key === "Enter" && f.value.hidden === true), ...more });
  };
  const key = (k, more = {}) => view.root.dispatch("keydown", { type: "keydown", key: k,
    code: /^[a-z]$/.test(k) ? `Key${k.toUpperCase()}` : k, target: doc.body, preventDefault() {}, ...more });
  const click = (x, y) => {
    const ev = (buttons) => ({ pointerId: 1, pointerType: "mouse", button: 0, buttons, clientX: x, clientY: y, preventDefault() {} });
    view.surface.dispatch("pointerdown", ev(1));
    view.surface.dispatch("pointerup", ev(0));
  };
  const all = () => sent().filter((f) => f.value && f.value.n !== undefined)
    .map(({ kind, value: v }) => `${kind === KIND.text ? v.text : v.type === "up" ? "^" : v.key || v.type}${v.n}${v.hidden ? "!" : ""}`);
  const told = () => {
    assert.equal(view.root.classList.contains("lost"), view.lostNote.textContent !== "", "shown and said together");
    return view.lostNote.textContent;
  };
  says(PASSWORD, 0);
  return { ...t, says, key, click, all, told };
}

const NOWHERE = { tag: "" };

test("what is typed is numbered for an engine that counts, and marked while the page's word is a field that hides it", () => {
  const t = counting();
  t.key("a");
  t.key("Backspace");
  t.view.root.dispatch("paste", { target: doc.body, preventDefault() {}, clipboardData: { getData: () => "p" } });
  assert.deepEqual(t.all(), ["a1!", "Backspace2!", "^2!", "p3!"]);
  t.key("Tab");
  t.says(PLAIN, 4);
  t.key("b");
  assert.equal(t.all().at(-1), "b5", "nor of another field");
  t.view.meta = { ...t.view.meta, doc: 99 };
  t.view.place.shows(`${META.page} 99`);
  t.says(PASSWORD, 5);
  t.key("c");
  assert.equal(t.all().at(-1), "c6", "nor on a picture of another page than the field's");
});

test("after Tab, Enter, a press or a tap nothing is marked until the page's next word", () => {
  for (const [name, act, n] of [
    ["Tab", (t) => t.key("Tab"), 1],
    ["Enter", (t) => t.key("Enter"), 1],
    ["a press", (t) => t.click(200, 600), 2],
  ]) {
    const t = counting();
    act(t);
    t.key("b");
    assert.equal(t.all().at(-1), `b${n + 1}`, name);
    t.says(PASSWORD, n - 1);
    t.key("c");
    assert.equal(t.all().at(-1), `c${n + 2}`, `${name}: a report from before it says nothing`);
    t.says(PASSWORD, n);
    t.key("d");
    assert.equal(t.all().at(-1), `d${n + 3}!`, name);
  }
  // A SHORTCUT leaves no field.
  const t = counting();
  t.key("Enter", { ctrlKey: true });
  t.key("b");
  assert.equal(t.all().at(-1), "b2!");
  // THE ENTER ITSELF is for the field it is pressed in, and a Tab, which chooses, is never.
  assert.equal(t.all()[0], "Enter1!");
  t.key("Tab");
  assert.deepEqual(t.all().slice(-2), ["Tab3", "^3"]);
});

test("a tap is numbered as it ends, what waited for its answer after it, and a scroll and a cancel are not", () => {
  const t = counting();
  t.swipe();
  assert.deepEqual(t.all(), [], "or it would choose where to type");
  t.tap(40, 40);
  write(t.view.field, "s");
  assert.deepEqual(t.all(), ["end1"]);
  t.says(PASSWORD, 1);
  assert.deepEqual(t.all(), ["end1", "s2!"]);
  t.click(200, 600);
  assert.deepEqual(t.all().slice(2), ["down3", "^4"], "a press, and its release, by which a page may do what it asks");
  // HELD TOO LONG for a tap.
  const at = { clientX: 40, clientY: 40, identifier: 1 };
  t.view.onTouch({ preventDefault() {}, touches: [at], changedTouches: [at] }, "start");
  tick(700);
  t.view.onTouch({ preventDefault() {}, touches: [], changedTouches: [at] }, "end");
  assert.equal(t.all().length, 4);
});

test("a person is told once of what was lost, until they choose where to type and ten seconds longer", () => {
  for (const [name, choose] of [["a press", (t) => t.click(200, 600)], ["a tap", (t) => t.tap(200, 505)], ["Tab", (t) => t.key("Tab")]]) {
    const t = counting();
    t.key("a");
    t.says(PASSWORD, 1);
    assert.equal(t.told(), "");
    t.key("b");
    t.says(PLAIN, 2, 2);
    const words = t.told();
    assert.equal(words, "Some of what you typed did not reach the page. Click the field, clear it, and type it again.");
    let said = 0;
    Object.defineProperty(t.view.lostNote, "textContent", { configurable: true, get: () => words, set: () => { said++; } });
    t.key("c");
    t.says(PLAIN, 2, 2);
    assert.equal(said, 0, "a screen reader would say it for every key");
    delete t.view.lostNote.textContent;
    t.view.lostNote.textContent = words;
    tick(60000);
    assert.equal(t.told(), words, `${name}: they have not chosen yet`);
    choose(t);
    tick(9900);
    assert.equal(t.told(), words, name);
    tick(200);
    assert.equal(t.told(), "", name);
    t.says(PLAIN, 4, 2);
    assert.equal(t.told(), "", `${name}: the same loss is not said twice`);
  }
});

test("a loss heard of only after they chose is said for its ten seconds, and a new one keeps it", () => {
  const t = counting();
  t.key("a");
  t.click(200, 600);
  t.says(PLAIN, 3, 1);
  assert.notEqual(t.told(), "");
  tick(5000);
  // THE NEXT CHOICE NEVER REACHED THE PAGE, by its engine's word.
  t.click(200, 600);
  t.says(PLAIN, 5, 5);
  tick(60000);
  assert.notEqual(t.told(), "");
  t.view.onMessage(message(KIND.input, { held: false }));
  assert.equal(t.told(), "", "nothing is asked of one who only watches");
  t.says(PLAIN, 6, 6);
  assert.equal(t.told(), "");
});

test("what is lost while a button is down is asked for though they let it go", () => {
  const t = counting();
  const ev = (type, buttons) => t.view.surface.dispatch(type, { pointerId: 1, pointerType: "mouse", button: 0, buttons,
    clientX: 200, clientY: 600, preventDefault() {} });
  ev("pointerdown", 1);
  t.says(PASSWORD, 1);
  t.key("a");
  ev("pointerup", 0);
  assert.deepEqual(t.all(), ["down1", "a2!", "^3"]);
  t.says(PLAIN, 3, 2);
  tick(60000);
  assert.notEqual(t.told(), "");
  t.click(200, 600);
  tick(10100);
  assert.equal(t.told(), "");
});

test("a finger is told to tap, and an ended view tells nothing of what was lost", () => {
  const t = counting();
  window.matchMedia = (q) => ({ matches: q === "(pointer: coarse)" });
  t.says(PLAIN, 1, 1);
  assert.match(t.told(), /Tap the field, clear it/);
  t.view.finish("ended", "", 0);
  assert.equal(t.told(), "");
});

test("what the platform fills in is always marked", () => {
  const fill = (field) => {
    field.value = "secret";
    field.dispatch("input", {});
  };
  for (const [name, act] of [
    ["at once", () => {}],
    ["after Enter", (t) => t.view.field.dispatch("keydown", { key: "Enter", isComposing: false, preventDefault() {} })],
    ["after Tab", (t) => t.view.field.dispatch("keydown", { key: "Tab", isComposing: false, preventDefault() {} })],
  ]) {
    for (const how of [fill, (field) => { field.value = "secret"; field.dispatch("change"); }]) {
      const t = counting();
      t.tap(40, 40);
      t.says(PASSWORD, 1);
      act(t);
      how(t.view.field);
      assert.match(t.all().at(-1), /^secret\d!$/, name);
      act(t);
      write(t.view.field, "b");
      assert.equal(t.all().at(-1).endsWith("!"), name === "at once", `${name}: what they type themselves goes on`);
    }
  }
  const t = counting();
  t.tap(40, 505);
  t.says(PLAIN, 1);
  fill(t.view.field);
  assert.equal(t.all().at(-1), "secret2", "a field that shows it takes it as it is typed");
});

// text is what the page was sent as text, in order.
const texts = (t) => t.all().filter((w) => !/^(\^|down|end|Enter|Tab|Backspace)/.test(w));

test("what is typed once their field has gone is thrown away, never kept and sent later", () => {
  for (const [name, goes] of [
    ["the focus to another field", (t) => t.says(PLAIN, 1)],
    ["the focus to none", (t) => t.says(NOWHERE, 1)],
    ["another page", (t) => { t.view.meta = { ...t.view.meta, doc: 2 }; t.view.place.shows(`${META.page} 2`); }],
    ["a report that names no page whole", (t) => t.view.onFocus({ ...PLAIN, page: META.page, keys: 1 })],
  ]) {
    const t = counting();
    t.key("a");
    goes(t);
    t.key("b");
    t.key("Enter");
    t.key("Backspace");
    t.view.root.dispatch("paste", { target: doc.body, preventDefault() {}, clipboardData: { getData: () => "what they pasted" } });
    assert.deepEqual(t.all(), ["a1!"], name);
    assert.match(t.told(), /did not reach the page/, name);
    assert.ok(!t.told().includes("what they pasted"));
    tick(60000);
    assert.notEqual(t.told(), "", `${name}: until they chose`);
  }
  for (const [name, choose, n] of [["a press", (t) => t.click(200, 600), 3], ["Tab", (t) => t.key("Tab"), 2], ["a tap", (t) => t.tap(200, 505), 2]]) {
    const t = counting();
    t.key("a");
    t.says(PLAIN, 1);
    t.key("b");
    choose(t);
    t.says(PLAIN, n);
    t.key("c");
    assert.deepEqual(texts(t), ["a1!", `c${n + 1}`], name);
    tick(10100);
    assert.equal(t.told(), "", name);
  }
});

test("a choice that never reached the page chooses nothing", () => {
  const t = counting();
  t.key("a");
  t.says(PLAIN, 1);
  t.key("Tab");
  t.says(PLAIN, 2, 0, { chosen: 0 });
  t.key("b");
  assert.deepEqual(texts(t), ["a1!"]);
});

test("what is typed before the answer to a choice waits for it, and is sent once in order or thrown away", () => {
  const begins = () => {
    const t = counting();
    t.key("a");
    t.says(PLAIN, 1);
    t.key("Tab");
    t.key("b");
    t.key("c");
    assert.deepEqual(texts(t), ["a1!"]);
    assert.equal(t.told(), "", "nothing was lost yet");
    return t;
  };
  let t = begins();
  t.says(PASSWORD, 2);
  t.key("d");
  assert.deepEqual(texts(t), ["a1!", "b3!", "c4!", "d5!"]);
  tick(3000);
  assert.equal(t.told(), "");
  for (const [name, then] of [
    ["no answer in time", () => tick(2600)],
    ["their choice was lost", (u) => u.says(PLAIN, 2, 0, { chosen: 0 })],
    ["another choice", (u) => u.click(200, 600)],
    ["another page", (u) => { u.view.meta = { ...u.view.meta, doc: 2 }; u.view.place.shows(`${META.page} 2`); u.says(PLAIN, 2); }],
  ]) {
    t = begins();
    then(t);
    assert.notEqual(t.told(), "", name);
    t.says(PLAIN, 9);
    assert.deepEqual(texts(t), ["a1!"], name);
  }
});

test("a sign-in sent by Enter asks nothing of them, whatever page comes", () => {
  const t = counting();
  t.key("a");
  t.key("Enter");
  t.says(PASSWORD, 2);
  t.says(NOWHERE, 2);
  t.view.meta = { ...t.view.meta, doc: 2 };
  t.view.place.shows(`${META.page} 2`);
  t.key("b");
  assert.deepEqual(t.all().slice(-1), ["b3"]);
  assert.equal(t.told(), "");
});

test("what their platform fills in and the view cannot give the page is said to be lost", () => {
  for (const [name, then] of [
    ["another page came", (t) => { t.view.meta = { ...t.view.meta, doc: 2 }; }],
    ["its tap was never answered", () => tick(2600)],
  ]) {
    const t = counting();
    t.tap(40, 40);
    if (name === "another page came") {
      t.says(PASSWORD, 1);
      then(t);
      fills(t.view.field);
    } else {
      fills(t.view.field);
      then(t);
    }
    assert.notEqual(t.told(), "", name);
    assert.deepEqual(texts(t), [], name);
  }
  // AND WHAT WAS HELD FOR A TAP as they touch again.
  const t = counting();
  t.tap(40, 40);
  fills(t.view.field);
  t.tap(200, 600);
  assert.notEqual(t.told(), "");
  assert.deepEqual(texts(t), []);
});

test("the same words are said a second time from nothing", () => {
  const t = counting();
  t.key("a");
  t.says(PLAIN, 1, 1);
  const words = t.told();
  t.click(200, 600);
  t.says(PLAIN, 3, 1);
  t.key("b");
  t.says(PLAIN, 4, 4);
  assert.equal(t.view.lostNote.textContent, "");
  tick(110);
  assert.equal(t.told(), words);
});

// moved is another page's document shown in the place of theirs.
const moved = (t, n = 2) => {
  t.view.meta = { ...t.view.meta, doc: n };
  t.view.place.shows(`${META.page} ${n}`);
};
const fills = (field) => { field.value = "secret"; field.dispatch("input", {}); };
// stopped is a view whose person was in the middle of such a field as the page moved on.
const stopped = () => {
  const t = counting();
  t.key("a");
  t.says(PLAIN, 1);
  return t;
};

test("a picture of another page ends the field they were in", async () => {
  const t = counting();
  t.key("a");
  t.view.draw(screen({ ...META, doc: 2 }));
  await settle();
  t.key("b");
  assert.deepEqual(texts(t), ["a1!"]);
});

test("a report of the next page that comes before its picture is of the next page", () => {
  const t = counting();
  t.key("a");
  t.view.onFocus({ ...PASSWORD, page: META.page, doc: 2, touches: 0, keys: 1, chosen: 0, entered: 0 });
  t.key("b");
  assert.deepEqual(texts(t), ["a1!"], "their field has gone, though the next page has one like it");
});

test("a button's release is a choice of its own, and its answer is waited for", () => {
  const t = stopped();
  t.click(200, 600);
  t.says(PLAIN, 2, 0, { chosen: 0 });
  t.key("b");
  assert.equal(t.told(), "", "the release may still have reached the page");
  t.says(PLAIN, 3, 0, { chosen: 3 });
  assert.deepEqual(texts(t), ["a1!", "b4"]);
});

test("what waited for a tap is said to be lost however its time ends", () => {
  // TYPED ONCE ITS TIME IS OVER, its timer late.
  let t = counting();
  t.tap(40, 40);
  t.view.arm.state.at = now - 2600;
  t.view.type(textFrames(t.view.meta, "b"));
  assert.notEqual(t.told(), "");
  // ANSWERED ONCE ITS TIME IS OVER.
  t = counting();
  t.tap(40, 40);
  fills(t.view.field);
  t.view.arm.state.at = now - 2600;
  t.says(PASSWORD, 1);
  assert.notEqual(t.told(), "");
  assert.deepEqual(texts(t), []);
  // ANSWERED BY ANOTHER KIND OF FIELD than the one they tapped again.
  t = counting();
  t.tap(40, 40);
  t.says(PASSWORD, 1);
  t.tap(40, 40);
  fills(t.view.field);
  assert.equal(t.view.unsaid.length, 1);
  t.says({ ...PLAIN, boxes: PASSWORD.boxes }, 2);
  assert.notEqual(t.told(), "");
  assert.deepEqual(texts(t), []);
  // THE KEYBOARD BUTTON pressed meanwhile.
  t = counting();
  t.tap(40, 40);
  fills(t.view.field);
  t.view.focusMirror();
  assert.notEqual(t.told(), "");
  // INPUT TAKEN FROM THEM: what else they typed is not told of.
  t = counting();
  t.tap(40, 40);
  fills(t.view.field);
  t.view.onMessage(message(KIND.input, { held: false }));
  assert.equal(t.told(), "");
});

test("what waits for the answer to a choice waits its own time, and no longer than its first letter's", () => {
  let t = stopped();
  t.key("Tab");
  t.key("b");
  tick(2000);
  t.key("c");
  tick(600);
  assert.notEqual(t.told(), "", "counted from the first");
  assert.equal(t.view.waiting.length, 0);

  // THE NEXT WAIT'S TIME IS ITS OWN, whatever the last had left.
  t = stopped();
  t.key("Tab");
  t.key("b");
  tick(2000);
  t.says(PASSWORD, 2);
  t.says(PLAIN, 3);
  t.key("Tab");
  t.key("c");
  tick(1000);
  t.says(PLAIN, 4);
  assert.deepEqual(texts(t), ["a1!", "b3!", "c5"]);

  // AND SO IS ONE AFTER ENTER, which is no choice.
  t = stopped();
  t.key("Tab");
  t.key("b");
  tick(100);
  t.key("c");
  tick(1900);
  t.says(PASSWORD, 2);
  t.key("Enter");
  moved(t);
  t.key("d");
  tick(1000);
  assert.equal(t.told(), "");
  t.says(NOWHERE, 5);
  assert.deepEqual(texts(t), ["a1!", "b3!", "c4!", "d6"]);

  // ANOTHER TAB is another choice.
  t = stopped();
  t.key("Tab");
  t.key("b");
  t.key("Tab");
  assert.notEqual(t.told(), "");
  t.says(PLAIN, 3);
  assert.deepEqual(texts(t), ["a1!"]);
});

test("what waited goes before what is typed next, though the answer names no page whole", () => {
  const t = stopped();
  t.key("Tab");
  t.key("b");
  t.view.onFocus({ ...PLAIN, page: META.page, touches: 0, keys: 2, chosen: 2, entered: 0 });
  t.key("c");
  assert.deepEqual(texts(t), ["a1!", "b3", "c4"]);
});

test("an older picture drawn after the next page's report ends nothing", async () => {
  const t = counting();
  t.key("a");
  t.key("Enter");
  const decoded = [];
  decode = () => new Promise((resolve) => decoded.push(() => resolve({ width: 10, height: 10, close() {} })));
  t.view.draw(screen());
  t.view.onFocus({ ...PASSWORD, page: META.page, doc: 2, touches: 0, keys: 2, chosen: 0, entered: 2 });
  t.view.draw(screen({ ...META, doc: 2 }));
  decoded[0]();
  await settle();
  assert.equal(t.view.meta.doc, 1);
  decoded[1]();
  await settle();
  assert.equal(t.view.meta.doc, 2);
  t.key("b");
  assert.deepEqual(texts(t), ["a1!", "b3!"]);
  assert.equal(t.told(), "");
});

test("a page keeps its own number however often it is shown", async () => {
  const t = counting();
  t.view.place = new Place();
  t.view.draw(screen({ ...META, doc: 5, made: 5 }));
  await settle();
  const at = (doc, more) => t.view.onFocus({ ...PASSWORD, page: META.page, doc, made: 5, touches: 0, keys: 0, ...more });
  at(5);
  t.key("a");
  t.view.draw(screen({ ...META, doc: 6, made: 5 }));
  await settle();
  t.key("b");
  at(6, { keys: 2 });
  t.key("c");
  assert.deepEqual(texts(t), ["a1!", "b2!", "c3!"], "nor is anything unmarked before its next report");
  t.view.draw(screen({ ...META, doc: 7, made: 7 }));
  await settle();
  t.key("d");
  assert.deepEqual(texts(t), ["a1!", "b2!", "c3!"]);
});

test("an Enter pressed again after a sign-in is not for the field they finished", () => {
  const t = counting();
  t.key("a");
  t.key("Enter");
  t.says(PASSWORD, 2);
  t.key("Enter");
  assert.deepEqual(t.all().filter((w) => w.startsWith("Enter")), ["Enter2!", "Enter3"]);
  t.says(PASSWORD, 3);
  t.key("b");
  t.key("Enter");
  assert.deepEqual(t.all().slice(-3).filter((w) => !w.startsWith("^")), ["b4!", "Enter5!"], "but one after more is");
});

test("a tap is answered only once what it focused has settled", () => {
  const t = counting();
  t.key("a");
  t.tap(200, 600);
  // READ BEFORE THE PAGE MOVED THE FOCUS, then after it did.
  t.report({ ...PASSWORD, touches: 0, keys: 2, chosen: 2, entered: 0 });
  t.report({ ...PLAIN, touches: 1, keys: 2, chosen: 2, entered: 0 });
  t.key("b");
  assert.deepEqual(texts(t), ["a1!", "b3"]);
  assert.equal(t.told(), "");
});

test("what is typed while a tap has not settled waits for it, though the engine has written the tap", () => {
  const t = counting();
  t.key("a");
  t.tap(200, 600);
  t.view.endMirror();
  t.report({ ...NOWHERE, touches: 0, keys: 2, chosen: 2, entered: 0 });
  t.key("b");
  assert.deepEqual(texts(t), ["a1!"]);
  t.report({ ...PLAIN, touches: 1, keys: 2, chosen: 2, entered: 0 });
  assert.deepEqual(texts(t), ["a1!", "b3"]);
  assert.equal(t.told(), "");
});

test("a correction in the field they finished begins it again", () => {
  const t = counting();
  t.key("a");
  t.key("Enter");
  t.says(PASSWORD, 2);
  t.key("Backspace");
  moved(t);
  t.key("b");
  assert.deepEqual(texts(t), ["a1!"]);
});

test("an Enter no report covers ends what is typed after it, until one comes", () => {
  const t = counting();
  t.key("a");
  t.key("Enter");
  tick(1990);
  t.key("b");
  assert.deepEqual(texts(t), ["a1!", "b3"], "a page that answers takes less");
  t.key("Enter");
  tick(20);
  const sent = t.all().length;
  t.key("c");
  t.key("Enter");
  assert.equal(t.all().length, sent, "an Enter pressed since begins no new wait");
  assert.notEqual(t.told(), "");
  tick(20000);
  assert.notEqual(t.told(), "", "for as long as it is so");
  // BEFORE THE ENTER, so no answer to it.
  t.says(PASSWORD, 1);
  t.key("d");
  assert.equal(t.all().length, sent);
  t.says(PLAIN, 4, 0, { entered: 2 });
  t.key("e");
  assert.equal(texts(t).at(-1), "e5");
  tick(10100);
  assert.equal(t.told(), "");
});

test("a Tab no report covers ends what is typed after it too", () => {
  const t = counting();
  t.key("a");
  t.key("Tab");
  tick(1990);
  t.key("b");
  assert.deepEqual(texts(t), ["a1!", "b3"]);
  tick(20);
  t.key("c");
  assert.deepEqual(texts(t), ["a1!", "b3"]);
  assert.notEqual(t.told(), "");
  // THEIR NEXT TAB GOES, and is no answer to the first.
  t.key("Tab");
  t.key("c");
  assert.deepEqual(texts(t), ["a1!", "b3"]);
  t.says(PLAIN, 4);
  t.key("d");
  assert.equal(texts(t).at(-1), "d5");
});

test("an Enter typed ahead of the answer to a Tab is waited for as long, from when it was pressed", () => {
  const t = counting();
  t.key("Tab");
  t.key("b");
  t.key("Enter");
  tick(1500);
  t.says(PASSWORD, 1, 0, { chosen: 1 });
  t.key("c");
  assert.equal(texts(t).at(-1), "c4");
  tick(510);
  const sent = t.all().length;
  t.key("d");
  assert.equal(t.all().length, sent, "from the Enter, and not from the report");
  assert.notEqual(t.told(), "");
  t.says(PLAIN, 4, 0, { chosen: 1, entered: 3 });
  t.key("e");
  assert.equal(texts(t).at(-1), "e5");
});

test("a Tab typed ahead of the answer to an Enter is waited for as long", () => {
  const t = counting();
  t.key("a");
  t.key("Enter");
  t.key("Tab");
  t.says(PASSWORD, 2, 0, { chosen: 0, entered: 2 });
  // TOLD THE SAME AGAIN, which answers nothing more.
  t.says(PASSWORD, 2, 0, { chosen: 0, entered: 2 });
  tick(2010);
  const sent = t.all().length;
  t.key("b");
  assert.equal(t.all().length, sent);
  assert.notEqual(t.told(), "");
});

test("a Tab after an Enter is waited for as long though one report answers all before it", () => {
  const t = counting();
  t.key("Tab");
  t.key("b");
  t.key("Enter");
  t.key("Tab");
  t.says(PASSWORD, 3, 0, { chosen: 1, entered: 3 });
  tick(2010);
  const sent = t.all().length;
  t.key("c");
  assert.equal(t.all().length, sent);
  assert.notEqual(t.told(), "");
});

test("an Enter in a field that shows what is typed waits for nothing though one report answers all before it", () => {
  const t = counting();
  t.key("a");
  t.key("Enter");
  t.key("Tab");
  t.key("b");
  t.key("Enter");
  t.says(PLAIN, 3, 0, { chosen: 3, entered: 2 });
  tick(20000);
  t.key("c");
  assert.equal(texts(t).at(-1), "c6");
  assert.equal(t.told(), "");
});

test("an Enter after a click elsewhere waits for nothing once the click is answered", () => {
  const t = counting();
  t.key("a");
  t.tap(200, 600);
  t.view.endMirror();
  t.key("b");
  t.key("Enter");
  t.report({ ...PASSWORD, touches: 0, keys: 1, chosen: 0, entered: 0 });
  t.report({ ...PLAIN, touches: 1, keys: 2, chosen: 2, entered: 0 });
  tick(20000);
  t.key("c");
  assert.equal(texts(t).at(-1), "c5");
  assert.equal(t.told(), "");
});

test("an Enter in the next page's field waits for nothing, however long ago they signed in", () => {
  const t = counting();
  t.key("a");
  t.key("Enter");
  t.says(PLAIN, 2, 0, { entered: 2 });
  t.key("Enter");
  t.key("Enter");
  t.says(PLAIN, 3, 0, { entered: 2 });
  tick(20000);
  t.key("c");
  assert.equal(texts(t).at(-1), "c5");
  assert.equal(t.told(), "");
});

test("an Enter or a Tab after a field that shows what is typed waits for nothing, whatever came before", () => {
  const t = counting();
  t.key("a");
  t.key("Enter");
  t.key("Tab");
  t.key("b");
  t.key("Enter");
  t.key("Tab");
  t.says(PASSWORD, 2, 0, { chosen: 0, entered: 2 });
  t.says(PLAIN, 3, 0, { chosen: 3, entered: 2 });
  t.says(PLAIN, 5, 0, { chosen: 3, entered: 2 });
  tick(20000);
  t.key("c");
  assert.equal(texts(t).at(-1), "c7");
  assert.equal(t.told(), "");
});

test("an Enter typed ahead for a field that shows what is typed waits for nothing", () => {
  const t = counting();
  t.key("Tab");
  t.key("b");
  t.key("Enter");
  t.says(PLAIN, 1, 0, { chosen: 1 });
  tick(20000);
  t.key("c");
  assert.equal(texts(t).at(-1), "c4");
  assert.equal(t.told(), "");
});

test("an Enter in a field that shows what is typed waits for nothing", () => {
  const t = counting();
  t.key("Tab");
  t.says(PLAIN, 1);
  t.key("Enter");
  tick(20000);
  t.key("a");
  assert.equal(texts(t).at(-1), "a3");
  assert.equal(t.told(), "");
});

test("a letter not marked for a field puts them in none", () => {
  const t = counting();
  t.key("a");
  t.key("Enter");
  t.says(PASSWORD, 2);
  t.key("Enter");
  t.key("b");
  t.says(NOWHERE, 4, 0, { entered: 2 });
  t.key("c");
  assert.equal(texts(t).at(-1), "c5");
  assert.equal(t.told(), "");
});

test("a choice made before a tap is answered though the tap has not settled", () => {
  const t = stopped();
  t.key("Tab");
  t.tap(200, 600);
  t.view.endMirror();
  t.report({ ...PLAIN, touches: 0, keys: 3, chosen: 2, entered: 0 });
  t.key("b");
  assert.equal(texts(t).at(-1), "b4");
});

test("a second tap leaves the first unsettled", () => {
  const t = counting();
  t.key("a");
  t.tap(200, 600);
  t.tap(200, 600);
  t.view.endMirror();
  t.report({ ...PASSWORD, touches: 0, keys: 2, chosen: 2, entered: 0 });
  t.report({ ...NOWHERE, touches: 2, keys: 3, chosen: 2, entered: 0 });
  t.key("b");
  assert.equal(texts(t).at(-1), "b4");
  assert.equal(t.told(), "");
});

test("a word being composed is said to be lost as another field takes its field's place", () => {
  const t = counting();
  t.view.focusMirror();
  t.view.showMirror(t.view.focus);
  t.view.field.dispatch("compositionstart", {});
  t.view.field.value = `${SENTINEL}hun`;
  t.view.makeField({ element: "textarea", type: "", inputMode: "", autocomplete: "", label: "" });
  assert.notEqual(t.told(), "");
});

test("what waited goes nowhere where the page is shown again before it", () => {
  const t = stopped();
  t.key("Tab");
  t.key("b");
  t.view.onFocus({ ...PLAIN, page: META.page, doc: 9, made: t.view.meta.made || t.view.meta.doc, touches: 0, keys: 2, chosen: 2, entered: 0 });
  assert.deepEqual(texts(t), ["a1!"]);
  assert.notEqual(t.told(), "");
});

test("a key that types nothing begins no field again", () => {
  const t = counting();
  t.key("a");
  t.key("Enter");
  t.says(PASSWORD, 2);
  t.key("Escape");
  t.key("ArrowLeft");
  moved(t);
  t.key("b");
  assert.equal(t.told(), "");
  assert.equal(texts(t).at(-1), "b5");
});

test("what waited goes nowhere once a dialog opens or its page was left", () => {
  let t = stopped();
  t.key("Tab");
  t.key("b");
  t.view.onDialog({ page: META.page, id: 1, from: "a page", message: "?", text: null, cancel: "", ok: "OK", accounts: [] });
  assert.notEqual(t.told(), "");
  assert.equal(t.view.waiting.length, 0);
  // THE NEXT PAGE'S REPORT, before its picture.
  t = stopped();
  t.key("Tab");
  t.key("b");
  t.view.onFocus({ ...PLAIN, page: META.page, doc: 2, touches: 0, keys: 2, chosen: 2, entered: 0 });
  assert.notEqual(t.told(), "");
  assert.deepEqual(texts(t), ["a1!"]);
});

test("a person is told for as long as they have to choose, whatever became of their last choice", () => {
  const t = stopped();
  t.key("b");
  t.key("Tab");
  tick(1000);
  t.says(PLAIN, 2, 0, { chosen: 0 });
  tick(20000);
  assert.notEqual(t.told(), "");
  t.key("Tab");
  t.says(PLAIN, 3);
  tick(10100);
  assert.equal(t.told(), "");
});

test("a report that cannot be read names no field, and ends the one they were in", () => {
  for (const [name, comes] of [
    ["not words", (t) => t.view.onFocus(null)],
    ["too long", (t) => t.view.onMessage(message(KIND.focus, { ...PASSWORD, pad: "x".repeat(5000) }))],
  ]) {
    const t = counting();
    t.key("a");
    comes(t);
    t.key("b");
    assert.deepEqual(texts(t), ["a1!"], name);
    assert.notEqual(t.told(), "", name);
  }
});

test("a word being composed as its field changes or goes is said to be lost", () => {
  for (const [name, then] of [
    ["the page names a field of another kind", (t) => t.says(PASSWORD, 1)],
    ["they tap elsewhere", (t) => t.tap(200, 600)],
    ["its field goes", (t) => t.view.endMirror()],
  ]) {
    const t = counting();
    t.tap(40, 40);
    t.view.field.dispatch("compositionstart", {});
    t.view.field.value = `${SENTINEL}hun`;
    then(t);
    assert.notEqual(t.told(), "", name);
    assert.ok(!t.told().includes("hun"));
  }
  const t = counting();
  t.tap(40, 40);
  t.view.field.dispatch("compositionstart", {});
  t.view.endMirror();
  assert.equal(t.told(), "", "nothing was in it");
});

test("a word lost as another page comes is told of until they choose", async () => {
  const t = counting();
  t.tap(40, 40);
  t.says(PASSWORD, 1);
  t.view.field.dispatch("compositionstart", {});
  t.view.field.value = `${SENTINEL}hun`;
  t.view.draw(screen({ ...META, doc: 2 }));
  await settle();
  tick(20000);
  assert.notEqual(t.told(), "");
});

test("nothing that waited outlives their input or the view", () => {
  const t = stopped();
  t.key("Tab");
  t.key("b");
  t.view.onMessage(message(KIND.input, { held: false }));
  assert.equal(t.told(), "");
  t.view.onMessage(message(KIND.input, { held: true }));
  t.says(PLAIN, 2);
  assert.deepEqual(texts(t), ["a1!"]);
  const u = stopped();
  u.key("Tab");
  u.key("b");
  u.view.finish("ended", "over", 0);
  assert.equal(u.view.waiting.length, 0);
});

test("a field their platform filled, or they typed in again after Enter, is one they are in", () => {
  let t = counting();
  t.says(NOWHERE, 0);
  t.tap(40, 40);
  t.says(PASSWORD, 1);
  t.key("Enter");
  t.says(PASSWORD, 2);
  t.view.sendTyped({ frames: textFrames(t.view.meta, "secret"), key: "", fill: true });
  moved(t);
  t.key("b");
  assert.deepEqual(texts(t), ["secret3!"]);
  t = counting();
  t.key("a");
  t.key("Enter");
  t.says(PASSWORD, 2);
  t.key("b");
  moved(t);
  t.key("c");
  assert.deepEqual(texts(t), ["a1!", "b3!"]);
  // THEIR PLATFORM'S, as the page says no such field has the focus.
  t = counting();
  t.key("Tab");
  t.says(NOWHERE, 1);
  t.view.sendTyped({ frames: textFrames(t.view.meta, "secret"), key: "", fill: true });
  moved(t);
  t.key("c");
  assert.deepEqual(texts(t), ["secret2!"]);
  // THEIR PLATFORM'S, before the page said the field hides anything.
  t = counting();
  t.key("Tab");
  t.view.sendTyped({ frames: textFrames(t.view.meta, "secret"), key: "", fill: true });
  t.says(PLAIN, 0);
  moved(t);
  t.key("c");
  assert.deepEqual(texts(t), ["secret2!"]);
});

test("words taken away are not said again by themselves", () => {
  const t = counting();
  t.key("a");
  t.says(PLAIN, 1, 1);
  t.click(200, 600);
  t.says(PLAIN, 3, 1);
  t.key("b");
  t.says(PLAIN, 4, 4);
  t.view.onMessage(message(KIND.input, { held: false }));
  tick(200);
  assert.equal(t.told(), "");
});

test("an engine that counts nothing is sent no number, and nobody is told of a loss", () => {
  const t = counting();
  // IT NEVER COUNTED, not even in the helper's first report.
  t.view.place = new Place();
  t.view.place.shows(`${META.page} ${META.doc}`);
  const old = (v) => t.report({ ...v, touches: t.view.touches, refused: 3 });
  old(PASSWORD);
  t.key("a");
  t.key("Enter");
  t.click(200, 600);
  t.tap(200, 600);
  old(NOWHERE);
  assert.deepEqual(t.all(), []);
  // WHAT WAS HELD FOR A TAP and is dropped is dropped as it always was.
  t.tap(40, 40);
  fills(t.view.field);
  t.view.focusMirror();
  assert.equal(t.told(), "");
  t.view.endMirror();
  old(PASSWORD);
  t.key("b");
  moved(t);
  assert.equal(t.view.place.may(), "yes", "nor asked to choose");
  assert.ok(sent().every(({ value: v }) => !v || !("hidden" in v)));
  assert.equal(sent().filter((f) => f.kind === KIND.text).length, 2);
  assert.equal(t.told(), "");
  // A FIELD FILLED BY THEIR PLATFORM, and the page gone on after it.
  t.view.sendTyped({ frames: [encodeFrame(KIND.text, { page: META.page, doc: 1, text: "f" })], key: "", fill: true });
  t.view.place.shows(`${META.page} 7`);
  assert.equal(t.view.may(), "yes");
  t.view.place.shows(`${META.page} 1`);
});

// pictureOf is a picture as its engine sends it, or one no viewer can read.
const pictureOf = (meta) => {
  const m = new TextEncoder().encode(JSON.stringify(meta));
  const f = new Uint8Array(9 + m.length + 2);
  f[0] = "f".charCodeAt(0);
  new DataView(f.buffer).setUint32(1, 4 + m.length + 2, false);
  new DataView(f.buffer).setUint32(5, m.length, false);
  f.set(m, 9);
  return f.buffer;
};

test("a view says how many pictures it has, one it cannot read among them, though it may not type", () => {
  const { view } = connected();
  view.onMessage(pictureOf({ ...META, counted: true }));
  view.onMessage(pictureOf({}));
  view.onMessage(pictureOf({ ...META, counted: true }));
  assert.deepEqual(sent(), [1, 2, 3].map((pictures) => ({ kind: KIND.has, value: { pictures } })));
});

test("a view says nothing of its pictures to an engine that does not count them", () => {
  const { view } = connected();
  view.onMessage(pictureOf(META));
  view.onMessage(pictureOf(META));
  assert.deepEqual(sent(), []);
});
