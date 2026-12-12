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
  peakStepOf,
  rateSteps,
  rateWords,
  spanWords,
  stepPath,
  unseenAcross,
  type Step,
  type UsageSeries,
} from "../jobs/series";
import { stripOf, type Cut } from "../jobs/strip";
import { bytesWords, durationWords, grouped, joulesWords, when } from "../jobs/words";
import { Body, colors, Hint, Loading, Refused } from "../ui/kit";
import { useLoad } from "../ui/load";
import { usePoll } from "../ui/poll";
import { StepStrip } from "../ui/strip";
import { radius, space, type } from "../ui/theme";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

// The charts' drawing box: their width across, and their height.
const w = 600;
const h = 72;

// JobUsageView reads the job's series once its tab is first shown, and again when the record its
// page reads again says a usage report has arrived (reportedAt), since the final series reaches
// the control plane with that report, at the job's end. Until then it reads again every five
// seconds, and the answer is what the node running the job has measured so far (live), or why
// that could not be told (#1765). ended says the job has ended, so a series not there yet is said
// as one that comes when it ends only while it has not.
export function JobUsageView({
  lease,
  api,
  ask,
  vcpu,
  memoryBytes,
  reportedAt,
  ended,
  steps = [],
  cut,
}: {
  lease: string;
  api: Api;
  ask: Ask;
  vcpu: number;
  memoryBytes: number;
  reportedAt: string;
  ended: boolean;
  // steps are the job's steps as its VM reported them, drawn above the charts on its VM's clock, and
  // cut what its report says of its own end.
  steps?: { name: string; at_s: number }[];
  cut?: Cut;
}) {
  // READ AGAIN WHEN THE JOB ENDS, so a live answer is never left standing for one that has ended.
  const [series, reload, refresh] = useLoad(() => ask(api.GET("/api/v1/jobs/{lease}/usage", { params: { path: { lease } } })), [lease, reportedAt, ended]);
  usePoll(!ended && reportedAt === "" && series.state === "ok", refresh);

  switch (series.state) {
    case "loading":
      return <Loading />;
    case "refused":
      return <Refused refusal={series.refusal} retry={reload} />;
    case "ok":
      return (
        <SeriesView
          series={series.value}
          vcpu={vcpu}
          memoryBytes={memoryBytes}
          ended={ended || reportedAt !== ""}
          stale={series.value.live && series.stale ? series.stale.message : ""}
          steps={steps}
          cut={cut}
        />
      );
  }
}

// stale is why the latest read of a live series failed, which leaves the last one answered shown
// and said to be no longer current; empty while it is current.
export function SeriesView({
  series,
  vcpu,
  memoryBytes,
  ended = true,
  stale = "",
  steps = [],
  cut,
}: {
  series: UsageSeries;
  vcpu: number;
  memoryBytes: number;
  ended?: boolean;
  stale?: string;
  steps?: { name: string; at_s: number }[];
  cut?: Cut;
}) {
  const points = series.points ?? [];
  if (points.length < 2) {
    // A JOB THAT HAS NOT ENDED HAS NO REPORT YET, which is not one that never came.
    return (
      <Body muted>
        {!ended && series.unavailable === "no usage report was recorded"
          ? "What its host measures reaches the control plane when the job ends; this reads it again then."
          : series.unavailable || "Its host recorded too few samples to draw."}
      </Body>
    );
  }
  const span = points[points.length - 1]!.offset_ms;
  const cpu = rateSteps(points, "cpu_us", 1_000_000);
  const memory = levelSteps(points);
  const unseen = unseenAcross([cpu]);
  // THINNED, a step is a stretch of several samples, so its rate is that stretch's mean, never a
  // sample's.
  // THINNED where fewer points are drawn than were kept, or where most of the kept intervals are wider
  // than the host's sampling: the control plane keeps a series a point every 5 seconds (#519), while
  // a gap the host did not see widens one interval alone.
  // ONLY THE INTERVALS THE HOST SAW say its cadence: a missed tick widens one alone.
  const spacings = points.slice(1).flatMap((p, i) => (p.gap === "" ? [p.offset_ms - points[i]!.offset_ms] : []));
  const wide = spacings.filter((d) => d > 1.5 * series.interval_ms).length;
  const thinned = points.length < series.samples || wide * 2 > spacings.length;
  const typical = [...spacings].sort((x, y) => x - y)[Math.floor(spacings.length / 2)] ?? 0;
  const stretch = thinned ? spanWords(points.length < series.samples ? span / (points.length - 1) : typical, durationWords) : "";
  // THE STEPS ARE ITS VM'S, laid on its host's axis from the series' first sample.
  const first = Date.parse(series.started_at);

  return (
    <View style={styles.charts}>
      <View style={styles.summary}>
        <Text style={styles.summaryText}>
          {[...(series.live ? [stale ? "live, not updated" : "live, so far"] : []), `every ${spanWords(series.interval_ms, durationWords)}`, spanWords(span, durationWords), `${grouped(series.samples)} points`].join("  ·  ")}
        </Text>
        <Hint about="these charts">
          {`${series.live ? `Still running: what the node running it has measured so far, read again every five seconds; the final series comes with its usage report.${stale ? ` The last read failed (${stale}), so this is the last answer.` : ""} ` : ""}Measured by its host every ${spanWords(series.interval_ms, durationWords)} from ${when(series.started_at)}, over ${spanWords(span, durationWords)}: ${grouped(series.samples)} points kept${thinned ? `, drawn as ${grouped(points.length)}, each about ${stretch} with every total kept` : ""}.${unseen.length > 0 ? " Shaded stretches are ones the host did not see; each holds only its own total." : ""}`}
        </Hint>
      </View>
      {steps.length > 0 && !Number.isNaN(first) ? <StepStrip strip={stripOf(steps, first, first + span, cut)} label="Its steps, by its VM's clock, laid on its host's time with no correction between the two" /> : null}

      <Chart
        title="CPU"
        unit={(v) => `${v.toFixed(2)} cores`}
        lines={[{ steps: cpu, tone: colors.accent, name: "used" }]}
        limit={vcpu > 0 ? { value: vcpu, name: `${vcpu} vCPU charged` } : null}
        span={span}
        shown={measured(series, "cpu")}
        stretch={stretch}
        sampleMs={series.interval_ms}
        note="Its cgroup's CPU: its vCPUs and, for a microVM, the VMM's own threads, so it can sit above what was charged."
      />
      {/* A SERIES WITHOUT ITS ENERGY (a host whose series does not attribute it per sample) draws no
          chart, which is not energy unmeasured: the overview says the job's whole. */}
      {!measured(series, "energy") || points.some((q) => q.energy_uj > 0) ? (
        <Chart
          title="Energy"
          unit={(v) => `${v.toFixed(1)} W`}
          lines={[{ steps: rateSteps(points, "energy_uj", 1_000_000), tone: colors.ok, name: "power" }]}
          limit={null}
          span={span}
          shown={measured(series, "energy")}
          stretch={stretch}
          sampleMs={series.interval_ms}
          total={`${joulesWords(points[points.length - 1]!.energy_uj - points[0]!.energy_uj)} in all`}
          note="The job's active energy as its host attributed it, drawn as power: the job's share of what the host's energy source read over each interval, never the host's idle draw."
        />
      ) : null}
      <Chart
        title="Memory"
        unit={bytesWords}
        lines={[{ steps: memory, tone: colors.accent, name: "in use" }]}
        limit={memoryBytes > 0 ? { value: memoryBytes, name: `${bytesWords(memoryBytes)} charged` } : null}
        span={span}
        shown={measured(series, "memory")}
        level
        note="Its cgroup's memory at each sample kept, which for a microVM holds the VMM and the host's page cache for it too: never the highest between two, which the overview's peak is."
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
        stretch={stretch}
        sampleMs={series.interval_ms}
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
        stretch={stretch}
        sampleMs={series.interval_ms}
        note="From the guest's side, as the host counted its interface."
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
  stretch = "",
  sampleMs = 0,
  level = false,
  total = "",
}: {
  title: string;
  unit: (v: number) => string;
  lines: Line[];
  limit: { value: number; name: string } | null;
  span: number;
  shown: boolean;
  note?: string;
  // sampleMs is how often the host sampled: a rate's highest over a step longer than that is the
  // step's mean, said with the step's own length, never a sample's peak.
  sampleMs?: number;
  // stretch is how long each drawn step is when the series was thinned, so a rate's peak is the
  // highest mean over one; empty when every step is one interval.
  stretch?: string;
  // level says the line is a level sampled at each point, whose highest is a sample's, never a peak.
  level?: boolean;
  // total is what the line adds up to over the series, said beside its legend; empty for none.
  total?: string;
}) {
  if (!shown) {
    return (
      <View style={styles.chart}>
        <Text role="heading" aria-level={2} style={styles.title}>
          {title}
        </Text>
        <Body muted>Not measured by its host.</Body>
      </View>
    );
  }
  const peaks = lines.map((l) => peakOf(l.steps));
  const top = Math.max(limit?.value ?? 0, ...peaks.map((p) => p ?? 0)) * 1.05;
  const unseen = unseenAcross(lines.map((l) => l.steps));
  const seenAll = unseen.length === 0;
  const x = (ms: number) => (span > 0 ? (ms / span) * w : 0);
  const limitY = limit && top > 0 ? h - (limit.value / top) * h : null;

  return (
    <View style={styles.chart}>
      <View style={styles.titleLine}>
        <Text role="heading" aria-level={2} style={styles.title}>
          {title}
        </Text>
        {note ? <Hint about={`the ${title.toLowerCase()} chart`}>{note}</Hint> : null}
      </View>
      <View style={styles.plot}>
        <svg width="100%" height={h} viewBox={`0 0 ${w} ${h}`} preserveAspectRatio="none" aria-hidden>
          {unseen.map((u, i) => (
            <rect key={i} data-part="unseen" x={x(u.from)} y={0} width={Math.max(1, x(u.to) - x(u.from))} height={h} style={{ fill: colors.quietSoft }} />
          ))}
          {lines.map((l) => (
            <path
              key={l.name}
              data-part={l.name}
              d={stepPath(l.steps, span, top, w, h)}
              vectorEffect="non-scaling-stroke"
              style={{ fill: l.tone, fillOpacity: 0.35, stroke: l.tone, strokeWidth: 1 }}
            />
          ))}
          {limitY !== null ? (
            <line
              data-part="limit"
              x1={0}
              x2={w}
              y1={limitY}
              y2={limitY}
              vectorEffect="non-scaling-stroke"
              style={{ stroke: colors.muted, strokeWidth: 1, strokeDasharray: "4 3" }}
            />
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
              {`${l.name}: ${peak === null || peak === undefined ? "not seen" : `${level ? "highest sampled" : peakWords(peakStepOf(l.steps), sampleMs, stretch)} ${unit(peak)}, average ${unit(average ?? 0)}${seenAll ? "" : " over the time seen"}`}`}
            </Text>
          );
        })}
        {limit ? <Text style={styles.figure}>{`- - ${limit.name}`}</Text> : null}
        {total ? <Text style={styles.figure}>{total}</Text> : null}
      </View>

    </View>
  );
}

const styles = StyleSheet.create({
  summary: { flexDirection: "row", alignItems: "center", gap: space.s, zIndex: 2 },
  summaryText: { fontSize: type.small, color: colors.muted, fontFamily: type.mono },
  titleLine: { flexDirection: "row", alignItems: "center", gap: space.s, zIndex: 1 },
  title: { fontSize: type.body, fontWeight: "700", color: colors.text },
  charts: { gap: space.l },
  chart: { gap: space.xs },
  plot: { borderWidth: 1, borderColor: colors.line, borderRadius: radius, overflow: "hidden", backgroundColor: colors.raise },
  legend: { flexDirection: "row", flexWrap: "wrap", gap: space.m },
  figure: { fontSize: type.small, color: colors.text2 },
  note: { fontSize: type.small, color: colors.muted },
});

// peakWords says what a rate's highest is: a sample's peak where it is over one sampling interval, else
// the mean over the step it is over, said with that step's own length (#519); stretch is the drawn
// steps' length where the sampling is not known.
function peakWords(top: Step | null, sampleMs: number, stretch: string): string {
  if (top !== null && sampleMs > 0) {
    const ms = top.to - top.from;

    return ms > 1.25 * sampleMs ? `highest ${spanWords(ms, durationWords)} mean` : "peak";
  }

  return stretch ? `highest ${stretch} mean` : "peak";
}
