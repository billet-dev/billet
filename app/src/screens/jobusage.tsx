// What one job's host measured it use over its run, sample by sample, as its usage report carried
// it: CPU against the vCPUs it was charged, memory against what it was charged, and the rates of its
// disks and its network. Read once the tab is first shown. A group the host did not measure is said
// as not measured, never drawn as none, and an interval the host did not see is a break in each
// chart, shaded, never a rate the job held across it.
import { StyleSheet, Text, View } from "react-native";

import type { Api } from "../api/client";
import {
  averageOf,
  levelSteps,
  measured,
  peakOf,
  rateSteps,
  rateWords,
  stepPath,
  unseenSpans,
  type Step,
  type UsageSeries,
} from "../jobs/series";
import { bytesWords, durationWords, when } from "../jobs/words";
import { Body, colors, Heading, Loading, Refused } from "../ui/kit";
import { useLoad } from "../ui/load";
import { radius, space, type } from "../ui/theme";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

// The charts' drawing box: their width across, and their height.
const w = 600;
const h = 72;

export function JobUsageView({ lease, api, ask, vcpu, memoryBytes }: { lease: string; api: Api; ask: Ask; vcpu: number; memoryBytes: number }) {
  const [series, reload] = useLoad(() => ask(api.GET("/api/v1/jobs/{lease}/usage", { params: { path: { lease } } })), [lease]);

  switch (series.state) {
    case "loading":
      return <Loading />;
    case "refused":
      return <Refused refusal={series.refusal} retry={reload} />;
    case "ok":
      return <SeriesView series={series.value} vcpu={vcpu} memoryBytes={memoryBytes} />;
  }
}

export function SeriesView({ series, vcpu, memoryBytes }: { series: UsageSeries; vcpu: number; memoryBytes: number }) {
  const points = series.points ?? [];
  if (points.length < 2) {
    return <Body muted>{series.unavailable || "Its host recorded too few samples to draw."}</Body>;
  }
  const span = points[points.length - 1]!.offset_ms;
  const cpu = rateSteps(points, "cpu_us", 1_000_000);
  const memory = levelSteps(points);
  const unseen = unseenSpans(cpu);

  return (
    <View style={styles.charts}>
      <Body muted>
        {`Measured by its host every ${durationWords(series.interval_ms)} from ${when(series.started_at)}, over ${durationWords(span)}: ${series.samples} samples`}
        {points.length < series.samples ? `, drawn as ${points.length} points with every total kept.` : "."}
        {unseen.length > 0 ? " Shaded stretches are ones the host did not see; each holds only its own total." : ""}
      </Body>

      <Chart
        title="CPU"
        unit={(v) => `${v.toFixed(2)} cores`}
        lines={[{ steps: cpu, tone: colors.accent, name: "used" }]}
        limit={vcpu > 0 ? { value: vcpu, name: `${vcpu} vCPU charged` } : null}
        span={span}
        shown={measured(series, "cpu")}
      />
      <Chart
        title="Memory"
        unit={bytesWords}
        lines={[{ steps: memory, tone: colors.accent, name: "in use at each sample" }]}
        limit={memoryBytes > 0 ? { value: memoryBytes, name: `${bytesWords(memoryBytes)} charged` } : null}
        span={span}
        shown={measured(series, "memory")}
        note="The level at each sample, never the highest between two: its peak is the overview's."
      />
      <Chart
        title="Disk"
        unit={rateWords}
        lines={[
          { steps: rateSteps(points, "disk_write_bytes"), tone: colors.warn, name: "written" },
          { steps: rateSteps(points, "disk_read_bytes"), tone: colors.accent, name: "read" },
        ]}
        limit={null}
        span={span}
        shown={measured(series, "io")}
        note="Written is what the job asked of its devices, each byte counted once at the top of its stack, and what was still in the host's page cache: not what reached the drive."
      />
      <Chart
        title="Network"
        unit={rateWords}
        lines={[
          { steps: rateSteps(points, "net_rx_bytes"), tone: colors.accent, name: "received" },
          { steps: rateSteps(points, "net_tx_bytes"), tone: colors.warn, name: "sent" },
        ]}
        limit={null}
        span={span}
        shown={measured(series, "net")}
        note="As the guest's interface counted it."
      />
    </View>
  );
}

interface Line {
  steps: Step[];
  tone: string;
  name: string;
}

function Chart({
  title,
  unit,
  lines,
  limit,
  span,
  shown,
  note,
}: {
  title: string;
  unit: (v: number) => string;
  lines: Line[];
  limit: { value: number; name: string } | null;
  span: number;
  shown: boolean;
  note?: string;
}) {
  if (!shown) {
    return (
      <View style={styles.chart}>
        <Heading>{title}</Heading>
        <Body muted>Not measured by its host.</Body>
      </View>
    );
  }
  const peaks = lines.map((l) => peakOf(l.steps));
  const top = Math.max(limit?.value ?? 0, ...peaks.map((p) => p ?? 0)) * 1.05;
  const unseen = unseenSpans(lines[0]!.steps);
  const x = (ms: number) => (span > 0 ? (ms / span) * w : 0);
  const limitY = limit && top > 0 ? h - (limit.value / top) * h : null;

  return (
    <View style={styles.chart}>
      <Heading>{title}</Heading>
      <View style={styles.plot}>
        <svg width="100%" height={h} viewBox={`0 0 ${w} ${h}`} preserveAspectRatio="none" aria-hidden>
          {unseen.map((u, i) => (
            <rect key={i} data-part="unseen" x={x(u.from)} y={0} width={Math.max(1, x(u.to) - x(u.from))} height={h} style={{ fill: colors.quietSoft }} />
          ))}
          {lines.map((l) => (
            <path key={l.name} data-part={l.name} d={stepPath(l.steps, span, top, w, h)} style={{ fill: l.tone, fillOpacity: 0.35, stroke: l.tone, strokeWidth: 1 }} />
          ))}
          {limitY !== null ? (
            <line data-part="limit" x1={0} x2={w} y1={limitY} y2={limitY} style={{ stroke: colors.muted, strokeWidth: 1, strokeDasharray: "4 3" }} />
          ) : null}
        </svg>
      </View>
      <View style={styles.legend}>
        {lines.map((l, i) => {
          const peak = peaks[i];
          const average = averageOf(l.steps);

          return (
            <Text key={l.name} style={styles.figure}>
              <Text style={{ color: l.tone }}>■ </Text>
              {`${l.name}: ${peak === null || peak === undefined ? "not seen" : `peak ${unit(peak)}, average ${unit(average ?? 0)}`}`}
            </Text>
          );
        })}
        {limit ? <Text style={styles.figure}>{`- - ${limit.name}`}</Text> : null}
      </View>
      {note ? <Text style={styles.note}>{note}</Text> : null}
    </View>
  );
}

const styles = StyleSheet.create({
  charts: { gap: space.l },
  chart: { gap: space.xs },
  plot: { borderWidth: 1, borderColor: colors.line, borderRadius: radius, overflow: "hidden", backgroundColor: colors.raise },
  legend: { flexDirection: "row", flexWrap: "wrap", gap: space.m },
  figure: { fontSize: type.small, color: colors.text2 },
  note: { fontSize: type.small, color: colors.muted },
});
