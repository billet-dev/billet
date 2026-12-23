// The viewer's LiveView, driven without a browser (#1332): a document, a WebSocket, a
// decoder and a clock of the test's own, so what view.js does with core's decisions is
// held, not only the decisions.
import { test, beforeEach, afterEach, mock } from "node:test";
import assert from "node:assert/strict";

import { DECODE_GRACE, DISPLAY_WAIT, KIND, SENTINEL, decodeFrame, encodeFrame, mirrorFor, readJSON } from "../viewer/core.js";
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

const screen = () => ({ jpeg: new Uint8Array([0xff, 0xd8]), meta: { ...META } });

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
