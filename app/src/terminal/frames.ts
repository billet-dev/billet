// A terminal's frames, as internal/relay writes them: a kind byte, the payload's length in four
// bytes big-endian, then the payload. The edge carries exactly one a WebSocket message, both
// ways, and reads nothing else from a client than data or a window's size.

export const kindData = 1;
export const kindResize = 2;
export const kindExit = 3;

// maxPayload is the most one frame carries (relay.MaxFrame); a client's input is cut to it.
export const maxPayload = 64 * 1024;

export type Frame = { kind: number; payload: Uint8Array };

// frame is one frame of kind around payload.
export function frame(kind: number, payload: Uint8Array): Uint8Array {
  const out = new Uint8Array(5 + payload.length);
  out[0] = kind;
  new DataView(out.buffer).setUint32(1, payload.length);
  out.set(payload, 5);

  return out;
}

// dataFrames is input as data frames, each within maxPayload, in order.
export function dataFrames(input: Uint8Array): Uint8Array[] {
  const out: Uint8Array[] = [];
  for (let at = 0; at < input.length; at += maxPayload) {
    out.push(frame(kindData, input.subarray(at, at + maxPayload)));
  }

  return out;
}

// resizeFrame is a window's size, rows then columns, each two bytes big-endian; undefined for a
// size the guest cannot take.
export function resizeFrame(rows: number, cols: number): Uint8Array | undefined {
  const fits = (n: number) => Number.isInteger(n) && n >= 1 && n <= 0xffff;
  if (!fits(rows) || !fits(cols)) {
    return undefined;
  }
  const payload = new Uint8Array(4);
  const view = new DataView(payload.buffer);
  view.setUint16(0, rows);
  view.setUint16(2, cols);

  return frame(kindResize, payload);
}

// readFrame is the one frame msg holds, or undefined when it holds anything else: less than a
// frame, more than one, or a payload past maxPayload.
export function readFrame(msg: Uint8Array): Frame | undefined {
  if (msg.length < 5) {
    return undefined;
  }
  const size = new DataView(msg.buffer, msg.byteOffset, msg.byteLength).getUint32(1);
  if (size > maxPayload || msg.length !== 5 + size) {
    return undefined;
  }

  return { kind: msg[0]!, payload: msg.subarray(5) };
}

// exitStatus is an exit frame's status, a signed four-byte integer, or undefined for a payload
// of another size.
export function exitStatus(payload: Uint8Array): number | undefined {
  if (payload.length !== 4) {
    return undefined;
  }

  return new DataView(payload.buffer, payload.byteOffset, 4).getInt32(0);
}
