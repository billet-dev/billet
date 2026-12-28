// The React Native wrapper's view, as its state machine says it (#1348): every stage
// (waiting, handed, open, ended), both deadlines, a second ready, and the WebView losing its
// page, driven through protocol.js's step with no React and no WebView.

import assert from "node:assert/strict";
import { test } from "node:test";
import vm from "node:vm";

import { readFileSync } from "node:fs";

import * as protocol from "../react-native/protocol.js";

const { EFFECTS, READY_WAIT, parseEvent, startView, step } = protocol;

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
  // THE DEADLINE ARMED BEFORE THE INJECTION: an injection that throws leaves a deadline, not a
  // view handed its token and waiting forever.
  assert.deepEqual(effects.filter((e) => e.at === 10).map((e) => e.type), ["armConnect", "inject"]);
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
  // THE WEBVIEW GOES BEFORE THE APPLICATION HEARS: an onEvent that throws leaves no view it was
  // told had ended still showing.
  assert.deepEqual(handed.effects.filter((e) => e.at === 10 + READY_WAIT).map((e) => e.type),
    ["clearConnect", "over", "tell"]);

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
  // THE PAGE'S OWN FIRST LOAD, while the view waits, changes nothing and keeps its WebView.
  const first = run([5, { type: "loadStart" }]);
  assert.deepEqual(first.effects, []);
  assert.equal(first.state.stage, "waiting");
  assert.equal(first.state.token, TOKEN);
  assert.deepEqual(told(run([5, { type: "loadStart" }], [10, ready], [15, { type: "loadStart" }]).effects),
    [{ type: "ended", why: "lost", code: 0 }]);

  const ended = { type: "message", event: { type: "ended", why: "released", code: 4000 } };
  const after = run([5, { type: "loadStart" }], [10, ready], [20, connected], [30, ended], [40, { type: "loadStart" }]);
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

test("an event its stage does not expect changes nothing and is told to no one", () => {
  const input = { type: "message", event: { type: "input", held: true } };
  const session = { type: "message", event: { type: "session", recordsHosts: true } };
  const ended = { type: "message", event: { type: "ended", why: "released", code: 4000 } };
  const stages = { waiting: [[], [connected, input, session, ended]], handed: [[[10, ready]], [input, session]],
    open: [[[10, ready], [20, connected]], [connected]] };
  for (const [stage, [before, events]] of Object.entries(stages)) {
    for (const event of events) {
      const was = run(...before);
      const is = run(...before, [30, event]);
      assert.equal(is.state.stage, stage);
      assert.deepEqual(is, was, `${event.event.type} while ${stage}`);
    }
  }
  assert.equal(told(run([5, connected], [10, ready], [20, connected]).effects).length, 1, "the hand-off goes on after one");
});

test("the page's own load told of after its ready loses nothing; the next one does", () => {
  for (const before of [[[10, ready]], [[10, ready], [20, connected]]]) {
    const own = run(...before, [30, { type: "loadStart" }]);
    assert.deepEqual(own.effects, run(...before).effects);
    assert.deepEqual(told(run(...before, [30, { type: "loadStart" }], [40, { type: "loadStart" }]).effects).at(-1),
      { type: "ended", why: "lost", code: 0 });
    assert.deepEqual(told(run(...before, [40, ready]).effects).at(-1), { type: "ended", why: "lost", code: 0 });
  }
});

test("a view that ends before the hand-off holds no token, and one the page is going from is lost", () => {
  for (const input of [{ type: "lost" }, { type: "readyTimeout" }]) {
    const { state, effects } = run([5, input]);
    assert.equal(state.stage, "ended");
    assert.equal(state.token, null);
    assert.ok(!has(effects, "inject"));
  }

  const departed = { type: "message", event: { type: "ended", why: "lost", code: 0, departed: true } };
  const { state, effects } = run([10, ready], [20, departed]);
  assert.equal(state.stage, "ended");
  assert.deepEqual(told(effects), [{ type: "ended", why: "lost", code: 0 }]);
});

test("a first load told of after the viewer's own ending leaves the page that says why", () => {
  const refused = { type: "message", event: { type: "ended", why: "refused", code: 1013 } };
  const { effects } = run([10, ready], [20, refused], [30, { type: "loadStart" }]);
  assert.deepEqual(told(effects), [{ type: "ended", why: "refused", code: 1013 }]);
  assert.ok(!has(effects, "over"));
  assert.ok(has(run([10, ready], [20, refused], [30, { type: "loadStart" }], [40, { type: "loadStart" }]).effects, "over"));
});

test("the component handles every effect the state machine asks for", () => {
  const component = readFileSync(new URL("../react-native/BilletLiveView.js", import.meta.url), "utf8");
  for (const name of EFFECTS) {
    assert.ok(component.includes(`case "${name}":`), `BilletLiveView.js has no case for ${name}`);
  }

  // AND THE STATE MACHINE ASKS FOR NOTHING ELSE, over every input from every stage.
  const inputs = [ready, connected, { type: "lost" }, { type: "loadStart" }, { type: "readyTimeout" },
    { type: "connectTimeout" }, { type: "rearm" }, { type: "message", event: { type: "ended", why: "x", code: 1 } },
    { type: "message", event: { type: "ended", why: "x", code: 1, departed: true } }];
  const stages = [[], [[10, ready]], [[10, ready], [20, connected]], [[5, { type: "readyTimeout" }]]];
  for (const before of stages) {
    for (const input of inputs) {
      for (const e of run(...before, [30, input]).effects) {
        assert.ok(EFFECTS.includes(e.type), `step asked for ${e.type}`);
      }
    }
  }
});

test("the page's input and session events are told while the view is open", () => {
  const input = { type: "message", event: { type: "input", held: true } };
  const session = { type: "message", event: { type: "session", recordsHosts: true } };
  const { effects } = run([10, ready], [20, connected], [30, input], [40, session]);
  assert.deepEqual(told(effects), [{ type: "connected" }, { type: "input", held: true },
    { type: "session", recordsHosts: true }]);
});

test("the WebView is given the focus when its person may use the page, and never otherwise", () => {
  const input = (held, more = { waits: true }) => ({ type: "message", event: { type: "input", held, ...more } });
  const focus = (...in_) => run(...in_).effects.filter((e) => e.type === "focus").map((e) => e.at);
  assert.deepEqual(focus([10, ready], [20, connected], [30, input(true)]), [30]);
  assert.deepEqual(focus([10, ready], [20, connected], [30, input(false)]), [], "someone who only watches");
  assert.deepEqual(focus([10, ready], [20, input(true)]), [], "before it connected");
  assert.deepEqual(focus([10, ready], [20, connected], [30, input(true, {})]), [], "a viewer from before it");
  const { effects } = run([10, ready], [20, connected], [30, input(true)]);
  assert.deepEqual(told(effects), [{ type: "connected" }, { type: "input", held: true }]);
  const page = (more) => parseEvent(JSON.stringify({ type: "billet.live-view.input", held: true, ...more }));
  assert.deepEqual(page({ waits: true }), { type: "input", held: true, waits: true });
  assert.deepEqual(page({ waits: 1 }), { type: "input", held: true });
});

// mounted is BilletLiveView.js itself, given what it imports of protocol.js alone and a React of this
// test's own: the props it gives its WebView, null once it shows none, what it injected and what it told
// the application.
function mounted(t) {
  const file = readFileSync(new URL("../react-native/BilletLiveView.js", import.meta.url), "utf8");
  const imported = /^import \{ (.*) \} from "\.\/protocol";$/m.exec(file)[1].split(", ");
  const source = file
    .replace(/^import .*$/gm, "")
    .replace("export default function", "return function")
    .replace(/<WebView\n([\s\S]*?)\n\s*\/>/, (_, props) => `{${props.split("\n")
      .filter((line) => !line.trim().startsWith("//")).map((line) => {
        const [, name, , value] = /^\s+(\w+)(=\{(.*)\})?$/.exec(line);
        return `${name}: (${value ?? "true"})`;
      }).join(",\n")}}`);
  const injected = [];
  const events = [];
  // EACH HOOK KEEPS ITS OWN between renders, by the order it is called in.
  const kept = [];
  let at = 0;
  const hook = (make) => {
    if (at === kept.length) {
      kept.push(make());
    }
    return kept[at++];
  };
  const react = {
    useRef: (current) => hook(() => ({ current })),
    useState: (value) => {
      const state = hook(() => ({ value }));
      return [state.value, (next) => { state.value = next; }];
    },
    useMemo: (make) => hook(make),
    useCallback: (fn) => hook(() => fn),
    useEffect: (fn) => hook(() => { t.after(fn()); }),
  };
  const view = new Function(...Object.keys(react), ...imported, source)(...Object.values(react),
    ...imported.map((name) => protocol[name]));
  const render = () => {
    at = 0;
    return view({ viewerUrl: VIEWER, token: TOKEN, onEvent: (e) => events.push(e) });
  };
  const props = render();
  props.ref.current = { injectJavaScript: (script) => injected.push(script) };
  const say = (url, type, more) =>
    props.onMessage({ nativeEvent: { url, data: JSON.stringify({ ...more, type: `billet.live-view.${type}` }) } });
  return { props, injected, events, render, say };
}

test("the component hands the token to a page that names its origin alone, and to no other", (t) => {
  const origin = new URL(VIEWER).origin;
  for (const from of [VIEWER, origin]) {
    const { props, injected, events, render, say } = mounted(t);
    props.onLoadStart();
    for (const other of ["https://evil.example", "", undefined, `${VIEWER}#x`]) {
      say(other, "ready");
    }
    assert.equal(injected.length, 0, "another page's ready");
    say(from, "ready");
    assert.equal(injected.length, 1);
    // THE SCRIPT ITSELF, RUN: in the viewer's own top document it hands the token over once.
    const got = [];
    for (const [href, framed] of [[VIEWER, false], [`${VIEWER}#`, false], [VIEWER, true]]) {
      const window = { billetLiveViewOpen: (token) => got.push(token) };
      window.top = framed ? {} : window;
      vm.runInNewContext(injected[0], { window, location: { href } });
    }
    assert.deepEqual(got, [TOKEN]);
    say(from, "connected");
    say(from, "input", { held: true });
    assert.deepEqual(events, [{ type: "connected" }, { type: "input", held: true }]);
    assert.notEqual(render(), null);
    props.onLoadStart();
    assert.deepEqual(events.at(-1), { type: "ended", why: "lost", code: 0 });
    assert.equal(render(), null, "its WebView goes");
    assert.equal(injected.length, 1);
  }
});

test("the component navigates to the viewer's address alone", (t) => {
  const { props } = mounted(t);
  // THE LIBRARY OPENS WHAT THIS LIST LEAVES OUT in another app, asking the component nothing.
  assert.deepEqual(props.originWhitelist, ["*"]);
  assert.ok(props.onShouldStartLoadWithRequest({ url: VIEWER }));
  for (const url of [new URL(VIEWER).origin, `${VIEWER}?x=1`, `${VIEWER}#x`, "https://evil.example/", `${VIEWER}?`, `${VIEWER}#`,
    VIEWER.replace("://", "://u@"), "tel:1", "about:blank"]) {
    assert.ok(!props.onShouldStartLoadWithRequest({ url }), url);
  }
});

test("an address React Native's URL reads no host in is no viewer's", (t) => {
  const real = globalThis.URL;
  t.after(() => { globalThis.URL = real; });
  // React Native 0.88's URL reads each part of the text on its own, and refuses none.
  globalThis.URL = class {
    constructor(text) {
      Object.assign(this, { protocol: "https:", hostname: "", origin: "", search: "", hash: "", username: "",
        password: "", pathname: new real(VIEWER).pathname, href: text });
    }
  };
  assert.equal(protocol.viewerURL("https:malformed"), null);
  assert.ok(!protocol.fromViewer("", "https:malformed"));
});
