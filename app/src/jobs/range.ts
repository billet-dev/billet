// The time a jobs list is read over (#519): the last hour, six hours, day, week or month ending
// now, which the counts beside it take too and which a live list moves on to now; or a range of
// the person's own, from one time to another, read once and counted by nothing.

// presets are the windows a list may be read over, by the counts' own names for them.
export const presets = [
  { value: "1h", title: "1h", ms: 3_600_000 },
  { value: "6h", title: "6h", ms: 6 * 3_600_000 },
  { value: "24h", title: "24h", ms: 24 * 3_600_000 },
  { value: "7d", title: "7d", ms: 7 * 86_400_000 },
  { value: "30d", title: "30d", ms: 30 * 86_400_000 },
] as const;

// RangeKey is a preset's name, or custom for a range of the person's own.
export type RangeKey = (typeof presets)[number]["value"] | "custom";

// Span is a window as the API's since and until take it, RFC 3339 in UTC to the second.
export interface Span {
  since: string;
  until: string;
}

const iso = (d: Date) => new Date(Math.floor(d.getTime() / 1000) * 1000).toISOString().replace(".000Z", "Z");

// presetSpan is a preset's window ending at now, fixed once so every page of one list is read
// over the same window.
export function presetSpan(key: RangeKey, now: Date): Span | null {
  const p = presets.find((x) => x.value === key);
  if (!p) {
    return null;
  }

  return { since: iso(new Date(now.getTime() - p.ms)), until: iso(now) };
}

// localTime reads a time as a person types it, in their browser's own time zone: a day
// (2026-12-10, its start) or a day and a time (2026-12-10 09:30, or with a T); null for
// anything else, never a guess.
export function localTime(s: string): Date | null {
  const m = /^(\d{4})-(\d{2})-(\d{2})(?:[ T](\d{2}):(\d{2}))?$/.exec(s.trim());
  if (!m) {
    return null;
  }
  const [y, mo, d, h, mi] = [m[1], m[2], m[3], m[4] ?? "0", m[5] ?? "0"].map(Number) as [number, number, number, number, number];
  const t = new Date(y, mo - 1, d, h, mi);
  // A DAY OR A TIME THAT DOES NOT EXIST (the 31st of a short month, 25:00) is refused, not rolled on.
  if (t.getFullYear() !== y || t.getMonth() !== mo - 1 || t.getDate() !== d || t.getHours() !== h || t.getMinutes() !== mi) {
    return null;
  }

  return t;
}

// Clock is an instant as a zone's wall clock reads it: its day of the month, hour and minute.
export type Clock = (d: Date) => [number, number, number];

const browserClock: Clock = (d) => [d.getDate(), d.getHours(), d.getMinutes()];

// twice says a wall-clock time happens twice, as the clocks go back: within the three hours after
// the earlier (a rollback is half an hour, an hour, or, in a few zones, two), the same day and time
// read again, which a typed time cannot choose between.
export function twice(t: Date, clock: Clock = browserClock): boolean {
  const at = clock(t);

  return [30, 60, 90, 120, 150, 180].some((minutes) => clock(new Date(t.getTime() + minutes * 60_000)).every((v, i) => v === at[i]));
}

// customSpan is a range of the person's own, or why it is not one; clock is the zone's wall clock,
// the browser's own but where a test names one.
export function customSpan(from: string, to: string, clock: Clock = browserClock): Span | string {
  const a = localTime(from);
  const b = localTime(to);
  if (!a || !b) {
    return "A range is a day (2026-12-10) or a day and a time (2026-12-10 09:30), in your own time zone, at each end.";
  }
  if (twice(a, clock) || twice(b, clock)) {
    return "That time happens twice in your time zone as the clocks go back; choose one outside that hour.";
  }
  if (b.getTime() <= a.getTime()) {
    return "A range's end must be after its start.";
  }

  return { since: iso(a), until: iso(b) };
}
