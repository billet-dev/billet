// The jobs a person may see over a window, split by tier or by workflow: the busiest eight groups as the
// API splits them, each a small chart of its jobs by result and of its run at p50 and p90, and the rest
// of the jobs as one more (#519). Every chart shares one scale, so two groups read against each other.
// Every figure is the API's; a stretch none of a group's jobs recorded a run in draws no line.
import { StyleSheet, Text, View } from "react-native";

import type { components } from "../api/schema";
import { grouped, shortDuration } from "../jobs/words";
import { colors, Hint } from "../ui/kit";
import { radius, space, type } from "../ui/theme";
import { linePathIn, stretchWords } from "./overview";

export type Trends = components["schemas"]["api.JobTrends"];
export type Series = components["schemas"]["api.TrendSeries"];
type Bucket = components["schemas"]["api.TrendBucket"];

export type Split = "tier" | "workflow";

export const splitChoices: { value: Split; title: string }[] = [
  { value: "tier", title: "Tier" },
  { value: "workflow", title: "Workflow" },
];

// A small chart's drawing size; it is drawn to its card's width.
const sw = 240;
const sh = 48;

const results: { key: "succeeded" | "failed" | "cancelled" | "other"; tone: string; name: string }[] = [
  { key: "succeeded", tone: colors.ok, name: "succeeded" },
  { key: "failed", tone: colors.bad, name: "failed" },
  { key: "cancelled", tone: colors.quiet, name: "cancelled" },
  { key: "other", tone: colors.accent, name: "other or none yet" },
];

// seriesName is a series' name: its group, or what the rest of the jobs are.
export function seriesName(s: Series, split: string): string {
  if (s.rest) {
    return "Everything else";
  }
  if (s.group === "") {
    return split === "tier" ? "no tier recorded" : "no workflow recorded";
  }

  return s.group;
}

// seriesWords is a series' figures over the whole window.
export function seriesWords(s: Series): string {
  return [
    `${grouped(s.total.jobs)} ${s.total.jobs === 1 ? "job" : "jobs"}`,
    `${grouped(s.total.failed)} failed`,
    `run p50 ${shortDuration(s.total.run_p50_ms)}`,
    `p90 ${shortDuration(s.total.run_p90_ms)}`,
  ].join(" · ");
}

// scaleOf is the one scale every chart of a split is drawn to: the most jobs any group's stretch held,
// and the longest run p90 of any, with room above it; never zero, so a run measured as none is drawn.
export function scaleOf(series: Series[]): { jobs: number; run: number } {
  let jobs = 1;
  let run = 0;
  for (const s of series) {
    for (const b of s.buckets ?? []) {
      jobs = Math.max(jobs, b.jobs);
      run = Math.max(run, b.run_p90_ms ?? 0, b.run_p50_ms ?? 0);
    }
  }

  return { jobs, run: run > 0 ? run * 1.1 : 1 };
}

// stretchesWords is what a screen reader is told of a series over time: its busiest stretch, and the
// stretch whose run p90 was longest, each by when it began.
export function stretchesWords(s: Series, trends: Pick<Trends, "bucket_ms" | "window">): string {
  const buckets = s.buckets ?? [];
  let busiest = -1;
  let slowest = -1;
  buckets.forEach((b, i) => {
    if (b.jobs > 0 && (busiest < 0 || b.jobs > buckets[busiest]!.jobs)) {
      busiest = i;
    }
    if (b.run_p90_ms !== null && (slowest < 0 || b.run_p90_ms > (buckets[slowest]!.run_p90_ms ?? 0))) {
      slowest = i;
    }
  });
  const words: string[] = [];
  if (busiest >= 0) {
    const b = buckets[busiest]!;
    words.push(`busiest ${stretchWords(b.start, trends.bucket_ms, trends.window)}, ${grouped(b.jobs)} ${b.jobs === 1 ? "job" : "jobs"}, ${grouped(b.failed)} failed`);
  }
  if (slowest >= 0) {
    const b = buckets[slowest]!;
    words.push(`longest run p90 ${shortDuration(b.run_p90_ms)} ${stretchWords(b.start, trends.bucket_ms, trends.window)}`);
  }

  return words.join("; ");
}

export function SplitView({ trends }: { trends: Trends }) {
  const series = trends.series;
  if (trends.total.jobs === 0) {
    return (
      <Text style={styles.empty}>
        {trends.partial
          ? "No job matching what you asked for is in the part of this window read; the jobs you may see in it are more than one read takes, so their oldest were left out, and they may match."
          : "No job you may see started in this window."}
      </Text>
    );
  }
  const scale = scaleOf(series);

  return (
    <View style={styles.body}>
      <View style={styles.legend}>
        {results.map((r) => (
          <View key={r.key} style={styles.legendItem}>
            <View style={[styles.swatch, { backgroundColor: r.tone }]} />
            <Text style={styles.legendText}>{r.name}</Text>
          </View>
        ))}
        <View style={styles.legendItem}>
          <View style={[styles.swatch, { backgroundColor: colors.accent }]} />
          <Text style={styles.legendText}>run p50</Text>
        </View>
        <View style={styles.legendItem}>
          <View style={[styles.swatch, { backgroundColor: colors.accent, opacity: 0.45 }]} />
          <Text style={styles.legendText}>run p90</Text>
        </View>
        {trends.partial ? (
          <>
            <Text style={styles.partial}>partial</Text>
            <Hint about="a partial split">The jobs you may see in this window are more than one read takes, so their oldest are left out of every series and of which groups are the busiest.</Hint>
          </>
        ) : null}
      </View>
      <View style={styles.grid}>
        {series.map((s) => (
          <Card key={s.rest ? "rest" : `group:${s.group}`} s={s} trends={trends} scale={scale} />
        ))}
      </View>
    </View>
  );
}

function Card({ s, trends, scale }: { s: Series; trends: Trends; scale: { jobs: number; run: number } }) {
  const buckets: Bucket[] = s.buckets ?? [];
  const n = buckets.length;
  const step = n > 0 ? sw / n : sw;
  const name = seriesName(s, trends.split);
  const part = s.rest ? "rest" : s.group;
  const p50 = buckets.map((b) => (b.run_p50_ms === null ? null : Math.max(0, b.run_p50_ms)));
  const p90 = buckets.map((b) => (b.run_p90_ms === null ? null : Math.max(0, b.run_p90_ms)));
  const over = stretchesWords(s, trends);

  return (
    <View role="group" aria-label={`${name}: ${seriesWords(s)}${over ? `; ${over}` : ""}`} style={styles.card}>
      <Text numberOfLines={1} style={s.rest ? styles.restName : styles.name}>
        {name}
      </Text>
      <Text style={styles.words}>{seriesWords(s)}</Text>
      <svg width="100%" height={sh} viewBox={`0 0 ${sw} ${sh}`} preserveAspectRatio="none" aria-hidden>
        {buckets.map((b, i) => {
          let y = sh;

          return results.map((r) => {
            const v = b[r.key];
            if (v <= 0) {
              return null;
            }
            const bh = (v / scale.jobs) * (sh - 2);
            y -= bh;

            return <rect key={`${i}-${r.key}`} data-part={`${part}/${r.key}-${i}`} x={i * step + step * 0.15} y={y} width={step * 0.7} height={bh} style={{ fill: r.tone }} />;
          });
        })}
      </svg>
      <svg width="100%" height={sh} viewBox={`0 0 ${sw} ${sh}`} preserveAspectRatio="none" aria-hidden>
        <path data-part={`${part}/p90`} d={linePathIn(p90, scale.run, sw, sh)} vectorEffect="non-scaling-stroke" style={{ fill: "none", stroke: colors.accent, strokeOpacity: 0.45, strokeWidth: 2 }} />
        <path data-part={`${part}/p50`} d={linePathIn(p50, scale.run, sw, sh)} vectorEffect="non-scaling-stroke" style={{ fill: "none", stroke: colors.accent, strokeWidth: 2 }} />
      </svg>
    </View>
  );
}

const styles = StyleSheet.create({
  body: { gap: space.m },
  // ABOVE THE CARDS, so the partial hint's panel opens over them.
  legend: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: space.m, zIndex: 1 },
  legendItem: { flexDirection: "row", alignItems: "center", gap: 6 },
  legendText: { fontSize: type.small, color: colors.muted },
  swatch: { width: 10, height: 6, borderRadius: 1 },
  partial: { fontSize: type.small, fontWeight: "600", color: colors.warn },
  grid: { flexDirection: "row", flexWrap: "wrap", gap: space.m },
  card: {
    flexGrow: 1,
    flexBasis: 240,
    maxWidth: 420,
    gap: space.xs,
    padding: space.m,
    borderWidth: 1,
    borderColor: colors.line,
    borderRadius: radius,
    backgroundColor: colors.raise,
  },
  name: { fontSize: type.body, fontWeight: "600", color: colors.text },
  restName: { fontSize: type.body, fontWeight: "600", color: colors.muted },
  words: { fontSize: type.small, color: colors.muted },
  empty: { fontSize: type.body, color: colors.muted },
});
