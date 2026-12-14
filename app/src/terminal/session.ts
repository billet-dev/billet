// A terminal over the edge (ADR-040, #533): a WebSocket at the edge's own origin speaking
// billet.attach.v1, one frame a message. Everything that arrives is the guest's, shown in the
// terminal and nowhere else; the session decides nothing but how it ended, in billet's words,
// by the close code the edge chose.
import { dataFrames, exitStatus, kindData, kindExit, readFrame, resizeFrame } from "./frames";

export const attachProtocol = "billet.attach.v1";

// The close codes the edge ends a terminal with (internal/websocket).
export const closeNormal = 1000;
export const closeGoingAway = 1001;
export const closeUnsupported = 1003;
export const closeAuthorisationEnded = 4401;
export const closeMoved = 4409;
export const closeRelayLost = 4502;

export type Ending = { code: number; words: string };

export interface TerminalSink {
  // opened is told once the stream is open, before any of the guest's bytes.
  opened(): void;
  data(bytes: Uint8Array): void;
  ended(ending: Ending): void;
}

// SocketLike is what of a browser's WebSocket the session uses.
export interface SocketLike {
  binaryType: string;
  readonly readyState: number;
  onopen: ((ev: unknown) => void) | null;
  onmessage: ((ev: { data: unknown }) => void) | null;
  onclose: ((ev: { code: number; reason: string }) => void) | null;
  onerror: ((ev: unknown) => void) | null;
  send(data: Uint8Array): void;
  close(code?: number, reason?: string): void;
}

const socketOpen = 1;

// The two shapes of path a terminal is opened at, each by its id's characters, so nothing the API
// answers can name another host: a job's attach (#533) and a workspace's (ADR-040). Each is worded
// for what it reaches.
const jobAttachPath = /^\/api\/v1\/jobs\/[0-9a-f]{32}\/attach$/;
const workspaceAttachPath = /^\/api\/v1\/workspaces\/[0-9a-f]{32}\/attach$/;

// Subject is what a terminal reaches, which its endings are worded for.
export type Subject = "job" | "workspace";

// subjectOf is what a terminal at url or path reaches: a workspace's attach path, or a job's VM.
export function subjectOf(urlOrPath: string): Subject {
  const path = urlOrPath.replace(/^wss?:\/\/[^/]*/, "");

  return workspaceAttachPath.test(path) ? "workspace" : "job";
}

// attachURL is the WebSocket's URL for path at the page's own origin, wss on an https page, or
// undefined for a path of any other shape.
export function attachURL(page: { protocol: string; host: string }, path: string): string | undefined {
  if (!jobAttachPath.test(path) && !workspaceAttachPath.test(path)) {
    return undefined;
  }

  return `${page.protocol === "https:" ? "wss" : "ws"}://${page.host}${path}`;
}

// endingWords is how a terminal ended, in billet's words, by the edge's code: a shell's exit
// with its status where the guest sent one, and a connection that never opened as one that
// could not be opened; worded for what the terminal reached.
export function endingWords(code: number, status: number | undefined, opened: boolean, subject: Subject = "job"): string {
  const reached = subject === "workspace" ? "the workspace" : "the job's VM";

  switch (code) {
    case closeNormal:
      if (status === undefined) {
        return "The terminal closed.";
      }

      return status === 0 ? "The shell exited." : `The shell exited with status ${status}.`;
    case closeGoingAway:
      return "The control plane is stopping; open the terminal again in a moment.";
    case closeAuthorisationEnded:
      return subject === "workspace"
        ? "Your authorisation ended, or could not be asked again: you signed out, the workspace is no longer shared with you, GitHub no longer lets you or its owner write to its repository, or it could not be asked just now. Open the terminal again."
        : "Your authorisation ended, or could not be asked again: you signed out, GitHub no longer lets you write to the repository, or it could not be asked just now. Open the terminal again.";
    case closeMoved:
      return subject === "workspace"
        ? "The workspace stopped, or moved to another host; open the terminal again once it runs."
        : "The job's VM is no longer running.";
    case closeRelayLost:
      return `The relay to ${reached} was lost; open the terminal again.`;
    case closeUnsupported:
      return "The terminal was sent something it does not read, and closed.";
    default:
      return opened
        ? "The connection to the control plane was lost; open the terminal again."
        : "The terminal could not be opened; ask again.";
  }
}

export class TerminalSession {
  private readonly socket: SocketLike;
  private status: number | undefined;
  private wasOpen = false;
  private done = false;

  constructor(
    url: string,
    private readonly sink: TerminalSink,
    make: (url: string, protocol: string) => SocketLike = (u, p) => new WebSocket(u, p) as unknown as SocketLike,
    private readonly subject: Subject = subjectOf(url),
  ) {
    this.socket = make(url, attachProtocol);
    this.socket.binaryType = "arraybuffer";
    this.socket.onopen = () => {
      if (this.done) {
        return;
      }
      this.wasOpen = true;
      this.sink.opened();
    };
    this.socket.onmessage = (ev) => this.message(ev.data);
    this.socket.onerror = () => {};
    this.socket.onclose = (ev) => this.end(ev.code);
  }

  // message reads one of the edge's messages: a guest's data is shown, its exit kept for the
  // close that follows; anything that is not one frame ends the terminal.
  private message(data: unknown) {
    if (this.done) {
      return;
    }
    const f = data instanceof ArrayBuffer ? readFrame(new Uint8Array(data)) : undefined;
    if (!f) {
      // ENDED FIRST, and closed with the one code below 3000 a browser lets a page send.
      this.end(closeUnsupported);
      this.socket.close(closeNormal);

      return;
    }
    if (f.kind === kindData) {
      this.sink.data(f.payload);
    } else if (f.kind === kindExit) {
      this.status = exitStatus(f.payload);
    }
  }

  private end(code: number) {
    if (this.done) {
      return;
    }
    this.done = true;
    this.sink.ended({ code, words: endingWords(code, this.status, this.wasOpen, this.subject) });
  }

  // send is the person's input, as data frames, while the terminal is open.
  send(input: Uint8Array) {
    if (this.done || this.socket.readyState !== socketOpen) {
      return;
    }
    for (const f of dataFrames(input)) {
      this.socket.send(f);
    }
  }

  // resize tells the guest the window's size, while the terminal is open.
  resize(rows: number, cols: number) {
    const f = resizeFrame(rows, cols);
    if (this.done || !f || this.socket.readyState !== socketOpen) {
      return;
    }
    this.socket.send(f);
  }

  // close ends the terminal from the person's side, who is told nothing more of it: the page
  // that asked has moved on, and a close event arriving later must not reach the next terminal.
  close() {
    if (!this.done) {
      this.done = true;
      this.socket.close(closeNormal);
    }
  }
}
