// A job's series as its host measured it, turned into what a chart draws. Every column the API
// answers is cumulative but memory, so a rate is the difference of two points over their interval;
// an interval the host did not see (its point names a gap) holds only that interval's total, so it
// is drawn as a break, never as a rate the job held throughout.
import type { components } from "../api/schema";

export type UsageSeries = components["schemas"]["api.JobUsageSeries"];
export type UsagePoint = components["schemas"]["api.UsagePoint"];

// Step is one interval of a chart: from and to in milliseconds from the first sample, its value,
// and whether the host saw it. An unseen interval carries no value to draw.
export interface Step {
  from: number;
  to: number;
  value: number;
  seen: boolean;
}

type Cumulative = "cpu_us" | "disk_read_bytes" | "disk_write_bytes" | "net_rx_bytes" | "net_tx_bytes" | "energy_uj";

// rateSteps is a cumulative column's rate over each interval, per second of the interval, scaled by
// per (a CPU's microseconds by a million, to cores). An interval the host did not see, one of no
// length, or one a counter fell across is unseen: none of those is a rate the job held.
export function rateSteps(points: UsagePoint[], key: Cumulative, per = 1): Step[] {
  const out: Step[] = [];
  for (let i = 1; i < points.length; i++) {
    const a = points[i - 1]!;
    const b = points[i]!;
    const ms = b.offset_ms - a.offset_ms;
    const delta = b[key] - a[key];
    const seen = b.gap === "" && ms > 0 && delta >= 0;
    out.push({ from: a.offset_ms, to: b.offset_ms, value: seen ? (delta / per) * (1000 / ms) : 0, seen });
  }

  return out;
}

// levelSteps is memory as each interval ends: a level, not a rate, which is the host's reading at
// the sample, never the highest between two.
export function levelSteps(points: UsagePoint[]): Step[] {
  const out: Step[] = [];
  for (let i = 1; i < points.length; i++) {
    const a = points[i - 1]!;
    const b = points[i]!;
    out.push({ from: a.offset_ms, to: b.offset_ms, value: b.memory_bytes, seen: b.gap === "" && b.offset_ms > a.offset_ms });
  }

  return out;
}

// stepPath is the SVG path of the seen steps of a chart w wide and h high, x across span
// milliseconds and y up to top; each run of seen steps is a closed area of its own, so an unseen one
// is a break between them.
export function stepPath(steps: Step[], span: number, top: number, w: number, h: number): string {
  if (span <= 0 || top <= 0) {
    return "";
  }
  const x = (ms: number) => Math.round((ms / span) * w * 100) / 100;
  const y = (v: number) => Math.round((h - Math.min(1, Math.max(0, v / top)) * h) * 100) / 100;
  const runs: Step[][] = [];
  let run: Step[] = [];
  for (const s of steps) {
    if (s.seen) {
      run.push(s);
    } else if (run.length > 0) {
      runs.push(run);
      run = [];
    }
  }
  if (run.length > 0) {
    runs.push(run);
  }

  return runs
    .map((r) => {
      let d = `M${x(r[0]!.from)},${h}`;
      for (const s of r) {
        d += `L${x(s.from)},${y(s.value)}L${x(s.to)},${y(s.value)}`;
      }

      return `${d}L${x(r[r.length - 1]!.to)},${h}Z`;
    })
    .join("");
}

// unseenSpans are the intervals the host did not see, merged where they touch, each from and to.
export function unseenSpans(steps: Step[]): { from: number; to: number }[] {
  const out: { from: number; to: number }[] = [];
  for (const s of steps) {
    if (s.seen) {
      continue;
    }
    const last = out[out.length - 1];
    if (last && last.to === s.from) {
      last.to = s.to;
    } else {
      out.push({ from: s.from, to: s.to });
    }
  }

  return out;
}

// unseenAcross are the stretches any of a chart's lines did not see: each line's steps are over
// the same intervals, so an interval is seen only where every line saw it.
export function unseenAcross(lines: Step[][]): { from: number; to: number }[] {
  const first = lines[0] ?? [];

  return unseenSpans(first.map((s, i) => ({ ...s, seen: lines.every((l) => l[i]?.seen ?? false) })));
}

// spanWords is a stretch of milliseconds in words, below a second in milliseconds and to a tenth of
// a second below a minute, which durationWords would floor to whole seconds.
export function spanWords(ms: number, durationWords: (ms: number) => string): string {
  if (ms < 1000) {
    return `${Math.round(ms)} ms`;
  }
  if (ms < 60_000 && ms % 1000 !== 0) {
    return `${(ms / 1000).toFixed(1)}s`;
  }

  return durationWords(ms);
}

// peakOf is the highest seen value, and averageOf the seen values' mean weighted by their
// intervals' lengths; null where nothing was seen, never a zero.
// peakStepOf is the seen step a rate is highest over, null where none was seen: its length says
// whether its rate is one sample's or a stretch's mean.
export function peakStepOf(steps: Step[]): Step | null {
  let top: Step | null = null;
  for (const s of steps) {
    if (s.seen && (top === null || s.value > top.value)) {
      top = s;
    }
  }

  return top;
}

export function peakOf(steps: Step[]): number | null {
  const seen = steps.filter((s) => s.seen);

  return seen.length === 0 ? null : Math.max(...seen.map((s) => s.value));
}

export function averageOf(steps: Step[]): number | null {
  let ms = 0;
  let sum = 0;
  for (const s of steps) {
    if (s.seen) {
      ms += s.to - s.from;
      sum += s.value * (s.to - s.from);
    }
  }

  return ms > 0 ? sum / ms : null;
}

// rateWords is bytes a second as people read them.
export function rateWords(bytesPerSecond: number): string {
  const units = ["B/s", "KiB/s", "MiB/s", "GiB/s"];
  let v = bytesPerSecond;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }

  return `${i === 0 ? Math.round(v) : v.toFixed(1)} ${units[i]}`;
}

// measured says the host read a group: the API names the ones it could not, whose columns are zero
// for that reason, never measured as zero.
export function measured(series: UsageSeries, group: string): boolean {
  return !(series.unmeasured ?? []).includes(group);
}
