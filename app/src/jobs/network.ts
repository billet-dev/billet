// What a job's host saw of its network, by destination (#519): the totals its connection tracker
// kept for each address, the names each address answered for as the guest's resolver saw them
// (names the guest chose or was answered, so said as its), and when each destination's
// connections opened, in buckets, which is when they opened and never when their bytes moved.
import type { JobRecord } from "./words";

type Destination = NonNullable<NonNullable<NonNullable<JobRecord["usage"]>["destinations"]>["destinations"]>[number];

// Direction is which way a row's bytes are counted: received by the job, or sent.
export type Direction = "received" | "sent";

// Opening is one bucket of a destination's connections: its start in Unix seconds and the bytes
// of the connections that opened in it, each way.
export interface Opening {
  start: number;
  received: number;
  sent: number;
}

// DestinationRow is one destination as the tab shows it. unanswered, timed and slow are null where
// its host did not count them, which is never a destination that answered everything; timed is how
// many of its answered connections had their first reply timed, slow how many of those waited past
// a second, and slowestMs the longest of them, null with none timed.
export interface DestinationRow {
  addr: string;
  names: string[];
  received: number;
  sent: number;
  connections: number;
  unanswered: number | null;
  timed: number | null;
  slow: number | null;
  slowestMs: number | null;
  openings: Opening[];
}

// Network is the tab's answer: no usage report, the detail retired past the deployment's
// retention, a host that did not total the job's traffic by destination, or the rows.
export type Network =
  | { state: "none" }
  | { state: "retired"; at: string }
  | { state: "unmeasured" }
  | { state: "measured"; rows: DestinationRow[]; other: DestinationRow | null; incomplete: boolean; bucketSeconds: number };

// otherOrdinal is the number the ledger gives the traffic beyond the named destinations.
const otherOrdinal = 256;

export function networkOf(rec: JobRecord): Network {
  const d = rec.usage?.destinations;
  if (!d) {
    if (rec.detail_retired_at !== "") {
      return { state: "retired", at: rec.detail_retired_at };
    }

    return rec.usage ? { state: "unmeasured" } : { state: "none" };
  }
  const names = new Map<string, string[]>();
  for (const n of rec.egress?.names ?? []) {
    names.set(n.addr, n.names ?? []);
  }
  const openings = new Map<number, Opening[]>();
  for (const o of d.openings ?? []) {
    const list = openings.get(o.ordinal) ?? [];
    list.push({ start: o.start, received: o.received_bytes, sent: o.sent_bytes });
    openings.set(o.ordinal, list);
  }
  const rowOf = (x: Destination, ordinal: number): DestinationRow => ({
    addr: x.addr ?? "",
    names: names.get(x.addr ?? "") ?? [],
    received: x.received_bytes,
    sent: x.sent_bytes,
    connections: x.connections,
    unanswered: d.unanswered_counted ? (x.unanswered ?? 0) : null,
    timed: d.replies_timed ? (x.timed_replies ?? 0) : null,
    slow: d.replies_timed ? (x.slow_replies ?? 0) : null,
    slowestMs: d.replies_timed && (x.timed_replies ?? 0) > 0 ? (x.slowest_reply_ms ?? 0) : null,
    openings: (openings.get(ordinal) ?? []).sort((a, b) => a.start - b.start),
  });
  const other = d.other.connections > 0 || d.other.received_bytes > 0 || d.other.sent_bytes > 0 ? rowOf(d.other, otherOrdinal) : null;

  return {
    state: "measured",
    rows: (d.destinations ?? []).map((x, i) => rowOf(x, i)),
    other,
    incomplete: d.incomplete,
    bucketSeconds: d.opening_seconds ?? 0,
  };
}

// floorBytes is a byte count in the largest unit it reaches, rounded down to a tenth, for a total
// that is a lower bound: rounded up, it would claim more than was recorded.
export function floorBytes(n: number): string {
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }

  return `${i === 0 ? v : (Math.floor(v * 10) / 10).toFixed(1)} ${units[i]}`;
}

// replyWords is a reply's wait to the millisecond under ten seconds, and in seconds past it.
export function replyWords(ms: number): string {
  return ms < 10_000 ? `${Math.round(ms)} ms` : `${(ms / 1000).toFixed(1)} s`;
}

// shownRows is the rows a search and a direction leave: those whose address or a name contains
// the search, ignoring case, most bytes that way first, an address breaking a tie.
export function shownRows(rows: DestinationRow[], search: string, direction: Direction): DestinationRow[] {
  const q = search.trim().toLowerCase();
  const hit = (r: DestinationRow) => q === "" || r.addr.toLowerCase().includes(q) || r.names.some((n) => n.toLowerCase().includes(q));

  return rows.filter(hit).sort((a, b) => b[direction] - a[direction] || a.addr.localeCompare(b.addr));
}

// Bar is one bucket drawn across an axis: shares of the axis, 0 to 1, and its share of the
// tallest bucket of the row.
export interface Bar {
  from: number;
  to: number;
  height: number;
}

// barsOf lays a row's buckets one way across an axis from fromMs to toMs (Unix milliseconds),
// each its bucket's width, clipped to the axis, a bucket outside it left out, and each as tall
// as its share of the tallest drawn.
export function barsOf(openings: Opening[], direction: Direction, bucketSeconds: number, fromMs: number, toMs: number): Bar[] {
  const span = toMs - fromMs;
  if (!(span > 0) || bucketSeconds <= 0) {
    return [];
  }
  const drawn = openings.filter((o) => {
    const start = o.start * 1000;

    return o[direction] > 0 && start + bucketSeconds * 1000 > fromMs && start < toMs;
  });
  const top = Math.max(0, ...drawn.map((o) => o[direction]));

  return drawn.map((o) => {
    const start = o.start * 1000;

    return {
      from: (Math.max(start, fromMs) - fromMs) / span,
      to: (Math.min(start + bucketSeconds * 1000, toMs) - fromMs) / span,
      height: o[direction] / top,
    };
  });
}
