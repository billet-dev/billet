// A terminal in the browser (#533): xterm.js, bound to its session by bindTerminal
// (src/terminal/bind.ts), which this file only builds and hands over. What the guest writes is
// shown here and nowhere else: no link in it is followed, nothing it asks of the clipboard is
// done, and its window title is never the page's.
//
// THE WEBGL RENDERER IS LOADED BEFORE THE TERMINAL OPENS: xterm's DOM renderer writes its
// colours and its rows' sizes in a style element of its own, which the app's policy refuses,
// and the WebGL renderer leaves one style, its scrollbar's slider, whose one hash the policy
// names (internal/edge/webapp.go, measured with xterm 6.0.0 and its WebGL addon 0.19.0). That
// style is the slider's colours, which follow the theme, so they are named here as measured and
// never derived. Where WebGL is unavailable the DOM renderer still draws, in the host's colours
// and font below, so the text stays readable without the styles the policy refused. Measured
// 2026-12-07 under the policy in Chromium 159, Firefox 159 and WebKit 27.2 (Playwright 1.65.2):
// WebGL drew with nothing refused in Chromium and WebKit; headless Firefox had no WebGL and drew
// with the DOM renderer, as each did when asked to, its own style elements refused and its text
// light monospace on dark; and the terminal's same-origin WebSocket opened in all three.
import { FitAddon } from "@xterm/addon-fit";
import { WebglAddon } from "@xterm/addon-webgl";
import { Terminal as XTerm } from "@xterm/xterm";
import "@xterm/xterm/css/xterm.css";
import { useEffect, useRef } from "react";

import { bindTerminal } from "../terminal/bind";
import { fitWhenShown } from "../terminal/fit";
import { attachURL, subjectOf, type Ending } from "../terminal/session";

export const terminalOffered = true;

const foreground = "#e6e6e6";
const background = "#111111";
const font = "ui-monospace, SFMono-Regular, Menlo, Consolas, monospace";

// THE SLIDER'S COLOURS, whose style's hash the app's policy names: change one and the hash with it.
export const sliderColors = {
  scrollbarSliderBackground: "#ffffff33",
  scrollbarSliderHoverBackground: "#ffffff66",
  scrollbarSliderActiveBackground: "#ffffff80",
};

export function Terminal({ path, onEnded }: { path: string; onEnded: (ending: Ending) => void }) {
  const host = useRef<HTMLDivElement | null>(null);
  const ended = useRef(onEnded);
  ended.current = onEnded;

  useEffect(() => {
    const element = host.current;
    if (!element) {
      return;
    }

    const term = new XTerm({
      cursorBlink: true,
      scrollback: 5000,
      fontFamily: font,
      fontSize: 14,
      theme: { foreground, background, ...sliderColors },
      // A LINK THE GUEST WROTE IS NEVER FOLLOWED.
      linkHandler: { activate: () => {} },
    });
    const fit = new FitAddon();
    term.loadAddon(fit);
    // WHERE WEBGL IS UNAVAILABLE, OR ITS CONTEXT IS LOST, the DOM renderer draws instead: the
    // policy refuses its style elements, and the text stays readable in the host's colours and
    // font (measured in three browsers, above). Leave the policy as it is for it.
    try {
      const webgl = new WebglAddon();
      webgl.onContextLoss(() => webgl.dispose());
      term.loadAddon(webgl);
    } catch {
      // The DOM renderer draws.
    }
    term.open(element);
    fit.fit();

    const unbind = bindTerminal(term, attachURL(window.location, path), (ending) => ended.current(ending));
    // NEVER WHILE HIDDEN: a terminal kept mounted under another tab has no size.
    const watcher = new ResizeObserver(() => fitWhenShown(element, fit));
    watcher.observe(element);
    term.focus();

    return () => {
      watcher.disconnect();
      unbind();
      term.dispose();
    };
  }, [path]);

  return (
    <div
      ref={host}
      role="application"
      aria-label={subjectOf(path) === "workspace" ? "A terminal in the workspace" : "A terminal in the job's VM"}
      style={{
        width: "100%",
        height: 460,
        padding: 8,
        boxSizing: "border-box",
        color: foreground,
        backgroundColor: background,
        fontFamily: font,
        borderRadius: 6,
      }}
    />
  );
}
