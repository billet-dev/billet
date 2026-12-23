// The mirrored field's authority (#1026): only a person's tap arms it, and a page cannot
// raise a field the platform would fill after that tap has done its work.

import assert from "node:assert/strict";
import { test } from "node:test";

import { Arm, CLICK_GAP, Clicks, fillsField, kindOf, mirrorFor, TAP_SLOP, tapInside } from "../viewer/core.js";

// A DOUBLE AND A TRIPLE CLICK ARE COUNTED, a pointer event carrying none: near in time
// and place, of one button; anything else starts again at one.
test("presses near in time and place count up to three", () => {
  const c = new Clicks();
  const d = doc;
  assert.deepEqual([c.press("left", 10, 10, 0, d), c.press("left", 12, 11, 200, d), c.press("left", 12, 11, 400, d),
    c.press("left", 12, 11, 600, d)], [1, 2, 3, 1]);
  assert.equal(c.press("left", 12, 11, 600 + CLICK_GAP + 1, d), 1, "a press past the gap counts one");
  assert.equal(c.press("right", 12, 11, 600 + CLICK_GAP + 2, d), 1, "another button counts one");
  assert.equal(c.press("right", 30, 11, 600 + CLICK_GAP + 3, d), 1, "a press far away counts one");
  assert.equal(c.press("right", 30, 30, 600 + CLICK_GAP + 4, d), 1, "a press far away in y alone counts one");
  assert.equal(c.press("right", 30, 30, 600 + 2 * CLICK_GAP + 4, d), 2, "a press exactly the gap after counts on");
  // ANOTHER DOCUMENT, OR A RESET, STARTS AGAIN.
  assert.equal(c.press("right", 30, 30, 600 + 2 * CLICK_GAP + 5, { page: "T1", doc: 8 }), 1,
    "the first press on the next document counts one");
  c.reset();
  assert.equal(c.press("right", 30, 30, 600 + 2 * CLICK_GAP + 6, { page: "T1", doc: 8 }), 1,
    "a press after a reset counts one");
});

const doc = { page: "T1", doc: 7 };
const email = kindOf(mirrorFor({ tag: "input", type: "email", inputmode: "", autocomplete: "username" }));
const password = kindOf(mirrorFor({ tag: "input", type: "password", inputmode: "", autocomplete: "current-password" }));

test("no tap, no field: a page's focus alone shows nothing", () => {
  const a = new Arm(1000);
  assert.equal(a.focus(password, doc, 0), "");
  assert.equal(a.holds(doc), false);
});

test("a tap, then the page names the field: it is shown", () => {
  const a = new Arm(1000);
  a.tap(doc, 0);
  assert.equal(a.focus("", doc, 100), "", "a waiting tap ignores a stale empty report");
  assert.equal(a.focus(email, doc, 200), "show");
  assert.equal(a.holds(doc), true);
});

test("the page's focus leaving every field ends the arm, and a password field it focuses later shows nothing", () => {
  const a = new Arm(1000);
  a.tap(doc, 0);
  assert.equal(a.focus(email, doc, 200), "show");
  assert.equal(a.focus("", doc, 300), "end");
  assert.equal(a.focus(password, doc, 5000), "");
  assert.equal(a.holds(doc), false);
});

test("a confirmed field's kind changing after the tap's time ends the arm", () => {
  const a = new Arm(1000);
  a.tap(doc, 10000);
  assert.equal(a.focus(email, doc, 10100), "show");
  assert.equal(a.focus(password, doc, 11500), "end");
  assert.equal(a.focus(password, doc, 11600), "");
});

test("within the tap's time a report naming the field before is replaced, and the same kind stays", () => {
  const a = new Arm(1000);
  a.tap(doc, 20000);
  assert.equal(a.focus(email, doc, 20100), "show");
  assert.equal(a.focus(password, doc, 20300), "show");
  assert.equal(a.focus(password, doc, 25000), "show");
});

test("a waiting tap no field takes ends at its time, and not before; a confirmed one never expires", () => {
  const a = new Arm(1000);
  a.tap(doc, 30000);
  assert.equal(a.expire(30500), "");
  assert.equal(a.expire(31000), "end");
  assert.equal(a.focus(password, doc, 31100), "");

  a.tap(doc, 40000);
  assert.equal(a.focus(email, doc, 40100), "show");
  assert.equal(a.expire(99999), "");
});

test("a tap on a field the page already has in focus is confirmed at once and never expires", () => {
  const a = new Arm(1000);
  // AN AUTOFOCUSED FIELD: the page sends no report for the tap, since its focus is unchanged.
  a.tap(doc, 1000, password);
  assert.equal(a.expire(3500), "");
  assert.equal(a.holds(doc), true);
  // A TAP THAT MOVES THE FOCUS to another kind is still answered within the tap's time.
  a.tap(doc, 10000, email);
  assert.equal(a.focus(password, doc, 10300), "show");
  assert.equal(a.expire(12500), "");
  // AND THE FOCUS THEN LEAVING EVERY FIELD ends it.
  assert.equal(a.focus("", doc, 13000), "end");
});

test("a waiting arm past its time is over even before its timer runs", () => {
  const a = new Arm(1000);
  a.tap(doc, 0);
  assert.equal(a.focus(email, doc, 60000), "end");
  assert.equal(a.holds(doc), false);
});

test("another document is never under a tap on this one", () => {
  const a = new Arm(1000);
  a.tap(doc, 0);
  assert.equal(a.focus(email, { page: "T1", doc: 8 }, 100), "");
  assert.equal(a.focus(email, { page: "T2", doc: 7 }, 100), "");
  assert.equal(a.holds({ page: "T1", doc: 8 }), false);
  assert.equal(a.holds(null), false);
});

// A TAP IS MATCHED TO ITS FIELD (#1347) where the engine counts touches and says where the field is.
const said = (touches, inside, fills) => ({ touches, inside, fills });

test("a field the tap landed on is shown, whatever it is", () => {
  const a = new Arm(1000);
  a.tap(doc, 0, "", 3);
  assert.equal(a.focus(password, doc, 100, said(3, true, true)), "show");
});

test("a field the platform would fill, off the tap, ends it; a report older than the tap decides nothing", () => {
  const a = new Arm(1000);
  a.tap(doc, 0, "", 3);
  assert.equal(a.focus(password, doc, 50, said(2, false, true)), "", "read before the tap");
  assert.equal(a.holds(doc), true);
  assert.equal(a.focus(password, doc, 100, said(3, false, true)), "end");
  assert.equal(a.focus(password, doc, 110, said(3, true, true)), "", "and nothing after it is shown");
});

test("a plain field a tap elsewhere focused is shown once the report is newer than the tap", () => {
  const a = new Arm(1000);
  a.tap(doc, 0, "", 1);
  assert.equal(a.focus(email, doc, 50, said(0, false, false)), "");
  assert.equal(a.focus(email, doc, 100, said(1, false, false)), "show");
});

test("a newer report that nothing is focused ends a waiting tap at once, and an older one does not", () => {
  const a = new Arm(1000);
  a.tap(doc, 0, "", 2);
  assert.equal(a.focus("", doc, 50, said(1, false, false)), "");
  assert.equal(a.focus("", doc, 60, said(2, false, false)), "end");
});

test("within the tap's time a page cannot move a confirmed tap to a field the platform would fill", () => {
  const a = new Arm(1000);
  a.tap(doc, 0, "", 1);
  assert.equal(a.focus(email, doc, 100, said(1, true, false)), "show");
  assert.equal(a.focus(email, doc, 200, said(1, false, false)), "show", "the field itself may move");
  assert.equal(a.focus(password, doc, 300, said(1, true, true)), "end", "though it takes the first one's place");
});

test("a field confirmed at once is judged by the first report newer than the tap", () => {
  const a = new Arm(1000);
  a.tap(doc, 0, password, 2);
  assert.equal(a.focus("", doc, 50, said(1, false, false)), "", "a report of nothing from before the tap");
  assert.equal(a.focus(password, doc, 60, said(1, false, true)), "");
  assert.equal(a.focus(password, doc, 100, said(2, false, true)), "end", "it had moved from under the tap");
  a.tap(doc, 0, password, 3);
  assert.equal(a.focus(password, doc, 100, said(3, true, true)), "show");
  assert.equal(a.focus(password, doc, 200, said(3, false, true)), "show", "judged, it may move");
  assert.equal(a.focus("", doc, 300, said(3, false, false)), "end");
});

test("the keyboard button waits out its time, and raises no field the platform would fill focused after it", () => {
  const a = new Arm(1000);
  a.tap(doc, 0, "", null);
  assert.equal(a.focus("", doc, 100, said(9, false, false)), "", "no report of nothing ends it");
  assert.equal(a.focus(password, doc, 200, said(9, false, true)), "end");
  a.tap(doc, 0, password, null);
  assert.equal(a.focus(password, doc, 100, said(9, false, true)), "show", "the field already focused is the one asked for");
});

test("where a tap landed, and which fields the platform fills", () => {
  const boxes = [[100, 200, 50, 20], [10, 200, 40, 20]];
  assert.equal(tapInside({ x: 120, y: 210 }, boxes), true);
  assert.equal(tapInside({ x: 20, y: 210 }, boxes), true, "its label");
  assert.equal(tapInside({ x: 150 + TAP_SLOP, y: 220 + TAP_SLOP }, boxes), true);
  assert.equal(tapInside({ x: 151 + TAP_SLOP, y: 210 }, boxes), false);
  assert.equal(tapInside({ x: 120, y: 221 + TAP_SLOP }, boxes), false);
  assert.equal(tapInside({ x: 120, y: 199 - TAP_SLOP }, boxes), false);
  for (const none of [undefined, null, [], "x", [[1, 2, 3]], [[0, 0, 0, 0]], [[0, 0, "9", 9]]]) {
    assert.equal(tapInside({ x: 1, y: 1 }, none), false);
  }
  assert.equal(tapInside(null, boxes), false);
  const fills = (v) => fillsField(mirrorFor(v));
  assert.equal(fills({ tag: "input", type: "password" }), true);
  assert.equal(fills({ tag: "input", type: "text", autocomplete: "one-time-code" }), true);
  assert.equal(fills({ tag: "input", type: "text", autocomplete: "off" }), false);
  assert.equal(fills({ tag: "textarea" }), false);
  assert.equal(fillsField(null), false);
});
