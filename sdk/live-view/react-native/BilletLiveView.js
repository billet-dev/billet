// billet's live view in a React Native app (#1026, ADR-050): one browser session's view
// in a react-native-webview WebView showing the viewer page billet's edge serves. The
// page asks for its token once it has loaded; this component hands it over by calling
// the page's own function with injected script, once, and drops it. The WebView shows
// the viewer page and nothing else: every other navigation is refused, and it keeps no
// cache or storage; on Android its incognito clears the cookies of every WebView of the app.
//
//   import BilletLiveView from "./BilletLiveView";
//   <BilletLiveView key={id} viewerUrl={viewer_url} token={token} onEvent={(e) => ...} style={{flex: 1}} />
//
// Its peer dependencies are react and react-native-webview. onEvent receives what the
// JavaScript SDK's onEvent does: connected, input (held) and ended (why, code). The
// viewer and the token are read when the component mounts: for another session or
// token, mount another (its key, the minted live view's own id, makes React do so), so a token never reaches a page it
// was not minted for.

import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { WebView } from "react-native-webview";

import { isViewer, messageEvent, startView, step, viewerURL } from "./protocol";

// monotonic is the clock both deadlines are kept on, which a device's clock corrected
// backwards never stretches.
const monotonic = () =>
  globalThis.performance && typeof globalThis.performance.now === "function" ? globalThis.performance.now() : Date.now();

export default function BilletLiveView({ viewerUrl, token, onEvent, style }) {
  const webview = useRef(null);
  // READ ONCE, AT MOUNT: a later viewerUrl or token is ignored, not mixed with these. The
  // view's state (protocol.js's step) holds the token while the hand-off waits, and
  // not after; its deadlines count from the first render.
  const viewer = useRef(viewerUrl);
  const view = useRef(null);
  if (view.current === null) {
    view.current = startView(token, monotonic());
  }
  const handler = useRef(onEvent);
  handler.current = onEvent;
  const url = useMemo(() => viewerURL(viewer.current), []);
  const readyTimer = useRef(0);
  const connectTimer = useRef(0);
  // OVER once the view's state says its WebView goes, on the render that follows: a view the
  // application was told had ended does not go on showing, or holding input.
  const [over, setOver] = useState(false);

  // DISPATCH: one input through the state machine, then what it says to do, in order.
  const dispatch = useCallback((input) => {
    const { state, effects } = step(view.current, input, monotonic(), viewer.current);
    view.current = state;
    for (const e of effects) {
      switch (e.type) {
        case "tell":
          if (handler.current) {
            handler.current(e.event);
          }
          break;
        case "inject":
          webview.current.injectJavaScript(e.script);
          break;
        case "focus":
          if (webview.current && typeof webview.current.requestFocus === "function") {
            webview.current.requestFocus();
          }
          break;
        case "over":
          setOver(true);
          break;
        case "armReady":
          clearTimeout(readyTimer.current);
          readyTimer.current = setTimeout(() => dispatch({ type: "readyTimeout" }), e.ms);
          break;
        case "armConnect":
          clearTimeout(connectTimer.current);
          connectTimer.current = setTimeout(() => dispatch({ type: "connectTimeout" }), e.ms);
          break;
        case "clearConnect":
          clearTimeout(connectTimer.current);
          break;
        default:
          break;
      }
    }
  }, []);

  // THE DEADLINES, cancelled by the effect's cleanup alone: a cleanup that React replays
  // (Strict Mode) leaves the token where it is, and the effect's next run arms what is left
  // of each.
  useEffect(() => {
    dispatch({ type: "rearm" });
    return () => {
      clearTimeout(readyTimer.current);
      clearTimeout(connectTimer.current);
    };
  }, [dispatch]);

  const onMessage = useCallback((e) => {
    // A MESSAGE IS THE VIEWER'S ONLY FROM THE VIEWER'S OWN ADDRESS, or its origin where that is all it says.
    const ev = messageEvent(e.nativeEvent, viewer.current);
    if (!ev) {
      return;
    }
    dispatch({ type: "message", event: ev, canInject: webview.current !== null });
  }, [dispatch]);

  const loadStarted = useCallback(() => dispatch({ type: "loadStart" }), [dispatch]);
  const lost = useCallback(() => dispatch({ type: "lost" }), [dispatch]);

  if (!url || over) {
    return null;
  }

  return (
    <WebView
      ref={webview}
      source={{ uri: url.href }}
      // EVERY ADDRESS IS ASKED OF isViewer: one outside this list the library opens in another app instead.
      originWhitelist={["*"]}
      onShouldStartLoadWithRequest={(req) => isViewer(req.url, viewer.current)}
      onMessage={onMessage}
      onLoadStart={loadStarted}
      onError={lost}
      onHttpError={lost}
      onContentProcessDidTerminate={lost}
      onRenderProcessGone={lost}
      javaScriptEnabled
      domStorageEnabled={false}
      incognito
      cacheEnabled={false}
      sharedCookiesEnabled={false}
      thirdPartyCookiesEnabled={false}
      setSupportMultipleWindows={false}
      allowsLinkPreview={false}
      keyboardDisplayRequiresUserAction={false}
      style={style}
    />
  );
}
