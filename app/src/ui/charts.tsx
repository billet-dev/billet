// billet's charts (#519), drawn as SVG in the visual system's colours. Every colour is set through
// the style property, which the app's policy does not govern; none is a style attribute.
import { useState } from "react";
import { StyleSheet, Text, View } from "react-native";

import { durationWords } from "../jobs/words";
import { colors, type } from "./theme";

// A Range is one measure's percentiles, in milliseconds; a figure not recorded is null.
export interface Range {
  p50: number | null | undefined;
  p90: number | null | undefined;
  p99: number | null | undefined;
}

// rangeTop is the largest figure among ranges, the end of the scale they share; 0 where none is.
export function rangeTop(ranges: Range[]): number {
  return ranges.reduce((top, r) => Math.max(top, r.p99 ?? 0, r.p90 ?? 0, r.p50 ?? 0), 0);
}

// share is a figure's place on a scale ending at top, from 0 to 100.
export function share(ms: number | null | undefined, top: number): number {
  if (ms === null || ms === undefined || top <= 0) {
    return 0;
  }

  return Math.max(0, Math.min(100, (ms / top) * 100));
}

// RangeBar draws a measure's percentiles on a scale shared with its neighbours: solid to p50,
// lighter to p90, lightest to p99, each end marked. Its label says the figures in words.
export function RangeBar({ range, top, tone = colors.accent, label }: { range: Range; top: number; tone?: string; label: string }) {
  const a = share(range.p50, top);
  const b = Math.max(a, share(range.p90, top));
  const c = Math.max(b, share(range.p99, top));

  return (
    <View style={styles.bar}>
      <svg width="100%" height={10} viewBox="0 0 100 10" preserveAspectRatio="none" role="img" aria-label={label}>
        <rect x={0} y={3} width={100} height={4} rx={2} style={{ fill: colors.line }} />
        <rect x={b} y={2} width={c - b} height={6} style={{ fill: tone, opacity: 0.28 }} />
        <rect x={a} y={2} width={b - a} height={6} style={{ fill: tone, opacity: 0.55 }} />
        <rect x={0} y={2} width={a} height={6} style={{ fill: tone }} />
      </svg>
    </View>
  );
}

// figure is a duration the API gave as a length to draw: a positive number, and nothing for a
// null or one at or below zero.
export function figure(ms: number | null | undefined): number {
  return ms !== null && ms !== undefined && ms > 0 ? ms : 0;
}

// drawable says a job's bar can be drawn: its wait is recorded, since its run starts where its wait
// ends. A wait a little below zero is recorded (GitHub's clock and billet's meet there) and drawn
// as none.
export function drawable(wait: number | null | undefined): boolean {
  return wait !== null && wait !== undefined;
}

// spanTop is the longest wait and run together among the jobs whose bar is drawn, the end of the
// scale their bars share.
export function spanTop(spans: { wait: number | null | undefined; run: number | null | undefined }[]): number {
  return spans.reduce((top, s) => (drawable(s.wait) ? Math.max(top, figure(s.wait) + figure(s.run)) : top), 0);
}

// WaitRunBar draws one job's wait and then its run, each as the API counted it, on a scale shared
// with its neighbours: the wait thin in the waiting colour, the run thick in the job's own. A run
// starts where its wait ends, so a wait not recorded draws no bar at all: a run drawn from the start
// would read as a wait of none.
export function WaitRunBar({
  wait,
  run,
  top,
  tone,
}: {
  wait: number | null | undefined;
  run: number | null | undefined;
  top: number;
  tone: string;
}) {
  const waited = drawable(wait);
  const w = waited ? share(figure(wait), top) : 0;
  const r = waited ? Math.min(100 - w, share(figure(run), top)) : 0;
  const says = waitRunWords(wait, run);
  const [pointed, setPointed] = useState(false);

  return (
    <View style={styles.bar} accessibilityLabel={says}>
      {/* The whole bar's hover says it: a wait a few pixels wide is too small to point at. */}
      <svg
        width="100%"
        height={8}
        viewBox="0 0 100 8"
        preserveAspectRatio="none"
        aria-hidden
        onMouseEnter={() => setPointed(true)}
        onMouseLeave={() => setPointed(false)}
      >
        <rect x={0} y={3} width={100} height={2} rx={1} style={{ fill: colors.line }} />
        {w > 0 ? <rect data-part="wait" x={0} y={2} width={w} height={4} style={{ fill: colors.warn }} /> : null}
        {r > 0 ? <rect data-part="run" x={w} y={0.5} width={r} height={7} style={{ fill: tone }} /> : null}
        <rect x={0} y={0} width={100} height={8} style={{ fill: "transparent" }} />
      </svg>
      {pointed ? (
        <View role="tooltip" pointerEvents="none" style={styles.barTip}>
          <Text style={styles.barTipText}>{says}</Text>
        </View>
      ) : null}
    </View>
  );
}

// waitRunWords is what a job's bar draws, in words: its wait for a machine and its run.
export function waitRunWords(wait: number | null | undefined, run: number | null | undefined): string {
  const waited = drawable(wait) ? `Waited ${durationWords(figure(wait))} for a machine` : "Its wait was not recorded";
  const ran = drawable(run) ? `ran ${durationWords(figure(run))}` : "its run was not recorded";

  return `${waited}, then ${ran}`;
}

// RangeKey names the bar's three shades once, beside the charts it reads.
export function RangeKey({ tone = colors.accent }: { tone?: string }) {
  const swatch = (opacity: number, word: string) => (
    <View style={styles.keyItem}>
      <svg width={14} height={8} viewBox="0 0 14 8" aria-hidden>
        <rect x={0} y={1} width={14} height={6} rx={1} style={{ fill: tone, opacity }} />
      </svg>
      <Text style={styles.keyWord}>{word}</Text>
    </View>
  );

  return (
    <View style={styles.key}>
      {swatch(1, "to p50")}
      {swatch(0.55, "p50 to p90")}
      {swatch(0.28, "p90 to p99")}
    </View>
  );
}

const styles = StyleSheet.create({
  bar: { width: "100%", paddingVertical: 2 },
  barTip: {
    position: "absolute",
    bottom: 14,
    left: 0,
    zIndex: 20,
    width: 260,
    paddingHorizontal: 8,
    paddingVertical: 4,
    borderWidth: 1,
    borderColor: colors.lineStrong,
    borderRadius: 4,
    backgroundColor: colors.raise,
  },
  barTipText: { fontSize: type.small, color: colors.text },
  key: { flexDirection: "row", flexWrap: "wrap", gap: 12 },
  keyItem: { flexDirection: "row", alignItems: "center", gap: 6 },
  keyWord: { fontSize: type.small, color: colors.muted },
});
