// What the React Native wrapper says to the viewer page and reads from it (#1026,
// ADR-050), apart from React so it is tested on its own: the viewer URL it may show,
// the script that hands the page its token, the page's events, and the view's state
// machine (startView, step), which BilletLiveView.js only drives.

const PREFIX = "billet.live-view.";
const TOKEN = /^blv_[A-Za-z0-9_-]{43}$/;
const VIEWER = /^\/browser\/sessions\/[0-9a-f]{32}\/live$/;
// LOOPBACK is a host on this machine alone, as billet's configuration takes one for plain
// http: localhost, any 127.0.0.0/8 address, or [::1].
const LOOPBACK = /^(localhost|127\.\d{1,3}\.\d{1,3}\.\d{1,3}|\[::1\])$/;

// viewerURL is viewerUrl when it is a session's viewer page (viewer_url as billet
// answered it), or null.
export function viewerURL(viewerUrl) {
  let url;
  try {
    url = new URL(viewerUrl);
  } catch {
    return null;
  }
  // HTTPS, OR PLAIN HTTP ON THIS MACHINE ALONE, and a host named: React Native's URL takes text without one.
  const secure = url.protocol === "https:" || (url.protocol === "http:" && LOOPBACK.test(url.hostname));
  if (!secure || !url.hostname || !VIEWER.test(url.pathname) || /[?#]/.test(viewerUrl) || url.username || url.password) {
    return null;
  }
  return url;
}

// isViewer says a navigation is to the viewer page itself, its address and nothing more: the WebView
// shows nothing else.
export function isViewer(candidate, viewerUrl) {
  const want = viewerURL(viewerUrl);
  return !!want && candidate === want.origin + want.pathname;
}

// fromViewer says a message's sender, as the WebView names it, is the viewer page: iOS names the
// page's address, and Android its origin alone (react-native-webview 14.0.1 on WebView 133, measured
// 2026-12-24; an older WebView names the address). AN ORIGIN SAYS NOT WHICH DOCUMENT OF IT SPOKE, nor
// which frame. That origin is the edge's own and is trusted, and the viewer page may hold no frame;
// openScript's script checks, as it hands the token over, that it runs in the top document at the
// viewer's address; and step takes no event a stage does not expect.
export function fromViewer(from, viewerUrl) {
  const want = viewerURL(viewerUrl);
  return !!want && (from === want.origin || isViewer(from, viewerUrl));
}

// openScript is the script the wrapper injects once the page said it is ready: it hands
// the page the token through the function only a top-level viewer page defines, and only
// when the document it runs in is that viewer page, at viewerUrl's own address; an
// injection that lands in any other document gives it nothing. The token is held to its
// own alphabet first, so it is a JSON string and nothing more.
export function openScript(token, viewerUrl) {
  const url = viewerURL(viewerUrl);
  if (typeof token !== "string" || !TOKEN.test(token) || !url) {
    return null;
  }
  const where = JSON.stringify(url.origin + url.pathname);
  return `(function(){if(window.top===window&&location.href===${where}&&` +
    `typeof window.billetLiveViewOpen==="function"){window.billetLiveViewOpen(${JSON.stringify(token)});}})();true;`;
}

// messageEvent is a WebView's message as the page's event, or null for what is not the viewer's.
export function messageEvent({ data, url: from }, viewerUrl) {
  return fromViewer(from, viewerUrl) ? parseEvent(data) : null;
}

// parseEvent is one of the page's messages as an event: {type, ...} without the
// prefix, or null for anything else. The page sends ready, connected, session, input and ended.
export function parseEvent(data) {
  let d;
  try {
    d = JSON.parse(data);
  } catch {
    return null;
  }
  if (!d || typeof d.type !== "string" || !d.type.startsWith(PREFIX)) {
    return null;
  }
  const type = d.type.slice(PREFIX.length);
  switch (type) {
    case "ready":
    case "connected":
      return { type };
    case "input":
      return d.waits === true ? { type, held: d.held === true, waits: true } : { type, held: d.held === true };
    case "session":
      return { type, recordsHosts: d.records_hosts === true };
    case "ended":
      return d.departed === true
        ? { type, why: typeof d.why === "string" ? d.why : "lost", code: typeof d.code === "number" ? d.code : 0,
          departed: true }
        : { type, why: typeof d.why === "string" ? d.why : "lost", code: typeof d.code === "number" ? d.code : 0 };
    default:
      return null;
  }
}

// EFFECTS are every effect step may ask for; the component handles each (#1348, held to it
// by rnview.test.js).
export const EFFECTS = Object.freeze(["tell", "inject", "focus", "over", "armReady", "armConnect", "clearConnect"]);

// READY_WAIT is how long the page has to say it is ready before the view ends as
// unavailable and its token is dropped, and then how long it has from the hand-off to say
// it connected or ended.
export const READY_WAIT = 20000;

// THE VIEW'S STATE MACHINE (#1348), apart from React so every stage is tested on its own:
// waiting (the token held for the page's ready), handed (given, the page not yet
// connected), open, and ended. startView is a view mounted at now, on the clock both
// deadlines are kept on; step is the next state for one input at now, and what the
// component must do for it, in order:
//   tell(event)         the application's onEvent
//   inject(script)      the hand-off, into the WebView
//   focus               the WebView made the one the device types into
//   over                the WebView goes
//   armReady(ms)        the ready deadline, ms from now
//   armConnect(ms)      the connect deadline, ms from now, replacing any armed
//   clearConnect        the connect deadline cancelled
// An input is a parsed event from the viewer's own address ({type: "message", event,
// canInject}), the WebView starting a load ({type: "loadStart"}) or losing its page
// ({type: "lost"}), a deadline's timer ({type: "readyTimeout"}, {type: "connectTimeout"}),
// or the component's effect run ({type: "rearm"}). The state holds the token
// while the hand-off waits, and not once it is handed or the view ended.
export function startView(token, now) {
  return { stage: "waiting", token, loading: false, readyBy: now + READY_WAIT, connectBy: 0 };
}

export function step(state, input, now, viewerUrl) {
  const next = { ...state };
  const effects = [];

  // END HERE: the one ending the component gives, once, its token and its WebView gone.
  const endHere = (why) => {
    next.token = null;
    if (next.stage === "ended") {
      return;
    }
    next.stage = "ended";
    effects.push({ type: "clearConnect" }, { type: "over" }, { type: "tell", event: { type: "ended", why, code: 0 } });
  };

  // A HAND-OFF THAT CANNOT HAPPEN ends the view as unavailable.
  const fail = () => {
    next.token = null;
    if (next.stage === "waiting") {
      endHere("unavailable");
    }
  };

  switch (input.type) {
    case "rearm":
      // AN EFFECT RUN AGAIN (a refresh in development, a hidden screen shown again) arms
      // what is left of each deadline, never a fresh one.
      effects.push({ type: "armReady", ms: Math.max(0, next.readyBy - now) });
      if (next.stage === "handed") {
        effects.push({ type: "armConnect", ms: Math.max(0, next.connectBy - now) });
      }
      break;
    case "readyTimeout":
      if (next.stage === "waiting") {
        fail();
      }
      break;
    case "connectTimeout":
      if (next.stage === "handed") {
        endHere("unavailable");
      }
      break;
    case "lost":
      // A WEBVIEW WHOSE PAGE DIED after the hand-off ends the view as lost; before it, as a
      // failed hand-off; after the view ended, it takes its WebView and tells nothing.
      if (next.stage === "waiting") {
        fail();
      } else if (next.stage === "ended") {
        effects.push({ type: "over" });
      } else {
        endHere("lost");
      }
      break;
    case "loadStart":
      // A SECOND DOCUMENT LOADING after the hand-off has lost the first and its token,
      // whether or not it ever says ready; a view already ended loses its WebView. THE FIRST IS THE
      // PAGE'S OWN, even one told of after its ready: a second document's ready ends the view too.
      if (!next.loading) {
        next.loading = true;
      } else if (next.stage === "handed" || next.stage === "open") {
        endHere("lost");
      } else if (next.stage === "ended") {
        effects.push({ type: "over" });
      }
      break;
    case "message":
      onMessage(next, input, now, viewerUrl, effects, endHere, fail);
      break;
    default:
      break;
  }

  // THE TOKEN IS HELD WHILE THE VIEW WAITS AND NOWHERE ELSE: a view that leaves waiting by any
  // way but the hand-off keeps none either.
  if (next.stage !== "waiting") {
    next.token = null;
  }

  return { state: next, effects };
}

// onMessage is step's answer to one of the page's events, into next and effects.
function onMessage(next, input, now, viewerUrl, effects, endHere, fail) {
  const ev = input.event;
  if (ev.type === "ready") {
    // A SECOND READY is a page that reloaded after its token went: it holds none now.
    if (next.stage === "handed" || next.stage === "open") {
      endHere("lost");
      return;
    }
    if (next.stage !== "waiting") {
      return;
    }
    // A READY PAST ITS DEADLINE, its timer late or not, is given nothing.
    if (now > next.readyBy) {
      fail();
      return;
    }
    const script = openScript(next.token, viewerUrl);
    if (!script || !input.canInject) {
      fail();
      return;
    }
    next.token = null;
    next.stage = "handed";
    // THE CONNECT DEADLINE: an injection that landed in a document reloaded meanwhile
    // reaches no opener, and the view then ends rather than waiting forever.
    next.connectBy = now + READY_WAIT;
    effects.push({ type: "armConnect", ms: READY_WAIT }, { type: "inject", script });
    return;
  }
  if (next.stage === "ended") {
    // A DOCUMENT GOING after the view ended takes the WebView kept to show why; nothing
    // more is told.
    if (ev.type === "ended" && ev.departed) {
      effects.push({ type: "over" });
    }
    return;
  }
  // WHAT THE STAGE DOES NOT EXPECT IS NOTHING: a page connects or ends once it was
  // given the token, and says the rest once connected.
  if (ev.type === "ended" ? next.stage === "waiting" : next.stage !== (ev.type === "connected" ? "handed" : "open")) {
    return;
  }
  if (ev.type === "connected") {
    // A CONNECTION PAST ITS DEADLINE, its timer late or not, is an ending.
    if (now > next.connectBy) {
      endHere("unavailable");
      return;
    }
    next.stage = "open";
    effects.push({ type: "clearConnect" });
  } else if (ev.type === "ended") {
    // A DOCUMENT GOING (a reload) ends the view and takes the WebView with it, so the page
    // that replaces it is never left waiting for a token.
    if (ev.departed) {
      endHere("lost");
      return;
    }
    next.stage = "ended";
    effects.push({ type: "clearConnect" });
  } else if (ev.type === "input" && ev.held && ev.waits && next.stage === "open") {
    // THE PERSON MAY USE THE PAGE NOW. iOS raises no keyboard for the first tap in a WebView that is not
    // yet the first responder (measured on iOS 27.2, 2026-12-24); this makes it so and raises none.
    // Only for a viewer that says it waits for a touch: an earlier one takes a keyboard's next key at once.
    effects.push({ type: "focus" });
  }
  effects.push({ type: "tell", event: ev.type === "input" ? { type: "input", held: ev.held } : ev });
}
