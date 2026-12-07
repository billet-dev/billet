// A terminal in the browser (#533): xterm.js drawing what a TerminalSession receives, and
// sending what the person types. What the guest writes is shown here and nowhere else: no link
// in it is followed, nothing it asks of the clipboard is done, and its window title is never the
// page's.
//
// THE WEBGL RENDERER IS LOADED BEFORE THE TERMINAL OPENS: xterm's DOM renderer writes its
// colours and its rows' sizes in a style element of its own, which the app's policy refuses,
// and the WebGL renderer leaves one style, its scrollbar's slider, whose one hash the policy
// names (internal/edge/webapp.go, measured with xterm 6.0.0 and its WebGL addon 0.19.0). That
// style is the slider's colours, which follow the theme, so they are named here as measured and
// never derived. Where WebGL is unavailable the DOM renderer still draws, in the host's colours
// and font below, so the text stays readable without the styles the policy refused (measured:
// light monospace on dark, with only the renderer's own four style elements refused).
import { FitAddon } from "@xterm/addon-fit";
import { WebglAddon } from "@xterm/addon-webgl";
import { Terminal as XTerm } from "@xterm/xterm";
import "@xterm/xterm/css/xterm.css";
import { useEffect, useRef } from "react";

import { attachURL, TerminalSession, type Ending } from "../terminal/session";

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
    try {
      const webgl = new WebglAddon();
      webgl.onContextLoss(() => webgl.dispose());
      term.loadAddon(webgl);
    } catch {
      // The DOM renderer draws instead.
    }
    term.open(element);
    fit.fit();

    const session = new TerminalSession(attachURL(window.location, path), {
      opened: () => session.resize(term.rows, term.cols),
      data: (bytes) => term.write(bytes),
      ended: (ending) => {
        term.options.disableStdin = true;
        ended.current(ending);
      },
    });

    const encoder = new TextEncoder();
    const typed = term.onData((text) => session.send(encoder.encode(text)));
    const binary = term.onBinary((text) => session.send(Uint8Array.from(text, (c) => c.charCodeAt(0) & 0xff)));
    const resized = term.onResize(({ rows, cols }) => session.resize(rows, cols));
    const watcher = new ResizeObserver(() => fit.fit());
    watcher.observe(element);
    term.focus();

    return () => {
      watcher.disconnect();
      typed.dispose();
      binary.dispose();
      resized.dispose();
      session.close();
      term.dispose();
    };
  }, [path]);

  return (
    <div
      ref={host}
      role="application"
      aria-label="A terminal in the job's VM"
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
