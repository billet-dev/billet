import { test } from "node:test";
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { Place } from "../viewer/core.js";

// EVERY ORDER, within bounds, of what a person, the page, the engine and the wire do, each state of all four visited once, with at
// most Q things on their way each way and D documents (PLACE_BOUNDS, [[Q, D, ...what else is WITH it], ...]). What the engine says goes in one
// stream, and of what it has not sent yet the newest report and the newest picture replace the last. The page is H (a
// hiding field has the focus), V (a visible one) or N (none).
//
// WHAT COMES LATE, TWICE OR NEVER is among them: a picture is drawn after a newer report, or cannot be decoded at
// all; one page is pictured under a second number for its input (doc) while it keeps its own (made); a report or a
// picture replaced by a newer one never comes; and what is sent for a picture the page has left does nothing. What
// is NOT here is the viewer's own part, which view.test.js has: what waits and in which order, a tap's settling, a
// report that cannot be read, and what a person is told. Nor are more than Q acts on their way at once.
let Q = 1, D = 2, WITH = [];
const goes = (w) => { if (w.focus === "H" && !w.finished) w.ended = true; w.finished = false; };
// WHAT IS ON ITS WAY is never changed, only put there and taken.
const clone = (w) => ({ ...w, s: Object.assign(new Place(), w.s), in: w.in.slice(), out: w.out.slice(), decoding: w.decoding.slice() });
const start = () => ({ s: Object.assign(new Place(), { shown: "1" }), n: 0, act: 0, lt: 0, seen: 1, made: 1, held: true, decoding: [], finished: false, ended: false, doc: 1, focus: "N", shown: 1, in: [], out: [], pic: 0, report: null, read: { done: 0, chosen: 0, entered: 0 }, done: 0, chosen: 0, entered: 0,
  // last is what became of the person's last letter, and told whether the viewer had heard of the field since they chose.
  last: "", told: 0, word: 0 });
const push = (w, x) => { w.n++; w.in.push({ ...x, n: w.n, doc: w.shown, made: w.seen }); };
const acts = (w) => { w.act = w.n; w.told = 0; w.since = false; w.byEnter = false; };
const hiddenNow = (w) => w.word === w.seen && w.s.asked === 0;
const enterHidden = (w) => hiddenNow(w) && w.s.inside !== "";
const events = {
  "page: hiding field": (w) => { if (w.focus === "H") return false; w.focus = "H"; w.ever = true; },
  "page: visible field": (w) => { if (w.focus === "V") return false; goes(w); w.focus = "V"; },
  "page: no field": (w) => { if (w.focus === "N") return false; goes(w); w.focus = "N"; },
  "page: another document": (w) => { if (w.made >= D) return false; goes(w); w.doc++; w.made++; w.held = true; w.focus = "N"; w.pic = { doc: w.doc, made: w.made }; w.report = { ...w.read, at: "", word: "N", doc: w.doc, made: w.made }; },
  "engine: a second picture of the page": (w) => { if (!w.held || !WITH.includes("renumbered")) return false; w.held = false; w.doc++; w.pic = { doc: w.doc, made: w.made }; w.report = null; },
  "engine: sends the picture": (w) => { if (!w.pic || w.out.length >= Q) return false; w.out.push({ pic: w.pic }); w.pic = 0; },
  "engine: sends the report": (w) => { if (!w.report || w.out.length >= Q) return false; w.out.push(w.report); w.report = null; },
  "they: a letter": (w) => {
    if (w.in.length >= Q) return false;
    const may = w.s.may();
    if (may !== "yes") { w.kept = may; return; }
    const hidden = hiddenNow(w);
    push(w, { t: "letter", hidden, over: w.s.inside === "" && w.s.entered > 0, told: w.told === w.seen }); w.finished = false; w.begun = w.begun || hidden; w.lt = w.n; if (hidden) w.told = w.seen;
    w.s.types(w.n, hidden); w.since = true;
  },
  "they: Enter": (w) => { if (w.in.length >= Q || w.s.may() !== "yes") return false; push(w, { t: "enter", hidden: enterHidden(w) }); w.s.asks(w.n, true); acts(w); w.byEnter = true; },
  "they: Tab or a click to a hiding field": (w) => { if (w.in.length >= Q) return false; push(w, { t: "choose", to: "H" }); w.s.asks(w.n); acts(w); },
  "they: Tab or a click elsewhere": (w) => { if (w.in.length >= Q) return false; push(w, { t: "choose", to: "V" }); w.down = WITH.includes("released"); w.s.asks(w.n); acts(w); },
  "they: let the button go": (w) => { if (w.in.length >= Q || !w.down) return false; w.down = false; push(w, { t: "choose", to: "" }); w.s.asks(w.n); acts(w); },
  "engine: takes one": (w) => {
    const x = w.in.shift();
    if (!x) return false;
    w.done = x.n;
    const there = x.doc === w.doc, hides = w.focus === "H";
    if (x.t === "choose") { w.last = ""; if (there) { w.chosen = x.n; w.why = ""; if (x.to) { goes(w); w.focus = x.to; } w.ended = false; w.begun = false; w.finished = false; w.ever ||= x.to === "H"; w.broken = false; } return; }
    if (w.broken || !there || (x.hidden && !hides)) { if (x.hidden && !w.broken) { w.broken = true; w.why = !there && x.made === w.made ? "shown again" : w.ended || x.made !== w.made ? "" : x.over ? "finished" : "nothing"; } w.last = x.t === "enter" ? "" : w.last; return; }
    if (x.t === "enter") { if (hides) { w.entered = x.n; w.ended = false; w.begun = false; w.finished = !w.in.some((y) => y.t === "letter"); } w.last = ""; return; }
    // THE RULE ITSELF: two letters with nothing of theirs between them go to one field.
    if (w.last[0] === "H" && !hides && (x.told || w.last === "H!")) w.wrong = true;
    if (hides) w.finished = false;
    w.last = hides ? (x.told ? "H!" : "H") : "V";
  },
  "engine: reads the focus": (w) => { w.read = { done: w.done, chosen: w.chosen, entered: w.entered }; w.report = { ...w.read, at: w.focus === "H" ? String(w.made) : "", word: w.focus, doc: w.doc, made: w.made }; },
  "viewer: a picture is decoded": (w) => { const p = w.decoding[0]; if (!p) return false; w.decoding = w.decoding.slice(1); w.shown = p.doc; w.seen = p.made; w.s.shows(String(p.made)); },
  "viewer: a picture cannot be decoded": (w) => { if (!w.decoding[0] || !WITH.includes("undecoded")) return false; w.decoding = w.decoding.slice(1); },
  "wire: one arrives": (w) => {
    const r = w.out.shift();
    if (!r) return false;
    if (!r.pic) w.heard = Math.max(w.heard || 0, r.done);
    if (r.pic) { w.decoding = [...w.decoding.slice(0, 1), r.pic]; if (!WITH.includes("late")) events["viewer: a picture is decoded"](w); return; }
    w.s.hears(r);
    // THE FIELD THEY TYPED FOR AGAIN is told to have lost the focus, though it may have it back.
    if (r.at === "" && w.begun) w.ended = true;
    w.word = r.word === "H" ? r.made : 0;
    // TOLD OF THE FIELD by a word newer than what they did last: before it, it is as it always was.
    // AFTER THEIR ENTER only one that covers something typed since.
    if (r.at !== "" && r.done >= w.act && (!(w.byEnter || r.entered > r.chosen) || (w.lt > w.act && r.done >= w.lt))) w.told = r.made; else if (!w.since) w.told = 0;
  },
};
// key is all of a state that what comes after it can depend on. A NUMBER COUNTS ONLY AGAINST OTHERS: how far the
// engine was only by whether it had done what they did last, and a choice or an Enter the viewer has heard of not at
// all, since what comes is always newer.
const key = (w) => {
  const s = w.s;
  const c = (n) => (n > s.chosen ? n : 0), e = (n) => (n > s.entered ? n : 0);
  const typed = e(s.typed);
  const said = [w, w.read, w.report, ...w.out].filter((r) => r && !r.pic);
  const nums = [...new Set([0, typed, ...w.in.map((x) => x.n), ...said.flatMap((r) => [c(r.chosen), e(r.entered)])])].sort((a, b) => a - b);
  const o = (n) => nums.indexOf(n);
  // WHETHER A REPORT TELLS THEM OF THEIR FIELD (see "wire: one arrives") as far as that can still change: one from
  // before what they did last never will, and one that does not cover what was typed never does.
  const afterEnter = (r) => w.byEnter || r.entered > r.chosen;
  const tells = (r) => r.done < w.act ? 0 : !afterEnter(r) ? 1 : w.lt > w.act && r.done >= w.lt ? 2 : 3;
  const rep = (r) => r.pic ? [r.pic.doc, r.pic.made] : [tells(r), typed > 0 && r.done >= s.typed, o(c(r.chosen)), o(e(r.entered)), r.word, r.doc, r.made];
  const entry = said.some((r) => e(r.entered) > 0) || w.in.some((x) => x.t === "enter") ? s.entry : "";
  return JSON.stringify([s.inside, s.gone, s.at, s.asked > 0, o(typed), w.doc, w.focus, w.shown, w.seen, rep({ ...w, word: "", doc: 0 }), entry, w.last[0] === "H" ? w.last : "", w.told, w.entered > w.chosen, !!w.since, !!w.ever, w.word, !!w.broken, w.why || "",
    w.made, w.held, w.focus === "H" && w.finished, w.ended, !!w.down, !w.ended && !!w.begun, tells(w) === 0 && !!w.byEnter, w.decoding.map((p) => [p.doc, p.made]), w.pic && [w.pic.doc, w.pic.made], w.report && rep(w.report), rep({ ...w.read, word: "", doc: 0 }), w.in.map((x) => [x.t, x.to, x.hidden, x.over, x.made, x.told, x.doc, o(x.n), x.n > w.act]), w.out.map(rep)]);
};

// digest stands for a key in what the search has seen, whose keys would fill its memory long before it ends: 128 bits,
// so two of some hundred million alike are not to be expected.
const digest = (k) => createHash("md5").update(k).digest("latin1");
// Digests is a set of them, in parts, since one Set holds no more than some 16 million.
class Digests {
  parts = Array.from({ length: 256 }, () => new Set());
  // adds says whether k is new to it.
  adds(k) { const p = this.parts[k.charCodeAt(0)], n = p.size; return p.add(k).size > n; }
}

// must is assert.ok whose words are made only once they are needed.
const must = (ok, says) => { if (!ok) assert.fail(says()); };

// settle carries out all that is on its way, and has the page read and told once more.
const settle = (w) => {
  w = clone(w);
  const go = (e) => events[e](w) !== false;
  while (go("engine: takes one"));
  go("engine: reads the focus");
  if (w.shown !== w.doc && !w.decoding.some((p) => p.doc === w.doc) && !w.out.some((x) => x.pic && x.pic.doc === w.doc)) w.pic = { doc: w.doc, made: w.made };
  for (let more = true; more;) {
    more = go("viewer: a picture is decoded") | go("wire: one arrives") | go("engine: sends the picture") | go("engine: sends the report");
  }
  return w;
};

for (const [q, d, ...with_] of JSON.parse(process.env.PLACE_BOUNDS || '[[1,2,"renumbered","late"]]')) test(`what is typed after a field ended goes nowhere, and a choice always lets them type again: ${[q, "on the way,", d, "documents", ...with_].join(" ")}${process.env.PLACE_BOUNDS ? "" : ", the shortest orders"}`, () => {
  Q = q; D = d; WITH = with_;
  // EACH STATE BY ITS PLACE IN THE QUEUE, with the one it came from and the event that led to it.
  const names = Object.keys(events), seen = new Digests(), judged = new Digests(), queue = [start()], parents = [0], led = [-1];
  seen.adds(digest(key(queue[0])));
  const path = (i) => { const out = []; for (; i > 0; i = parents[i]) out.unshift(names[led[i]]); return out.join(" > "); };
  let stops = 0, waits = 0, done = true;
  for (let i = 0; i < queue.length; i++) {
    // THE SHORTEST ORDERS FIRST, as many as an ordinary run has time for; PLACE_BOUNDS asks for all of them.
    if (!process.env.PLACE_BOUNDS && i >= 300000) { done = false; break; }
    const w = queue[i], from = i;
    queue[i] = null;
    // NOTHING IS WAITED FOR FOREVER.
    const still = settle(w);
    must(still.s.may() !== "wait", () => `still held, after ${path(from)}`);
    // STOPPED ONLY WHERE a field they were in went from under them, or something was lost, for such a field or its
    // page having gone, for a page pictured again
    // while it was on its way, which the engine takes nothing on, or for one they had finished as it went.
    must(still.s.may() === "yes" || still.ended || (still.broken && still.why !== "nothing"), () => `stopped though no field ended, after ${path(from)}`);
    // WHAT COMES AFTER IT IS SETTLED, once for each it settles to.
    if (judged.adds(digest(key(still)))) {
      // A CHOICE ON THE PAGE SHOWN LETS THEM GO ON, wherever it took them.
      for (const to of ["they: Tab or a click to a hiding field", "they: Tab or a click elsewhere"]) {
        const c = clone(still);
        events[to](c);
        must(settle(c).s.may() === "yes", () => `still stopped once they chose, after ${path(from)}`);
      }
      // THEY FINISHED IT: once an Enter in the field and all before it is heard of, no page takes their typing from them.
      if (still.s.may() === "yes" && still.focus === "H" && !still.broken) {
        const click = "they: Tab or a click elsewhere", up = "they: let the button go";
        for (const how of [["they: Enter"], ["they: Tab or a click to a hiding field", "they: Enter"], ["they: Enter", "settle", "they: Enter", "page: another document"],
          [click, up, "settle", click, up, "page: another document"], [click, up, "settle", click, "page: another document", up]]) {
          let c = clone(still);
          Q = 9;
          for (const e of how) { if (e === "settle") c = settle(c); else events[e](c); }
          Q = q;
          c = settle(c);
          for (const e of ["settle", "page: no field", "page: visible field", "page: another document", "page: hiding field", "engine: a second picture of the page"]) {
            if (e !== "settle") events[e](c);
            c = settle(c);
            must(c.s.may() === "yes" && !c.broken, () => `stopped after ${how.join(", ")} and ${e}, after ${path(from)}`);
          }
        }
      }
    }
    must(w.ever || w.s.may() === "yes", () => `stopped with no hiding field anywhere, after ${path(from)}`);
    stops += w.s.may() === "no"; waits += w.s.may() === "wait";
    for (const [e, name] of names.entries()) {
      const next = clone(w);
      next.wrong = false;
      if (events[name](next) === false) continue;
      // BEFORE IT IS TAKEN FOR ONE SEEN, since its key says neither.
      must((next.s.asked > 0) === ((next.heard || 0) < next.act), () => `waits for no answer, or for none that is to come, after ${path(from)} > ${name}`);
      must(!next.wrong, () => `two letters in two fields, after ${path(from)} > ${name}`);
      if (seen.adds(digest(key(next)))) { queue.push(next); parents.push(from); led.push(e); }
    }
  }
  console.log(`# ${done ? "complete" : "not complete"}: ${queue.length} states, ${stops} stopped, ${waits} waiting`);
  assert.ok(stops > 0 && waits > 0);
});

// TWO ACTS ON THEIR WAY, which the search above does not go through at its ordinary bounds.
test("an Enter ends the field of the page it was sent to, whatever they did on the next before its answer", () => {
  const s = new Place();
  s.shows("1");
  s.hears({ done: 0, chosen: 0, entered: 0, at: "1" });
  s.types(1, true);
  s.asks(2, true);
  s.shows("2");
  s.asks(3);
  s.hears({ done: 2, chosen: 0, entered: 2, at: "2" });
  assert.equal(s.inside, "2", "the next page's field is one they are in");
  s.shows("3");
  s.hears({ done: 3, chosen: 0, entered: 2, at: "" });
  assert.equal(s.may(), "no");
});

test("what is typed after an Enter begins the field again only once a report covers it", () => {
  const s = new Place();
  s.shows("1");
  s.hears({ done: 0, chosen: 0, entered: 0, at: "1" });
  s.asks(1, true);
  s.types(2, false);
  s.hears({ done: 1, chosen: 0, entered: 1, at: "1" });
  s.hears({ done: 2, chosen: 0, entered: 1, at: "" });
  assert.equal(s.may(), "yes", "no report covers what they typed");
  s.types(3, false);
  s.hears({ done: 3, chosen: 0, entered: 1, at: "1" });
  s.hears({ done: 3, chosen: 0, entered: 1, at: "" });
  assert.equal(s.may(), "no");
});

// WHAT TAKES MORE STEPS than the ordinary run goes through, each on its own.
test("they are in a field again by typing in it after an Enter, and in one they typed for before any report", () => {
  const said = (s, done, entered, at, chosen = 0) => s.hears({ done, chosen, entered, at });
  const entered = () => {
    const s = new Place();
    s.shows("1");
    said(s, 0, 0, "1");
    s.asks(1, true);
    s.types(2, false);
    return s;
  };
  let s = entered();
  said(s, 1, 1, "1");
  said(s, 2, 1, "1");
  said(s, 2, 1, "");
  assert.equal(s.may(), "no", "the letter's own report came after the Enter's");
  s = entered();
  said(s, 2, 1, "1");
  said(s, 2, 1, "");
  assert.equal(s.may(), "no", "one report was of both");
  s = new Place();
  s.shows("1");
  s.types(1, true);
  said(s, 1, 0, "");
  assert.equal(s.may(), "no", "their platform filled one no report had named");
});

test("one choice is answered once", () => {
  const s = new Place();
  s.shows("1");
  s.asks(1);
  s.hears({ done: 1, chosen: 1, entered: 0, at: "1" });
  s.hears({ done: 1, chosen: 1, entered: 0, at: "" });
  assert.equal(s.may(), "no");
});
