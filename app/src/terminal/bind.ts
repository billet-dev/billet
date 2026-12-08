// The binding between a terminal on the page and its session: what the person types and the
// window's size go to the guest, what the guest sends is drawn, and nothing is typed into a
// terminal that is not open. Platform-neutral, so its every wire is tested without a browser;
// the browser's view (src/ui/terminal.web.tsx) only builds xterm and hands it here.
import { TerminalSession, type Ending, type SocketLike } from "./session";

export interface Disposable {
  dispose(): void;
}

// TermLike is what of xterm's Terminal the binding uses.
export interface TermLike {
  readonly rows: number;
  readonly cols: number;
  options: { disableStdin?: boolean };
  write(data: Uint8Array): void;
  onData(listener: (text: string) => void): Disposable;
  onBinary(listener: (text: string) => void): Disposable;
  onResize(listener: (size: { rows: number; cols: number }) => void): Disposable;
}

export const couldNotOpen = "The terminal could not be opened; ask again.";

// bindTerminal opens a session at url and binds term to it, answering what unbinds it, which
// closes the session first. Input is held off until the session opens and again once it ends,
// so nothing typed is sent nowhere unseen. A url of undefined (a path the page would not open)
// opens nothing and says so.
export function bindTerminal(
  term: TermLike,
  url: string | undefined,
  onEnded: (ending: Ending) => void,
  make?: (url: string, protocol: string) => SocketLike,
): () => void {
  term.options.disableStdin = true;

  if (url === undefined) {
    onEnded({ code: 0, words: couldNotOpen });

    return () => {};
  }

  const session: TerminalSession = new TerminalSession(
    url,
    {
      opened: () => {
        term.options.disableStdin = false;
        session.resize(term.rows, term.cols);
      },
      data: (bytes) => term.write(bytes),
      ended: (ending) => {
        term.options.disableStdin = true;
        onEnded(ending);
      },
    },
    make,
  );

  const encoder = new TextEncoder();
  const typed = term.onData((text) => session.send(encoder.encode(text)));
  // BINARY INPUT IS ONE BYTE A CHARACTER, as xterm hands it (a mouse report's bytes past 127).
  const binary = term.onBinary((text) => session.send(Uint8Array.from(text, (c) => c.charCodeAt(0) & 0xff)));
  const resized = term.onResize(({ rows, cols }) => session.resize(rows, cols));

  return () => {
    session.close();
    typed.dispose();
    binary.dispose();
    resized.dispose();
  };
}
