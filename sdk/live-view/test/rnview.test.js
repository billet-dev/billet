// The React Native wrapper's view, as its state machine says it (#1348): every stage
// (waiting, handed, open, ended), both deadlines, a second ready, and the WebView losing its
// page, driven through protocol.js's step with no React and no WebView.

import assert from "node:assert/strict";
import { test } from "node:test";

import { READY_WAIT, startView, step } from "../react-native/protocol.js";

const VIEWER = "https://edge.example/browser/sessions/" + "a".repeat(32) + "/live";
const TOKEN = "blv_" + "A".repeat(43);

const ready = { type: "message", event: { type: "ready" }, canInject: true };
const connected = { type: "message", event: { type: "connected" } };

// run drives inputs through step from a view mounted at 0, each at its time, and answers the
// final state and every effect, in order, with the time each came at.
function run(...inputs) {
  let state = startView(TOKEN, 0);
  const effects = [];
  for (const [at, input] of inputs) {
    const r = step(state, input, at, VIEWER);
    state = r.state;
    effects.push(...r.effects.map((e) => ({ at, ...e })));
  }
  return { state, effects };
}

const told = (effects) => effects.filter((e) => e.type === "tell").map((e) => e.event);
const has = (effects, type) => effects.some((e) => e.type === type);

test("a ready within its deadline hands the token over once and arms the connect deadline", () => {
  const { state, effects } = run([5, { type: "rearm" }], [10, ready]);
  assert.equal(state.stage, "handed");
  assert.equal(state.token, null, "the token is held nowhere once handed");
  assert.equal(state.connectBy, 10 + READY_WAIT);
  const inject = effects.filter((e) => e.type === "inject");
  assert.equal(inject.length, 1);
  assert.ok(inject[0].script.includes(JSON.stringify(TOKEN)));
  assert.deepEqual(effects.find((e) => e.type === "armConnect"), { at: 10, type: "armConnect", ms: READY_WAIT });
  assert.deepEqual(told(effects), []);
});

test("a ready past its deadline, or with nowhere to inject, is given nothing and ends the view", () => {
  for (const input of [[READY_WAIT + 1, ready], [10, { ...ready, canInject: false }]]) {
    const { state, effects } = run(input);
    assert.equal(state.stage, "ended");
    assert.equal(state.token, null);
    assert.ok(!has(effects, "inject"), "nothing injected");
    assert.ok(has(effects, "over"), "the WebView goes");
    assert.deepEqual(told(effects), [{ type: "ended", why: "unavailable", code: 0 }]);
  }
});

test("a token no viewer would take is given nothing", () => {
  let state = startView("not-a-token", 0);
  const r = step(state, ready, 10, VIEWER);
  state = r.state;
  assert.equal(state.stage, "ended");
  assert.ok(!has(r.effects, "inject"));
});

test("the ready deadline ends a view still waiting, and nothing after the hand-off", () => {
  const waiting = run([READY_WAIT, { type: "readyTimeout" }]);
  assert.deepEqual(told(waiting.effects), [{ type: "ended", why: "unavailable", code: 0 }]);
  assert.equal(waiting.state.token, null);

  const handed = run([10, ready], [READY_WAIT, { type: "readyTimeout" }]);
  assert.equal(handed.state.stage, "handed");
  assert.deepEqual(told(handed.effects), []);
});

test("a connection opens the view and clears its deadline; one past it, its timer late or not, ends it", () => {
  const open = run([10, ready], [20, connected]);
  assert.equal(open.state.stage, "open");
  assert.ok(has(open.effects.filter((e) => e.at === 20), "clearConnect"));
  assert.deepEqual(told(open.effects), [{ type: "connected" }]);

  const late = run([10, ready], [10 + READY_WAIT + 1, connected]);
  assert.equal(late.state.stage, "ended");
  assert.deepEqual(told(late.effects), [{ type: "ended", why: "unavailable", code: 0 }]);
});

test("the connect deadline ends a view handed its token, and nothing once it is open", () => {
  const handed = run([10, ready], [10 + READY_WAIT, { type: "connectTimeout" }]);
  assert.deepEqual(told(handed.effects), [{ type: "ended", why: "unavailable", code: 0 }]);

  const open = run([10, ready], [20, connected], [10 + READY_WAIT, { type: "connectTimeout" }]);
  assert.equal(open.state.stage, "open");
  assert.deepEqual(told(open.effects), [{ type: "connected" }]);
});

test("a second ready after the hand-off is a page that reloaded: the view ends as lost", () => {
  for (const before of [[[10, ready]], [[10, ready], [20, connected]]]) {
    const { state, effects } = run(...before, [30, ready]);
    assert.equal(state.stage, "ended");
    assert.equal(effects.filter((e) => e.type === "inject").length, 1, "the token went once");
    assert.deepEqual(told(effects).at(-1), { type: "ended", why: "lost", code: 0 });
  }
});

test("a WebView losing its page ends the view as its stage says, and once ended tells nothing more", () => {
  assert.deepEqual(told(run([5, { type: "lost" }]).effects), [{ type: "ended", why: "unavailable", code: 0 }]);
  assert.deepEqual(told(run([10, ready], [15, { type: "lost" }]).effects), [{ type: "ended", why: "lost", code: 0 }]);
  assert.deepEqual(told(run([10, ready], [20, connected], [25, { type: "lost" }]).effects),
    [{ type: "connected" }, { type: "ended", why: "lost", code: 0 }]);

  // ENDED BY THE VIEWER, its WebView kept to show why: a renderer dying then takes the
  // WebView and tells nothing.
  const ended = { type: "message", event: { type: "ended", why: "released", code: 4000 } };
  const after = run([10, ready], [20, connected], [30, ended], [40, { type: "lost" }]);
  assert.deepEqual(told(after.effects), [{ type: "connected" }, { type: "ended", why: "released", code: 4000 }]);
  assert.ok(!has(after.effects.filter((e) => e.at === 30), "over"), "an ending the viewer reports keeps its WebView");
  assert.ok(has(after.effects.filter((e) => e.at === 40), "over"), "a renderer dying then takes it");
});

test("a load starting after the hand-off loses the view; before it, nothing; after it ended, the WebView goes", () => {
  assert.deepEqual(told(run([5, { type: "loadStart" }]).effects), []);
  assert.deepEqual(told(run([10, ready], [15, { type: "loadStart" }]).effects),
    [{ type: "ended", why: "lost", code: 0 }]);

  const ended = { type: "message", event: { type: "ended", why: "released", code: 4000 } };
  const after = run([10, ready], [20, connected], [30, ended], [40, { type: "loadStart" }]);
  assert.equal(told(after.effects).length, 2);
  assert.ok(has(after.effects.filter((e) => e.at === 40), "over"));
});

test("a document going ends the view as lost and takes its WebView; once ended, it only takes the WebView", () => {
  const departed = { type: "message", event: { type: "ended", why: "lost", code: 0, departed: true } };
  const open = run([10, ready], [20, connected], [30, departed]);
  assert.deepEqual(told(open.effects).at(-1), { type: "ended", why: "lost", code: 0 });
  assert.ok(has(open.effects.filter((e) => e.at === 30), "over"));

  const ended = { type: "message", event: { type: "ended", why: "released", code: 4000 } };
  const after = run([10, ready], [20, connected], [30, ended], [40, departed], [50, connected]);
  assert.equal(told(after.effects).length, 2, "nothing more is told once ended");
  assert.ok(has(after.effects.filter((e) => e.at === 40), "over"));
});

test("the view ends once, however many endings follow", () => {
  const { effects } = run([5, { type: "readyTimeout" }], [6, { type: "lost" }], [7, ready],
    [8, { type: "connectTimeout" }]);
  assert.equal(told(effects).length, 1);
  assert.ok(!has(effects, "inject"));
});

test("an effect run again arms what is left of each deadline, never a fresh one", () => {
  const waiting = run([5000, { type: "rearm" }]);
  assert.deepEqual(waiting.effects, [{ at: 5000, type: "armReady", ms: READY_WAIT - 5000 }]);

  const handed = run([10, ready], [7000, { type: "rearm" }]);
  assert.deepEqual(handed.effects.filter((e) => e.at === 7000),
    [{ at: 7000, type: "armReady", ms: READY_WAIT - 7000 }, { at: 7000, type: "armConnect", ms: 10 + READY_WAIT - 7000 }]);

  const late = run([10, ready], [10 + READY_WAIT + 5, { type: "rearm" }]);
  assert.deepEqual(late.effects.filter((e) => e.type === "armConnect").at(-1).ms, 0);
});

test("the page's input and session events are told while the view is open", () => {
  const input = { type: "message", event: { type: "input", held: true } };
  const session = { type: "message", event: { type: "session", recordsHosts: true } };
  const { effects } = run([10, ready], [20, connected], [30, input], [40, session]);
  assert.deepEqual(told(effects), [{ type: "connected" }, { type: "input", held: true },
    { type: "session", recordsHosts: true }]);
});
