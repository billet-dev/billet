// The jobs loaded in a list, each a dot at when billet was assigned it and as high as the figure
// chosen (#519): its run or its wait as the API counts them, the CPU time its host measured, or
// its peak memory there. A job the figure is not recorded or not measured for is no dot, and how
// many are left out is said, never drawn at zero. Each dot is its job's link.
import { Link } from "expo-router";
import { useState } from "react";
import { StyleSheet, Text, View } from "react-native";

import { bytesWords, durationWords, grouped, type Job, when } from "../jobs/words";
import { Body, Chips, colors, Hint } from "../ui/kit";
import { jobStatus, toneOf } from "../ui/status";
import { radius, space, type } from "../ui/theme";

// Metric is a figure a job is drawn by.
export type Metric = "run" | "wait" | "cpu" | "memory";

const metrics = [
  { value: "run", title: "Run" },
  { value: "wait", title: "Wait" },
  { value: "cpu", title: "CPU time" },
  { value: "memory", title: "Peak memory" },
] as const;

// figureOf is a job's figure, or null where it is not recorded or its host did not measure it.
export function figureOf(job: Job, metric: Metric): number | null {
  switch (metric) {
    case "run":
      return job.run_ms;
    case "wait":
      // A WAIT A LITTLE BELOW ZERO, where GitHub's clock and billet's meet, is drawn as none.
      return job.wait_ms === null ? null : Math.max(0, job.wait_ms);
    case "cpu":
      return job.usage && !(job.usage.unmeasured ?? []).includes("cpu") ? (job.usage.cpu_user_us + job.usage.cpu_system_us) / 1000 : null;
    case "memory":
      return job.usage && !(job.usage.unmeasured ?? []).includes("memory") ? job.usage.memory_peak_bytes : null;
  }
}

// figureWords is a figure in the words its metric is said in.
export function figureWords(v: number, metric: Metric): string {
  return metric === "memory" ? bytesWords(v) : durationWords(v);
}

// Dot is one job as the chart draws it: shares of the chart, 0 to 1, across and up, and its place
// among the dots drawn at its spot, each moved aside by it so every one can be pressed.
export interface Dot {
  job: Job;
  x: number;
  y: number;
  value: number;
  stacked: number;
}

// dotsOf lays the jobs with a figure across a window from since to until, the API's own: from since,
// up to but not at until, as high as their share of the highest. A job with no figure is missing,
// and one assigned outside the window (or at a time that does not read) outside, each counted.
export function dotsOf(jobs: Job[], metric: Metric, since: string, until: string): { dots: Dot[]; top: number; missing: number; outside: number } {
  const from = Date.parse(since);
  const to = Date.parse(until);
  const placed: { job: Job; x: number; value: number }[] = [];
  let missing = 0;
  let outside = 0;
  for (const job of jobs) {
    const value = figureOf(job, metric);
    if (value === null) {
      missing++;
      continue;
    }
    const at = Date.parse(job.queued_at);
    if (Number.isNaN(at) || !(to > from) || at < from || at >= to) {
      outside++;
      continue;
    }
    placed.push({ job, x: (at - from) / (to - from), value });
  }
  const top = Math.max(0, ...placed.map((p) => p.value));
  const spots = new Map<string, number>();
  const dots = placed.map((p) => {
    const y = top > 0 ? p.value / top : 0;
    const spot = `${Math.round(p.x * 200)}:${Math.round(y * 40)}`;
    const stacked = spots.get(spot) ?? 0;
    spots.set(spot, stacked + 1);

    return { ...p, y, stacked };
  });

  return { dots, top, missing, outside };
}

// dotWords is what a dot is heard as: its job, state, when it was assigned and its figure.
export function dotWords(d: Dot, metric: Metric): string {
  const state = d.job.result !== "" ? d.job.result : d.job.state;

  return `${d.job.job_name || "(no name recorded)"}, ${state}, assigned ${when(d.job.queued_at)}: ${figureWords(d.value, metric)}`;
}

const h = 140;

// dotLeft is where a dot is drawn across a plot width pixels wide, moved aside by its place among
// those at its spot and held inside the plot, so each whole dot can be pressed; a plot not yet
// measured draws it at its share.
export function dotLeft(d: Dot, width: number): string | number {
  if (width <= 0) {
    return `${d.x * 100}%`;
  }

  return Math.min(Math.max(d.x * width + d.stacked * 9, 4), width - 4);
}

export function JobsChart({ jobs, since, until }: { jobs: Job[]; since: string; until: string }) {
  const [metric, setMetric] = useState<Metric>("run");
  const [width, setWidth] = useState(0);
  const { dots, top, missing, outside } = dotsOf(jobs, metric, since, until);
  const name = metrics.find((m) => m.value === metric)!.title.toLowerCase();

  return (
    <View style={styles.box}>
      <View style={styles.bar}>
        <Chips label="Drawn by" options={metrics} chosen={metric} onChoose={(v) => setMetric(v as Metric)} />
        <Hint about="the chart">
          {`Each job loaded below is a dot at when billet was assigned it, as high as its ${name}, in its state's colour, and is its job's link. A job whose ${name} is not recorded or was not measured is no dot. More loads further jobs into it.`}
        </Hint>
      </View>
      {dots.length === 0 ? (
        <Body muted>{missing === jobs.length ? `No job loaded has its ${name} recorded.` : "No job loaded falls in the window drawn."}</Body>
      ) : (
        <View style={styles.plot} accessibilityLabel={`The jobs loaded by their ${name}`} testID="chart" onLayout={(e) => setWidth(e.nativeEvent.layout.width)}>
          <Text style={styles.top}>{figureWords(top, metric)}</Text>
          {dots.map((d) => (
            <Link key={d.job.lease} href={`/jobs/${d.job.lease}`} asChild>
              <View
                role="link"
                aria-label={dotWords(d, metric)}
                data-part="dot"
                style={StyleSheet.flatten([
                  styles.dot,
                  { left: dotLeft(d, width), bottom: `${d.y * 100}%`, backgroundColor: toneOf(jobStatus(d.job.state, d.job.result)) },
                ])}
              />
            </Link>
          ))}
        </View>
      )}
      {missing > 0 ? <Text style={styles.note}>{`${grouped(missing)} of the ${grouped(jobs.length)} loaded have no ${name} recorded here, and are not drawn.`}</Text> : null}
      {outside > 0 ? <Text style={styles.note}>{`${grouped(outside)} of the ${grouped(jobs.length)} loaded were assigned outside the window drawn, and are not drawn.`}</Text> : null}
    </View>
  );
}

const styles = StyleSheet.create({
  box: { gap: space.xs },
  bar: { flexDirection: "row", alignItems: "center", gap: space.s, zIndex: 1 },
  plot: { position: "relative", height: h, borderWidth: 1, borderColor: colors.line, borderRadius: radius, backgroundColor: colors.raise, marginHorizontal: 4 },
  top: { position: "absolute", top: 2, left: 4, fontSize: type.small, color: colors.muted },
  dot: { position: "absolute", width: 8, height: 8, marginLeft: -4, marginBottom: -4, borderRadius: 4 },
  note: { fontSize: type.small, color: colors.muted },
});
