// The app's first screen: how the jobs a person may see went over the last day, week or month, as
// charts over time and four figures, from the control plane's trends of a window, which it reads
// once a minute for everyone. Pointing at or pressing a stretch of any chart says that stretch's
// figures beside them all; the buttons beside the readout step through them from the keyboard.
import { Link } from "expo-router";
import { useCallback, useState } from "react";
import { Pressable, StyleSheet, Text, View } from "react-native";

import type { Api } from "../api/client";
import type { components } from "../api/schema";
import { energySourceShort, grouped, kwhWords, shortDuration } from "../jobs/words";
import { Chips, colors, Hint, Loading, Refused, Screen, Title } from "../ui/kit";
import { useLoad } from "../ui/load";
import { usePoll } from "../ui/poll";
import { radius, space, type } from "../ui/theme";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;
export type Trends = components["schemas"]["api.JobTrends"];
export type Bucket = components["schemas"]["api.TrendBucket"];

// overviewPeriod is how often the overview reads its trends again while it is shown: the control
// plane shares a window's read for a minute, so sooner would read the same answer.
export const overviewPeriod = 60_000;

const windowChoices = [
  { value: "24h", title: "24h" },
  { value: "7d", title: "7d" },
  { value: "30d", title: "30d" },
] as const;

// The charts' drawing box.
const w = 720;
const h = 120;

const weekdays = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];
const months = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

// bucketWords is a moment of a window, in the browser's time, with its day and date whatever the
// window's length, so a reader never has to work out which Thursday a stretch was on. ALWAYS
// WITH ITS TIME: a window's stretches run from when the control plane read it, never from a
// clock's boundary, so a date alone would name a day a stretch is mostly not.
export function bucketWords(start: string, _window?: string): string {
  const t = new Date(start);
  if (Number.isNaN(t.getTime())) {
    return start;
  }

  return `${dayWords(t)} ${timeWords(t)}`;
}

function dayWords(t: Date): string {
  return `${weekdays[t.getDay()]} ${months[t.getMonth()]} ${t.getDate()}`;
}

function timeWords(t: Date): string {
  return `${String(t.getHours()).padStart(2, "0")}:${String(t.getMinutes()).padStart(2, "0")}`;
}

// stretchWords is a stretch from its start to its end, its date said once where both are on one
// day.
export function stretchWords(start: string, millis: number, window?: string): string {
  const t = new Date(start);
  if (Number.isNaN(t.getTime())) {
    return start;
  }
  const end = new Date(t.getTime() + millis);
  if (dayWords(end) === dayWords(t)) {
    return `${bucketWords(start, window)} – ${timeWords(end)}`;
  }

  return `${bucketWords(start, window)} – ${bucketWords(end.toISOString(), window)}`;
}

// failedShare is the failed jobs' share of those GitHub gave a result of succeeded, failed or
// cancelled, in whole percent; null where none has one, never a zero.
export function failedShare(b: Bucket): number | null {
  const finished = b.succeeded + b.failed + b.cancelled;

  return finished > 0 ? Math.round((b.failed / finished) * 100) : null;
}

// A Choice is the stretch the readout says: one pointed at, which the pointer leaving lets go of,
// or one pinned by a press or the keyboard's steps, which stays until another is.
export interface Choice {
  at: number;
  pinned: boolean;
}

export function OverviewScreen({ api, ask }: { api: Api; ask: Ask }) {
  const [window, setWindow] = useState("7d");
  const [chosen, setChosen] = useState<Choice | null>(null);
  // A BACKGROUND READ THAT FAILS keeps the dashboard shown, said not live, and is read again.
  const [trends, reload, refresh] = useLoad(() => ask(api.GET("/api/v1/jobs/trends", { params: { query: { window } } })), [window]);
  // THE FLEET'S ENERGY beside its jobs, read apart: a deployment whose hosts measure none, or a read
  // that fails, shows the rest of the overview as it was.
  const [energy, , refreshEnergy] = useLoad(() => ask(api.GET("/api/v1/jobs/energy", { params: { query: { window } } })), [window]);
  // THE ENERGY IS READ AGAIN WITH THE TRENDS, so the tile is never older than the charts beside it.
  const again = useCallback(() => {
    void refreshEnergy();

    return refresh();
  }, [refresh, refreshEnergy]);
  usePoll(trends.state === "ok", again, overviewPeriod);
  const stale = trends.state === "ok" ? trends.stale : undefined;

  return (
    <Screen>
      <View style={styles.header}>
        <Title>Overview</Title>
        <View style={styles.headRight}>
          <Chips
            label="Window"
            options={windowChoices}
            chosen={window}
            onChoose={(v) => {
              setChosen(null);
              setWindow(v);
            }}
          />
          {stale ? (
            <View style={styles.stale}>
              <Text style={styles.staleText}>Not live</Text>
              <Hint about="why it is not live" align="end">
                {`The last read of these figures failed, so what is shown is as it was; it is read again every minute. ${stale.message}`}
              </Hint>
            </View>
          ) : null}
          <Link href="/jobs" style={styles.link}>
            All jobs
          </Link>
        </View>
      </View>
      {trends.state === "loading" ? <Loading /> : null}
      {trends.state === "refused" ? <Refused refusal={trends.refusal} retry={reload} /> : null}
      {trends.state === "ok" ? (
        <TrendsView trends={trends.value} chosen={chosen} onChoose={setChosen} energy={energy.state === "ok" ? energy.value : undefined} />
      ) : null}
    </Screen>
  );
}

export function TrendsView({
  trends,
  chosen,
  onChoose,
  energy,
}: {
  trends: Trends;
  chosen: Choice | null;
  onChoose: (c: Choice | null) => void;
  energy?: components["schemas"]["api.JobEnergy"];
}) {
  const buckets = trends.buckets ?? [];
  const total = trends.total;
  const share = failedShare(total);
  // THE STRETCH SAID: the one pointed at or pinned, else the latest.
  const at = chosen !== null && chosen.at < buckets.length ? chosen.at : buckets.length - 1;
  const b = buckets[at];
  const point = (i: number) => {
    if (!chosen?.pinned) {
      onChoose({ at: i, pinned: false });
    }
  };
  const pin = (i: number) => onChoose({ at: i, pinned: true });
  const leave = () => {
    if (chosen && !chosen.pinned) {
      onChoose(null);
    }
  };

  if (total.jobs === 0) {
    return <Text style={styles.empty}>{`No jobs you may see started in the last ${trends.window}.`}</Text>;
  }

  return (
    <View style={styles.body}>
      <View style={styles.tiles}>
        <Tile title="Jobs" value={grouped(total.jobs)} note={trends.partial ? "at least" : ""} />
        <Tile
          title="Failed"
          value={grouped(total.failed)}
          note={[trends.partial ? "at least" : "", share === null ? "" : `${share}%`].filter((w) => w !== "").join(" · ")}
          tone={total.failed > 0 ? colors.bad : undefined}
        />
        <Tile title="Wait p90" value={shortDuration(total.wait_p90_ms)} note={`p50 ${shortDuration(total.wait_p50_ms)}`} />
        <Tile title="Run p90" value={shortDuration(total.run_p90_ms)} note={`p50 ${shortDuration(total.run_p50_ms)}`} />
        {energy ? <EnergyTile energy={energy} /> : null}
      </View>

      {b ? (
        <View style={styles.readout}>
          <Pressable role="button" aria-label="Earlier stretch" disabled={at <= 0} onPress={() => pin(Math.max(0, at - 1))} style={styles.step}>
            <Text style={styles.stepText}>‹</Text>
          </Pressable>
          <Text aria-live="polite" style={styles.readoutText}>
            {[
              stretchWords(b.start, trends.bucket_ms, trends.window),
              `${grouped(b.jobs)} ${b.jobs === 1 ? "job" : "jobs"}`,
              `${grouped(b.failed)} failed`,
              `wait p50 ${shortDuration(b.wait_p50_ms)} p90 ${shortDuration(b.wait_p90_ms)}`,
              `run p50 ${shortDuration(b.run_p50_ms)} p90 ${shortDuration(b.run_p90_ms)}`,
            ].join("  ·  ")}
          </Text>
          <Pressable
            role="button"
            aria-label="Later stretch"
            disabled={at >= buckets.length - 1}
            onPress={() => pin(Math.min(buckets.length - 1, at + 1))}
            style={styles.step}
          >
            <Text style={styles.stepText}>›</Text>
          </Pressable>
          <Hint about="the overview" align="end">
            {`The jobs you may see that started in the last ${trends.window}, in stretches of ${shortDuration(trends.bucket_ms)}, read by the control plane once a minute for everyone and read again here as often. Point at or press a stretch of any chart to say its figures here; a stretch with no job that recorded a time draws no line.${trends.partial ? " The window held more jobs than one read takes, so its oldest are left out." : ""}`}
          </Hint>
        </View>
      ) : null}

      <Chart title="Jobs" buckets={buckets} at={at} onPoint={point} onPin={pin} onLeave={leave} trends={trends} kind="results" />
      <Chart title="Wait" buckets={buckets} at={at} onPoint={point} onPin={pin} onLeave={leave} trends={trends} kind="wait" />
      <Chart title="Run" buckets={buckets} at={at} onPoint={point} onPin={pin} onLeave={leave} trends={trends} kind="run" />
    </View>
  );
}

// EnergyTile is the fleet's energy by the source most of its jobs were measured by, the others
// named beside it, never added to it; it leads to the energy page.
function EnergyTile({ energy }: { energy: components["schemas"]["api.JobEnergy"] }) {
  const sources = energy.total.sources ?? [];
  const lead = sources[0];
  if (!lead) {
    return <Tile title="Energy" value="-" note="no host measured any" />;
  }
  const others = sources.length - 1;

  return (
    <Link href="/energy" style={styles.tileLink}>
      <Tile
        title="Energy"
        value={kwhWords(lead.active_uj)}
        tone={colors.ok}
        note={`by the ${energySourceShort(lead.source)} · ${grouped(lead.jobs)} jobs${others > 0 ? ` · +${others} more ${others === 1 ? "source" : "sources"}` : ""}`}
      />
    </Link>
  );
}

function Tile({ title, value, note, tone }: { title: string; value: string; note: string; tone?: string }) {
  return (
    <View style={styles.tile}>
      <Text style={styles.tileTitle}>{title}</Text>
      <Text style={[styles.tileValue, tone ? { color: tone } : null]}>{value}</Text>
      <Text style={styles.tileNote}>{note}</Text>
    </View>
  );
}

// stacks are the parts a bucket's bar of results is drawn in, bottom first.
const stacks: { key: "succeeded" | "failed" | "cancelled" | "other"; tone: string; name: string }[] = [
  { key: "succeeded", tone: colors.ok, name: "succeeded" },
  { key: "failed", tone: colors.bad, name: "failed" },
  { key: "cancelled", tone: colors.quiet, name: "cancelled" },
  { key: "other", tone: colors.accent, name: "other or none yet" },
];

// timeLines are a time chart's two lines, the p50 solid and the p90 fainter.
function timeOf(b: Bucket, kind: "wait" | "run", p: 50 | 90): number | null {
  const v = kind === "wait" ? (p === 50 ? b.wait_p50_ms : b.wait_p90_ms) : p === 50 ? b.run_p50_ms : b.run_p90_ms;

  return v === null || v === undefined ? null : Math.max(0, v);
}

// linePath is a bucket figure's line across the chart, each bucket a flat step, broken where a
// bucket has none.
export function linePath(values: (number | null)[], top: number): string {
  return linePathIn(values, top, w, h);
}

// linePathIn is linePath in a chart of width by height.
export function linePathIn(values: (number | null)[], top: number, width: number, height: number): string {
  if (top <= 0 || values.length === 0) {
    return "";
  }
  const w = width;
  const h = height;
  const step = w / values.length;
  let d = "";
  let drawing = false;
  values.forEach((v, i) => {
    if (v === null) {
      drawing = false;

      return;
    }
    const y = Math.round((h - (v / top) * h) * 100) / 100;
    const x0 = Math.round(i * step * 100) / 100;
    const x1 = Math.round((i + 1) * step * 100) / 100;
    d += `${drawing ? "L" : "M"}${x0},${y}L${x1},${y}`;
    drawing = true;
  });

  return d;
}

function Chart({
  title,
  buckets,
  at,
  onPoint,
  onPin,
  onLeave,
  trends,
  kind,
}: {
  title: string;
  buckets: Bucket[];
  at: number;
  onPoint: (i: number) => void;
  onPin: (i: number) => void;
  onLeave: () => void;
  trends: Trends;
  kind: "results" | "wait" | "run";
}) {
  const window = trends.window;
  const n = buckets.length;
  const step = n > 0 ? w / n : w;
  const p50 = kind === "results" ? [] : buckets.map((b) => timeOf(b, kind, 50));
  const p90 = kind === "results" ? [] : buckets.map((b) => timeOf(b, kind, 90));
  const top = kind === "results" ? Math.max(1, ...buckets.map((b) => b.jobs)) : Math.max(0, ...p90.map((v) => v ?? 0), ...p50.map((v) => v ?? 0)) * 1.1;
  const topWords = kind === "results" ? `${grouped(Math.max(0, ...buckets.map((b) => b.jobs)))} jobs` : shortDuration(top / 1.1);

  return (
    <View style={styles.chart}>
      <View style={styles.chartHead}>
        <Text role="heading" aria-level={2} style={styles.chartTitle}>
          {title}
        </Text>
        <View style={styles.legend}>
          {kind === "results"
            ? stacks.map((s) => (
                <View key={s.key} style={styles.legendItem}>
                  <View style={[styles.swatch, { backgroundColor: s.tone }]} />
                  <Text style={styles.legendText}>{s.name}</Text>
                </View>
              ))
            : [
                { name: "p50", tone: colors.accent, faint: false },
                { name: "p90", tone: colors.accent, faint: true },
              ].map((s) => (
                <View key={s.name} style={styles.legendItem}>
                  <View style={[styles.swatch, { backgroundColor: s.tone, opacity: s.faint ? 0.45 : 1 }]} />
                  <Text style={styles.legendText}>{s.name}</Text>
                </View>
              ))}
          <Text style={styles.legendText}>{`top ${topWords}`}</Text>
        </View>
      </View>
      <View style={styles.plot}>
        <svg width="100%" height={h} viewBox={`0 0 ${w} ${h}`} preserveAspectRatio="none" aria-hidden onMouseLeave={onLeave}>
          {n > 0 && at >= 0 ? <rect data-part="chosen" x={at * step} y={0} width={step} height={h} style={{ fill: colors.accentSoft }} /> : null}
          {kind === "results"
            ? buckets.map((b, i) => {
                let y = h;
                return stacks.map((s) => {
                  const v = b[s.key];
                  if (v <= 0) {
                    return null;
                  }
                  const bh = (v / top) * (h - 4);
                  y -= bh;

                  return (
                    <rect
                      key={`${i}-${s.key}`}
                      data-part={`${s.key}-${i}`}
                      x={i * step + step * 0.15}
                      y={y}
                      width={step * 0.7}
                      height={bh}
                      style={{ fill: s.tone }}
                    />
                  );
                });
              })
            : [
                <path key="p90" data-part="p90" d={linePath(p90, top)} vectorEffect="non-scaling-stroke" style={{ fill: "none", stroke: colors.accent, strokeOpacity: 0.45, strokeWidth: 2 }} />,
                <path key="p50" data-part="p50" d={linePath(p50, top)} vectorEffect="non-scaling-stroke" style={{ fill: "none", stroke: colors.accent, strokeWidth: 2 }} />,
              ]}
          {buckets.map((b, i) => (
            <rect
              key={`hit-${i}`}
              data-part={`hit-${i}`}
              x={i * step}
              y={0}
              width={step}
              height={h}
              onMouseEnter={() => onPoint(i)}
              onClick={() => onPin(i)}
              style={{ fill: "transparent", cursor: "pointer" }}
            />
          ))}
        </svg>
      </View>
      <View style={styles.axis}>
        <Text style={styles.axisText}>{buckets[0] ? bucketWords(buckets[0].start, window) : ""}</Text>
        <Text style={styles.axisText}>{n > 0 ? "now" : ""}</Text>
      </View>
    </View>
  );
}

const styles = StyleSheet.create({
  header: { flexDirection: "row", flexWrap: "wrap", justifyContent: "space-between", alignItems: "center", gap: space.s, zIndex: 2 },
  headRight: { flexDirection: "row", alignItems: "center", gap: space.l },
  link: { fontSize: 13, color: colors.accent },
  stale: { flexDirection: "row", alignItems: "center", gap: 6 },
  staleText: { fontSize: type.small, fontWeight: "600", color: colors.warn },
  body: { gap: space.l },
  empty: { fontSize: type.body, color: colors.muted },
  tiles: { flexDirection: "row", flexWrap: "wrap", gap: space.m },
  tileLink: { flexGrow: 1, flexBasis: 150, display: "flex" },
  tile: {
    flexGrow: 1,
    flexBasis: 150,
    gap: 2,
    padding: space.m,
    borderWidth: 1,
    borderColor: colors.line,
    borderRadius: radius,
    backgroundColor: colors.raise,
  },
  tileTitle: { fontSize: 11, fontWeight: "600", color: colors.muted, letterSpacing: 0.4, textTransform: "uppercase" },
  tileValue: { fontSize: 26, fontWeight: "700", color: colors.text, fontFamily: type.mono },
  tileNote: { fontSize: type.small, color: colors.muted, fontFamily: type.mono, minHeight: 16 },
  readout: { flexDirection: "row", alignItems: "center", gap: space.s, zIndex: 1 },
  readoutText: { flexGrow: 1, flexShrink: 1, flexBasis: 0, minWidth: 0, fontSize: type.small, color: colors.text2, fontFamily: type.mono },
  step: { width: 24, height: 24, alignItems: "center", justifyContent: "center", borderWidth: 1, borderColor: colors.line, borderRadius: radius },
  stepText: { fontSize: 14, color: colors.text2 },
  chart: { gap: space.xs },
  chartHead: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", justifyContent: "space-between", gap: space.s },
  chartTitle: { fontSize: type.body, fontWeight: "700", color: colors.text },
  legend: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: space.m, flexShrink: 1 },
  legendItem: { flexDirection: "row", alignItems: "center", gap: 4 },
  swatch: { width: 10, height: 6, borderRadius: 1 },
  legendText: { fontSize: type.small, color: colors.muted },
  plot: { borderWidth: 1, borderColor: colors.line, borderRadius: radius, overflow: "hidden", backgroundColor: colors.raise },
  axis: { flexDirection: "row", justifyContent: "space-between" },
  axisText: { fontSize: 11, color: colors.muted, fontFamily: type.mono },
});
