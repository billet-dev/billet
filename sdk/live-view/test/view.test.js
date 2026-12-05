// The viewer's LiveView, driven without a browser (#1332): a document, a WebSocket, a
// decoder and a clock of the test's own, so what view.js does with core's decisions is
// held, not only the decisions.
import { test, beforeEach, afterEach, mock } from "node:test";
import assert from "node:assert/strict";

import { DECODE_GRACE, DISPLAY_WAIT, SENTINEL, mirrorFor } from "../viewer/core.js";
import { LiveView } from "../viewer/view.js";

let now = 0;
let doc;
let decode;
let realPerformance;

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
  globalThis.WebSocket = FakeSocket;
  decode = () => Promise.resolve({ width: 10, height: 10, close() {} });
  globalThis.createImageBitmap = (blob) => decode(blob);
  realPerformance = Object.getOwnPropertyDescriptor(globalThis, "performance");
  Object.defineProperty(globalThis, "performance", { value: { now: () => now }, configurable: true, writable: true });
  mock.timers.enable({ apis: ["setTimeout"] });
});

afterEach(() => {
  mock.timers.reset();
  Object.defineProperty(globalThis, "performance", realPerformance);
  delete globalThis.document;
  delete globalThis.window;
  delete globalThis.WebSocket;
  delete globalThis.createImageBitmap;
});

// tick moves the test's clock and its timers together.
function tick(ms) {
  now += ms;
  mock.timers.tick(ms);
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

const screen = () => ({ jpeg: new Uint8Array([0xff, 0xd8]), meta: { page: "p", doc: "d", width: 10, height: 10 } });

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
  tick(DISPLAY_WAIT + DECODE_GRACE + 100);
  assert.deepEqual(ended().map((e) => e.why), ["no-picture"]);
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
  tick(DISPLAY_WAIT);
  assert.deepEqual(ended().map((e) => e.why), ["no-picture"]);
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
  tick(DISPLAY_WAIT + 100);
  assert.deepEqual(paused.ended().map((e) => e.why), ["no-picture"], "a page it can read among them does");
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
  tick(DISPLAY_WAIT);
  assert.deepEqual(ended().map((e) => e.why), ["no-picture"]);
});

test("a view the engine said ended is left to its close, not ended for want of a picture", () => {
  const { view, ended } = connected();
  view.engineEnded = true;
  tick(DISPLAY_WAIT + 100);
  assert.deepEqual(ended(), []);
});

// tapped is a view holding input whose person has tapped the picture, before the page
// names any field: the tap's own field focused, and a composition under way in it whose
// dropping is counted.
function tapped() {
  const events = [];
  const view = new LiveView(new El("main"), (type, v) => events.push({ type, ...v }));
  view.held = true;
  view.meta = { page: "p", doc: "d", width: 10, height: 10 };
  view.focusMirror();
  const dropped = { count: 0 };
  const compose = () => {
    view.mirror.composing = true;
    view.mirror.discard = () => {
      dropped.count++;
    };
  };
  return { view, field: view.field, compose, dropped };
}

test("the tap's own field takes a text area's role in place and keeps what is being composed in it", () => {
  const { view, field, compose, dropped } = tapped();
  assert.equal(field.dataset.provisional, "1");
  assert.equal(doc.activeElement, field);
  compose();
  const mirror = view.mirror;
  field.value = SENTINEL + "\u3042";
  view.showMirror(mirrorFor({ tag: "textarea" }));
  assert.equal(view.field, field, "the field the tap focused is kept");
  assert.equal(dropped.count, 0, "the composition is not dropped");
  assert.equal(view.mirror, mirror, "nor is the mirror carrying it");
  assert.equal(view.mirror.composing, true, "it goes on");
  assert.equal(field.value, SENTINEL + "\u3042", "with what was composed");
  assert.equal(field.dataset.role, "textarea");
  assert.equal(field.dataset.provisional, undefined, "named by the page, it is no longer the tap's own");
  assert.equal(field.type, "text");
  assert.equal(field.getAttribute("autocomplete"), "off");
  assert.equal(field.getAttribute("aria-multiline"), "true");
  assert.equal(field.getAttribute("enterkeyhint"), "enter");

  // A SECOND TEXT AREA OF ANOTHER KIND: what was composed for the first never reaches it.
  compose();
  view.showMirror(mirrorFor({ tag: "textarea", autocomplete: "street-address" }));
  assert.equal(view.field, field);
  assert.equal(dropped.count, 1, "the composition for the first text area is dropped");
  assert.equal(field.value, SENTINEL, "and the field emptied");
});

test("a tap on a field the page has already named makes no field of the tap's own", () => {
  const view = new LiveView(new El("main"), () => {});
  view.held = true;
  view.meta = { page: "p", doc: "d", width: 10, height: 10 };
  view.focus = mirrorFor({ tag: "input", type: "email" });
  view.focusDoc = { page: "p", doc: "d" };
  view.focusMirror();
  assert.equal(view.field.type, "email");
  assert.equal(view.field.dataset.provisional, undefined);
});

test("a field nobody is typing into is made anew for a text area, in its place", () => {
  const { view, field } = tapped();
  const wrap = field.parentNode;
  wrap.append(new El("span"));
  field.blur();
  view.showMirror(mirrorFor({ tag: "textarea" }));
  assert.notEqual(view.field, field, "an input not focused does not take a text area's role");
  assert.equal(view.field.tagName, "TEXTAREA");
  assert.equal(wrap.children.length, 2, "the old field goes as the new one comes");
  assert.equal(wrap.children[0], view.field, "the new field is where the old one was, before what follows it");
  assert.equal(field.parentNode, null);
});

test("a field shaped for one of the page's fields drops its composition when a text area takes it", () => {
  const { view, field, compose, dropped } = tapped();
  view.showMirror(mirrorFor({ tag: "input", type: "email" }));
  assert.equal(field.type, "email");
  assert.equal(field.dataset.provisional, undefined);
  compose();
  view.showMirror(mirrorFor({ tag: "textarea" }));
  assert.equal(view.field, field, "the focused input is kept, for the keyboard");
  assert.equal(dropped.count, 1, "what was composed for the email field is dropped");
  assert.equal(field.type, "text");
  assert.equal(field.getAttribute("aria-multiline"), "true");

  view.showMirror(mirrorFor({ tag: "input", type: "email" }));
  assert.equal(field.getAttribute("aria-multiline"), null, "back to an input, it is one line again");
});
