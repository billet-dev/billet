import {
  dataFrames,
  exitStatus,
  frame,
  kindData,
  kindExit,
  kindResize,
  maxPayload,
  readFrame,
  resizeFrame,
} from "../src/terminal/frames";
import { fitWhenShown } from "../src/terminal/fit";
import {
  attachProtocol,
  attachURL,
  closeAuthorisationEnded,
  closeMoved,
  closeNormal,
  closeRelayLost,
  closeUnsupported,
  endingWords,
  subjectOf,
  TerminalSession,
  type Ending,
  type SocketLike,
} from "../src/terminal/session";
import { bindTerminal, couldNotOpen, type TermLike } from "../src/terminal/bind";

describe("a terminal's frames", () => {
  it("are a kind, a big-endian length and the payload, as internal/relay writes them", () => {
    expect(Array.from(frame(kindData, new Uint8Array([104, 105])))).toEqual([1, 0, 0, 0, 2, 104, 105]);
    expect(Array.from(resizeFrame(40, 300)!)).toEqual([2, 0, 0, 0, 4, 0, 40, 1, 44]);
  });

  it("cut a person's input to the most one frame carries, in order", () => {
    const input = new Uint8Array(maxPayload * 2 + 3).map((_, i) => i % 251);
    const frames = dataFrames(input);
    expect(frames.map((f) => f.length - 5)).toEqual([maxPayload, maxPayload, 3]);
    const back = new Uint8Array(frames.flatMap((f) => Array.from(readFrame(f)!.payload)));
    expect(back).toEqual(input);
    expect(dataFrames(new Uint8Array(0))).toEqual([]);
  });

  it("refuse a window's size the guest cannot take", () => {
    for (const [rows, cols] of [
      [0, 80],
      [24, 0],
      [70000, 80],
      [24.5, 80],
    ]) {
      expect(resizeFrame(rows!, cols!)).toBeUndefined();
    }
    expect(resizeFrame(0xffff, 1)).toBeDefined();
  });

  it("read exactly one frame a message, and nothing else", () => {
    const one = frame(kindExit, new Uint8Array([0xff, 0xff, 0xff, 0xfe]));
    expect(readFrame(one)?.kind).toBe(kindExit);
    expect(exitStatus(readFrame(one)!.payload)).toBe(-2);
    expect(readFrame(one.subarray(0, 4))).toBeUndefined();
    expect(readFrame(new Uint8Array([...one, 0]))).toBeUndefined();
    expect(readFrame(one.subarray(0, one.length - 1))).toBeUndefined();
    const huge = new Uint8Array(5 + maxPayload + 1);
    new DataView(huge.buffer).setUint32(1, maxPayload + 1);
    expect(readFrame(huge)).toBeUndefined();
    expect(exitStatus(new Uint8Array([0, 0, 1]))).toBeUndefined();
  });
});

// A socket the test drives as the edge would, recording what the page sent.
class FakeSocket implements SocketLike {
  binaryType = "blob";
  readyState = 0;
  onopen: ((ev: unknown) => void) | null = null;
  onmessage: ((ev: { data: unknown }) => void) | null = null;
  onclose: ((ev: { code: number; reason: string }) => void) | null = null;
  onerror: ((ev: unknown) => void) | null = null;
  sent: Uint8Array[] = [];
  closedWith: number[] = [];

  constructor(
    readonly url: string,
    readonly protocol: string,
  ) {}

  send(data: Uint8Array) {
    this.sent.push(data);
  }
  close(code?: number) {
    this.closedWith.push(code ?? 0);
  }
  open() {
    this.readyState = 1;
    this.onopen?.({});
  }
  deliver(bytes: Uint8Array | string) {
    this.onmessage?.({ data: typeof bytes === "string" ? bytes : bytes.slice().buffer });
  }
  end(code: number) {
    this.readyState = 3;
    this.onclose?.({ code, reason: "" });
  }
}

function aSession() {
  const shown: number[] = [];
  const endings: Ending[] = [];
  let opened = 0;
  let socket: FakeSocket | undefined;
  const session = new TerminalSession(
    "wss://billet.example.com/api/v1/jobs/0123456789abcdef0123456789abcdef/attach",
    { opened: () => opened++, data: (b) => shown.push(...b), ended: (e) => endings.push(e) },
    (url, protocol) => (socket = new FakeSocket(url, protocol)),
  );

  return { session, socket: socket!, shown, endings, opened: () => opened };
}

describe("a terminal's session", () => {
  it("opens at the page's own origin, wss on https, with billet's subprotocol, reading binary", () => {
    expect(attachURL({ protocol: "https:", host: "billet.example.com" }, "/api/v1/jobs/0123456789abcdef0123456789abcdef/attach")).toBe(
      "wss://billet.example.com/api/v1/jobs/0123456789abcdef0123456789abcdef/attach",
    );
    expect(attachURL({ protocol: "http:", host: "127.0.0.1:7718" }, "/api/v1/jobs/0123456789abcdef0123456789abcdef/attach")).toBe(
      "ws://127.0.0.1:7718/api/v1/jobs/0123456789abcdef0123456789abcdef/attach",
    );
    const { socket } = aSession();
    expect(socket.protocol).toBe(attachProtocol);
    expect(socket.binaryType).toBe("arraybuffer");
  });

  it("shows the guest's data, and says its shell's exit with the status it sent", () => {
    const { socket, shown, endings, opened } = aSession();
    socket.open();
    expect(opened()).toBe(1);
    socket.deliver(frame(kindData, new Uint8Array([104, 105])));
    socket.deliver(frame(kindExit, new Uint8Array([0, 0, 0, 3])));
    socket.end(closeNormal);
    expect(shown).toEqual([104, 105]);
    expect(endings).toEqual([{ code: closeNormal, words: "The shell exited with status 3." }]);
  });

  it("sends the person's input and window only while it is open, as frames", () => {
    const { session, socket } = aSession();
    session.send(new Uint8Array([1]));
    session.resize(24, 80);
    expect(socket.sent).toEqual([]);
    socket.open();
    session.send(new Uint8Array([108, 115]));
    session.resize(24, 80);
    session.resize(0, 80);
    expect(socket.sent.map((f) => readFrame(f)?.kind)).toEqual([kindData, kindResize]);
    socket.end(closeMoved);
    session.send(new Uint8Array([1]));
    expect(socket.sent.length).toBe(2);
  });

  it("ends on a message that is not one frame, and says so once", () => {
    const { socket, shown, endings } = aSession();
    socket.open();
    socket.deliver("text the edge never sends");
    socket.deliver(frame(kindData, new Uint8Array([1])));
    // A BROWSER REPORTS THE PAGE'S OWN CLOSE as the code the page sent.
    socket.end(closeNormal);
    expect(socket.closedWith).toEqual([closeNormal]);
    expect(shown).toEqual([]);
    expect(endings.map((e) => e.code)).toEqual([closeUnsupported]);
    expect(endings[0]?.words).toContain("sent something it does not read");
  });

  it("says each of the edge's endings in billet's words, and a connection that never opened as one", () => {
    for (const [code, opened, words] of [
      [closeAuthorisationEnded, true, "Your authorisation ended"],
      [closeMoved, true, "The job's VM is no longer running."],
      [1006, true, "The connection to the control plane was lost"],
      [1006, false, "The terminal could not be opened"],
      [closeNormal, true, "The terminal closed."],
    ] as const) {
      const { socket, endings } = aSession();
      if (opened) {
        socket.open();
      }
      socket.end(code);
      expect(endings[0]?.words).toContain(words);
    }
  });

  it("closes normally when the person closes it, and tells them nothing more of it", () => {
    const { session, socket, endings, opened } = aSession();
    session.close();
    socket.open();
    expect(opened()).toBe(0);
    socket.deliver(frame(kindData, new Uint8Array([1])));
    socket.end(closeNormal);
    session.close();
    expect(socket.closedWith).toEqual([closeNormal]);
    expect(endings).toEqual([]);
  });
});

describe("a terminal's path", () => {
  it("is opened only at an attach route's own shape, so nothing the API answers names another host", () => {
    for (const path of [
      "@evil.example/api/v1/jobs/0123456789abcdef0123456789abcdef/attach",
      "//evil.example/api/v1/jobs/0123456789abcdef0123456789abcdef/attach",
      "/api/v1/jobs/0123456789abcdef0123456789abcdef/attach/../../x",
      "/api/v1/jobs/a@b/attach",
      "/api/v1/jobs//attach",
      "/api/v1/browser/sessions/s/cdp",
      "",
    ]) {
      expect(attachURL({ protocol: "https:", host: "billet.example.com" }, path)).toBeUndefined();
    }
    for (const path of [
      `/api/v1/jobs/${"0".repeat(32)}/attach\n`,
      `/api/v1/jobs/${"0".repeat(33)}/attach`,
      `/api/v1/jobs/${"A".repeat(32)}/attach`,
      "/api/v1/workspaces/w-1/attach",
    ]) {
      expect(attachURL({ protocol: "https:", host: "h" }, path)).toBeUndefined();
    }
  });
});

// A terminal the test drives as xterm would, recording what was drawn and what it allowed.
class FakeTerm implements TermLike {
  rows = 24;
  cols = 80;
  options: { disableStdin?: boolean } = {};
  written: number[] = [];
  listeners = {
    data: [] as ((t: string) => void)[],
    binary: [] as ((t: string) => void)[],
    resize: [] as ((s: { rows: number; cols: number }) => void)[],
  };
  disposed = 0;

  write(data: Uint8Array) {
    this.written.push(...data);
  }
  private on<T>(list: T[], f: T) {
    list.push(f);

    return { dispose: () => this.disposed++ };
  }
  onData(f: (t: string) => void) {
    return this.on(this.listeners.data, f);
  }
  onBinary(f: (t: string) => void) {
    return this.on(this.listeners.binary, f);
  }
  onResize(f: (s: { rows: number; cols: number }) => void) {
    return this.on(this.listeners.resize, f);
  }
}

// aBinding binds a terminal at an attach URL, or, with opens false, at none (a refused path).
function aBinding(opens = true) {
  const url = opens ? "wss://h/api/v1/jobs/0123456789abcdef0123456789abcdef/attach" : undefined;
  const term = new FakeTerm();
  const endings: Ending[] = [];
  let socket: FakeSocket | undefined;
  const unbind = bindTerminal(
    term,
    url,
    (e) => endings.push(e),
    (u, p) => (socket = new FakeSocket(u, p)),
  );

  return { term, endings, socket: () => socket, unbind };
}

describe("a terminal's binding", () => {
  it("holds input off until the session opens, then sends its size and what is typed", () => {
    const { term, socket } = aBinding();
    expect(term.options.disableStdin).toBe(true);
    socket()!.open();
    expect(term.options.disableStdin).toBe(false);
    term.listeners.data[0]!("ls\r");
    term.listeners.binary[0]!("\x1b[M\xff\x80");
    term.listeners.resize[0]!({ rows: 40, cols: 120 });
    const sent = socket()!.sent.map((f) => readFrame(f)!);
    expect(sent.map((f) => f.kind)).toEqual([kindResize, kindData, kindData, kindResize]);
    expect(Array.from(sent[0]!.payload)).toEqual([0, 24, 0, 80]);
    expect(new TextDecoder().decode(sent[1]!.payload)).toBe("ls\r");
    expect(Array.from(sent[2]!.payload)).toEqual([0x1b, 0x5b, 0x4d, 0xff, 0x80]);
    expect(Array.from(sent[3]!.payload)).toEqual([0, 40, 0, 120]);
  });

  it("draws the guest's data, and holds input off again once the terminal ends", () => {
    const { term, endings, socket } = aBinding();
    socket()!.open();
    socket()!.deliver(frame(kindData, new Uint8Array([104, 105])));
    socket()!.end(closeMoved);
    expect(term.written).toEqual([104, 105]);
    expect(term.options.disableStdin).toBe(true);
    expect(endings.map((e) => e.code)).toEqual([closeMoved]);
  });

  it("closes its session, lets every listener go and says nothing more when it is unbound", () => {
    const { term, endings, socket, unbind } = aBinding();
    socket()!.open();
    unbind();
    socket()!.end(closeNormal);
    expect(socket()!.closedWith).toEqual([closeNormal]);
    expect(term.disposed).toBe(3);
    expect(endings).toEqual([]);
  });

  it("opens nothing at a path the page would not open, and says so", () => {
    const { term, endings, socket } = aBinding(false);
    expect(socket()).toBeUndefined();
    expect(term.options.disableStdin).toBe(true);
    expect(endings).toEqual([{ code: 0, words: couldNotOpen }]);
  });
});

describe("a terminal's fit", () => {
  it("fits only while its element has a size, never to the least window while hidden", () => {
    let fits = 0;
    const fit = { fit: () => fits++ };
    expect(fitWhenShown({ clientWidth: 0, clientHeight: 0 }, fit)).toBe(false);
    expect(fitWhenShown({ clientWidth: 984, clientHeight: 0 }, fit)).toBe(false);
    expect(fitWhenShown({ clientWidth: 0, clientHeight: 459 }, fit)).toBe(false);
    expect(fits).toBe(0);
    expect(fitWhenShown({ clientWidth: 984, clientHeight: 459 }, fit)).toBe(true);
    expect(fits).toBe(1);
  });
});

describe("a workspace's terminal session (ADR-040)", () => {
  const ws = "/api/v1/workspaces/0123456789abcdef0123456789abcdef/attach";

  it("opens at a workspace's attach by its id's characters alone", () => {
    expect(attachURL({ protocol: "https:", host: "billet.example.com" }, ws)).toBe(`wss://billet.example.com${ws}`);
    for (const path of [
      `/api/v1/workspaces/${"0".repeat(31)}/attach`,
      `/api/v1/workspaces/${"A".repeat(32)}/attach`,
      `/api/v1/workspaces/${"0".repeat(32)}/attach/x`,
      `/api/v1/workspaces/${"0".repeat(32)}/terminal`,
    ]) {
      expect(attachURL({ protocol: "https:", host: "h" }, path)).toBeUndefined();
    }
  });

  it("is worded for the workspace, a job's for its VM", () => {
    expect(subjectOf(ws)).toBe("workspace");
    expect(subjectOf(`wss://billet.example.com${ws}`)).toBe("workspace");
    expect(subjectOf("/api/v1/jobs/0123456789abcdef0123456789abcdef/attach")).toBe("job");
    expect(endingWords(closeMoved, undefined, true, "workspace")).toBe(
      "The workspace stopped, or moved to another host; open the terminal again once it runs.",
    );
    expect(endingWords(closeRelayLost, undefined, true, "workspace")).toBe(
      "The relay to the workspace was lost; open the terminal again.",
    );
    expect(endingWords(closeMoved, undefined, true)).toBe("The job's VM is no longer running.");
    expect(endingWords(closeAuthorisationEnded, undefined, true, "workspace")).toContain(
      "the workspace is no longer shared with you",
    );
    expect(endingWords(closeAuthorisationEnded, undefined, true)).not.toContain("shared");

    // AND A SESSION AT A WORKSPACE'S URL ENDS IN ITS WORDS, never a job's.
    const endings: Ending[] = [];
    let socket: FakeSocket | undefined;
    new TerminalSession(
      `wss://billet.example.com${ws}`,
      { opened: () => {}, data: () => {}, ended: (e) => endings.push(e) },
      (url, protocol) => (socket = new FakeSocket(url, protocol)),
    );
    socket!.open();
    socket!.end(closeMoved);
    expect(endings).toEqual([
      { code: closeMoved, words: "The workspace stopped, or moved to another host; open the terminal again once it runs." },
    ]);
  });
});
