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
import {
  attachProtocol,
  attachURL,
  closeAuthorisationEnded,
  closeMoved,
  closeNormal,
  closeUnsupported,
  TerminalSession,
  type Ending,
  type SocketLike,
} from "../src/terminal/session";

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
    "wss://billet.example.com/api/v1/jobs/l/attach",
    { opened: () => opened++, data: (b) => shown.push(...b), ended: (e) => endings.push(e) },
    (url, protocol) => (socket = new FakeSocket(url, protocol)),
  );

  return { session, socket: socket!, shown, endings, opened: () => opened };
}

describe("a terminal's session", () => {
  it("opens at the page's own origin, wss on https, with billet's subprotocol, reading binary", () => {
    expect(attachURL({ protocol: "https:", host: "billet.example.com" }, "/api/v1/jobs/l/attach")).toBe(
      "wss://billet.example.com/api/v1/jobs/l/attach",
    );
    expect(attachURL({ protocol: "http:", host: "127.0.0.1:7718" }, "/x")).toBe("ws://127.0.0.1:7718/x");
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
    socket.end(closeUnsupported);
    expect(socket.closedWith).toEqual([closeUnsupported]);
    expect(shown).toEqual([]);
    expect(endings.map((e) => e.code)).toEqual([closeUnsupported]);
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

  it("closes normally when the person closes it", () => {
    const { session, socket } = aSession();
    socket.open();
    session.close();
    expect(socket.closedWith).toEqual([closeNormal]);
  });
});
