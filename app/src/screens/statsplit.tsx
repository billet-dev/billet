// The jobs a person may see over a window, split by tier or by workflow: the busiest eight groups as the
// API splits them, each a small chart of its jobs by result and of its run at p50 and p90, and the rest
// of the jobs as one more (#519). Every chart shares one scale, so two groups read against each other.
// Every figure is the API's; a stretch none of a group's jobs recorded a run in draws no line.
import { StyleSheet, Text, View } from "react-native";

import type { components } from "../api/schema";
import { grouped, shortDuration } from "../jobs/words";
import { colors } from "../ui/kit";
import { radius, space, type } from "../ui/theme";
import { linePathIn } from "./overview";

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

const results: { key: "succeeded" | "failed" | "cancelled" | "other"; tone: string }[] = [
  { key: "succeeded", tone: colors.ok },
  { key: "failed", tone: colors.bad },
  { key: "cancelled", tone: colors.quiet },
  { key: "other", tone: colors.accent },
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
// and the longest run p90 of any.
export function scaleOf(series: Series[]): { jobs: number; run: number } {
  let jobs = 1;
  let run = 0;
  for (const s of series) {
    for (const b of s.buckets ?? []) {
      jobs = Math.max(jobs, b.jobs);
      run = Math.max(run, b.run_p90_ms ?? 0, b.run_p50_ms ?? 0);
    }
  }

  return { jobs, run: run * 1.1 };
}

export function SplitView({ trends }: { trends: Trends }) {
  const series = trends.series;
  if (trends.total.jobs === 0) {
    return <Text style={styles.empty}>No job you may see started in this window.</Text>;
  }
  const scale = scaleOf(series);

  return (
    <View style={styles.grid}>
      {series.map((s) => (
        <Card key={s.rest ? "rest" : `group:${s.group}`} s={s} split={trends.split} scale={scale} />
      ))}
    </View>
  );
}

function Card({ s, split, scale }: { s: Series; split: string; scale: { jobs: number; run: number } }) {
  const buckets: Bucket[] = s.buckets ?? [];
  const n = buckets.length;
  const step = n > 0 ? sw / n : sw;
  const name = seriesName(s, split);
  const p50 = buckets.map((b) => (b.run_p50_ms === null ? null : Math.max(0, b.run_p50_ms)));
  const p90 = buckets.map((b) => (b.run_p90_ms === null ? null : Math.max(0, b.run_p90_ms)));

  return (
    <View role="group" aria-label={`${name}: ${seriesWords(s)}`} style={styles.card}>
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

            return <rect key={`${i}-${r.key}`} data-part={`${r.key}-${i}`} x={i * step + step * 0.15} y={y} width={step * 0.7} height={bh} style={{ fill: r.tone }} />;
          });
        })}
      </svg>
      <svg width="100%" height={sh} viewBox={`0 0 ${sw} ${sh}`} preserveAspectRatio="none" aria-hidden>
        <path data-part="p90" d={linePathIn(p90, scale.run, sw, sh)} vectorEffect="non-scaling-stroke" style={{ fill: "none", stroke: colors.accent, strokeOpacity: 0.45, strokeWidth: 2 }} />
        <path data-part="p50" d={linePathIn(p50, scale.run, sw, sh)} vectorEffect="non-scaling-stroke" style={{ fill: "none", stroke: colors.accent, strokeWidth: 2 }} />
      </svg>
    </View>
  );
}

const styles = StyleSheet.create({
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
