// How long the jobs a person may see waited and ran, tier by tier, against the window just before,
// how each tier's waits and runs spread, and the workflows that ran longest, as the API counts them
// over the jobs that started in a window. Every figure is the API's, the comparison's state too:
// this screen shows them, links each percentile to the job that holds it, says the change between
// two figures the API gave, and says a figure the API could not measure as not measured, never as
// zero.
import { Link } from "expo-router";
import { useState } from "react";
import { Pressable, ScrollView, StyleSheet, Text, View } from "react-native";

import type { Api } from "../api/client";
import type { components } from "../api/schema";
import { grouped, shortDuration } from "../jobs/words";
import { Chips, colors, Hint, Loading, Refused, Screen, Title, ToolbarField } from "../ui/kit";
import { useLoad } from "../ui/load";
import { radius, space, type } from "../ui/theme";
import { type Split, splitChoices, SplitView } from "./statsplit";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

export type JobStats = components["schemas"]["api.JobStats"];
export type StatsBefore = components["schemas"]["api.StatsBefore"];
type Percentiles = components["schemas"]["api.Percentiles"];
export type TierStats = components["schemas"]["api.TierStats"];

// The windows the API takes, in its own words.
export const statsWindows = ["24h", "7d", "30d"] as const;

const windowChoices = statsWindows.map((w) => ({ value: w, title: w }));

export interface Asked {
  window: string;
  repository: string;
  tier: string;
}

export function JobStatsScreen({ api, ask }: { api: Api; ask: Ask }) {
  const [draft, setDraft] = useState({ repository: "", tier: "" });
  const [asked, setAsked] = useState<Asked>({ window: "7d", repository: "", tier: "" });

  // THE FIGURES CARRY WHAT THEY WERE ASKED FOR, so the line saying what they are over is never
  // the next ask's while their own are still shown.
  const [stats, reload, refresh] = useLoad(async () => {
    const value = await ask(
      api.GET("/api/v1/jobs/stats", {
        params: {
          query: {
            window: asked.window,
            compare: "before",
            ...(asked.repository ? { repository: asked.repository } : {}),
            ...(asked.tier ? { tier: asked.tier } : {}),
          },
        },
      }),
    );

    return { asked, value };
  }, [asked]);

  // THE SPLIT CHOSEN, kept while the figures are read again.
  const [split, setSplit] = useState<Split>("tier");

  // A FILTER ALREADY SHOWN is never asked for again.
  const apply = () => {
    const next = { window: asked.window, repository: draft.repository.trim(), tier: draft.tier.trim() };
    if (next.repository !== asked.repository || next.tier !== asked.tier) {
      setAsked(next);
    }
  };

  return (
    <Screen>
      <View style={styles.header}>
        <View style={styles.titleRow}>
          <Title>Statistics</Title>
          <Hint about="these statistics">
            {
              "How long the jobs you may see waited and ran, tier by tier, against the same span just before, and how their waits and runs spread. Each percentile links to the job that holds it. The control plane reads a window once a minute for everyone."
            }
          </Hint>
        </View>
        <Link href="/jobs" style={styles.link}>
          Jobs
        </Link>
      </View>
      <View style={styles.toolbar}>
        <ToolbarField
          label="Repository"
          value={draft.repository}
          onChange={(repository) => setDraft({ ...draft, repository })}
          onApply={apply}
          placeholder="owner/name"
        />
        <ToolbarField label="Tier" value={draft.tier} onChange={(tier) => setDraft({ ...draft, tier })} onApply={apply} placeholder="tier" width={120} />
        <Chips
          label="Window"
          options={windowChoices}
          chosen={asked.window}
          // THE WINDOW SHOWN is never asked for again.
          onChoose={(window) => setAsked((a) => (a.window === window ? a : { ...a, window }))}
        />
      </View>

      {stats.state === "loading" ? <Loading /> : null}
      {stats.state === "refused" ? <Refused refusal={stats.refusal} retry={reload} /> : null}
      {stats.state === "ok" ? <StatsView stats={stats.value.value} asked={stats.value.asked} again={refresh} /> : null}
      {stats.state === "ok" ? <OverTime api={api} ask={ask} asked={stats.value.asked} split={split} onSplit={setSplit} /> : null}
    </Screen>
  );
}

// OverTime is the jobs over time, split as chosen: asked only once the figures above are shown, over
// what they are over, so it never says another window or another narrowing than they do.
function OverTime({ api, ask, asked, split, onSplit }: { api: Api; ask: Ask; asked: Asked; split: Split; onSplit: (s: Split) => void }) {
  const [trends, reloadTrends] = useLoad(
    () =>
      ask(
        api.GET("/api/v1/jobs/trends", {
          params: {
            query: {
              window: asked.window,
              split,
              ...(asked.repository ? { repository: asked.repository } : {}),
              ...(asked.tier ? { tier: asked.tier } : {}),
            },
          },
        }),
      ),
    [asked, split],
  );

  return (
      <View style={styles.overTime}>
        <View style={styles.titleRow}>
          <Text role="heading" aria-level={2} style={styles.section}>
            Over time
          </Text>
          <Hint about="the jobs over time">
            {
              "The jobs you may see that started in the window, split by tier or by workflow: the eight busiest each have a chart of their jobs by result and of their run at p50 and p90, and the rest of the jobs share one more. Every chart is drawn to the same scale, so two read against each other."
            }
          </Hint>
        </View>
        <Chips
          label="Split by"
          options={splitChoices}
          chosen={split}
          // THE SPLIT SHOWN is never asked for again.
          onChoose={(s) => {
            if (s !== split && (s === "tier" || s === "workflow")) {
              onSplit(s);
            }
          }}
        />
        {trends.state === "loading" ? <Loading /> : null}
        {trends.state === "refused" ? <Refused refusal={trends.refusal} retry={reloadTrends} /> : null}
        {trends.state === "ok" ? (
          <>
            <Text style={styles.coverText}>{`${rangeWords(trends.value.since, trends.value.until)} · split by ${trends.value.split}`}</Text>
            <SplitView trends={trends.value} />
          </>
        ) : null}
      </View>
  );
}

// coverWords says what the figures shown are over: the jobs the person may see, narrowed as
// they were asked for, which the toolbar may no longer say once edited.
export function coverWords(asked: Asked): string {
  const narrowed = [asked.repository ? `in ${asked.repository}` : "", asked.tier ? `on ${asked.tier}` : ""].filter((w) => w !== "");

  return narrowed.length === 0 ? "every job you may see" : narrowed.join(" ");
}

// rangeWords is a window's ends, tersely, in the browser's time.
export function rangeWords(since: string, until: string): string {
  const at = (s: string) => {
    const t = new Date(s);
    if (Number.isNaN(t.getTime())) {
      return s;
    }

    return `${t.toLocaleDateString(undefined, { month: "short", day: "numeric" })} ${String(t.getHours()).padStart(2, "0")}:${String(t.getMinutes()).padStart(2, "0")}`;
  };

  return `${at(since)} – ${at(until)}`;
}

// compareWords is what became of the comparison with the window before, as the API decided it:
// a short word for the line, and why at length for its hint.
export function compareWords(b: StatsBefore | null | undefined, window: string): { short: string; long: string } {
  switch (b?.state) {
    case "compared":
      return {
        short: `vs ${rangeWords(b.since, b.until)}`,
        long: `Each change is against the same jobs over the ${window} just before, read within a minute of this window.`,
      };
    case "partial":
      return {
        short: "not compared",
        long: "The jobs you may see in this window or the one before are more than one read takes, so one lost its oldest and a change between them would be the bound's.",
      };
    case "unrecorded":
      return {
        short: "not compared",
        long: `billet records no job that started before the ${window} before this one, so it may not have been recording then; that window's few jobs, or none, say nothing.`,
      };
    case "unreadable":
      return { short: "not compared", long: `The ${window} before could not be read; asked again, it may be.` };
    case "not_in_time":
      return { short: "not compared yet", long: `The ${window} before is still being read; asked again in a moment, it is likely to be there.` };
    default:
      return { short: "not compared", long: "The control plane said nothing of the window before." };
  }
}

// countChange is a count against the window before's: a whole percent with its sign, "same" for
// none, "new" over a count of none, since a share of nothing is no figure.
export function countChange(now: number, before: number | undefined): string {
  if (before === undefined) {
    return "";
  }
  if (before === 0) {
    return now === 0 ? "same" : "new";
  }
  // ROUNDED BY ITS SIZE, a rise and a fall alike.
  const share = ((now - before) / before) * 100;
  const pct = Math.round(Math.abs(share));
  if (pct === 0) {
    return "same";
  }

  return `${share > 0 ? "+" : "−"}${pct}%`;
}

// timeChange is a duration against the window before's, with its sign; empty where either
// window's figure is not recorded.
export function timeChange(now: number | null | undefined, before: number | null | undefined): string {
  if (now === null || now === undefined || before === null || before === undefined) {
    return "";
  }
  const d = now - before;
  if (Math.abs(d) < 1000) {
    return "same";
  }

  return `${d > 0 ? "+" : "−"}${shortDuration(Math.abs(d))}`;
}

// edgeWords is a histogram's edge in its largest whole unit.
export function edgeWords(ms: number): string {
  if (ms % 3_600_000 === 0) {
    return `${ms / 3_600_000}h`;
  }
  if (ms % 60_000 === 0) {
    return `${ms / 60_000}m`;
  }

  return `${Math.round(ms / 1000)}s`;
}

// bucketNames are a histogram's buckets by its edges: below the first, between each two, and
// from the last on.
export function bucketNames(edges: number[]): string[] {
  if (edges.length === 0) {
    return [];
  }

  return [`<${edgeWords(edges[0]!)}`, ...edges.slice(1).map((e, i) => `${edgeWords(edges[i]!)}–${edgeWords(e)}`), `≥${edgeWords(edges[edges.length - 1]!)}`];
}

// vcpuWords is the vCPU-hours a tier's jobs were charged, or a dash for none recorded.
export function vcpuWords(t: Pick<TierStats, "vcpu_hours" | "vcpu_jobs">): string {
  return t.vcpu_hours === null || t.vcpu_hours === undefined ? "–" : grouped(t.vcpu_hours, 1);
}

// cpuWords is the CPU a tier's jobs used over what they were charged, or "not measured".
export function cpuWords(t: Pick<TierStats, "cpu_used" | "cpu_measured">): string {
  return t.cpu_used === null || t.cpu_used === undefined ? "not measured" : `${Math.round(t.cpu_used * 100)}%`;
}

function StatsView({ stats, asked, again }: { stats: JobStats; asked: Asked; again: () => void }) {
  const tiers = stats.tiers ?? [];
  const workflows = stats.slowest_workflows ?? [];
  const before = stats.before;
  const compared = before?.state === "compared";
  const beforeTiers = new Map((compared ? (before?.tiers ?? []) : []).map((t) => [t.tier, t]));
  const gone = compared ? (before?.tiers ?? []).filter((t) => !tiers.some((n) => n.tier === t.tier)) : [];
  const names = bucketNames(stats.histogram_edges_ms ?? []);
  const cmp = compareWords(before, stats.window);

  return (
    <View style={styles.body}>
      <View style={styles.cover}>
        <Text style={styles.coverText}>{`${rangeWords(stats.since, stats.until)} · ${coverWords(asked)}`}</Text>
        <Text style={compared ? styles.coverText : styles.notCompared}>{cmp.short}</Text>
        <Hint about="the comparison">{cmp.long}</Hint>
        {before?.state === "not_in_time" ? (
          <Pressable role="button" onPress={again} style={styles.again}>
            <Text style={styles.againText}>Compare again</Text>
          </Pressable>
        ) : null}
        {stats.partial ? (
          <>
            <Text style={styles.notCompared}>partial</Text>
            <Hint about="a partial window">The jobs you may see in this window are more than one read takes, so their oldest are left out of every figure.</Hint>
          </>
        ) : null}
      </View>

      <Text style={styles.section}>By tier</Text>
      {tiers.length === 0 ? <Text style={styles.empty}>No job you may see started in this window.</Text> : null}
      {tiers.length > 0 ? (
        <ScrollView horizontal contentContainerStyle={styles.tableScroll}>
          <View style={styles.table}>
            <View style={[styles.row, styles.headRow]}>
              {["Tier", "Jobs", "Wait p50", "Wait p90", "Run p50", "Run p90", "vCPU-h", "CPU used"].map((c, i) => (
                <Text key={c} style={[styles.head, i === 0 ? styles.nameCell : styles.headFigure]}>
                  {c}
                </Text>
              ))}
            </View>
            {tiers.map((t) => (
              <TierRow key={t.tier} tier={t} before={beforeTiers.get(t.tier)} compared={compared} names={names} />
            ))}
          </View>
        </ScrollView>
      ) : null}
      {gone.length > 0 ? (
        <Text style={styles.empty}>{`Ran before, none now: ${gone.map((t) => `${t.tier} (${grouped(t.jobs)})`).join(", ")}`}</Text>
      ) : null}

      <Text style={styles.section}>Slowest workflows, by run p90</Text>
      {workflows.length === 0 ? <Text style={styles.empty}>No run of a job you may see is recorded in this window.</Text> : null}
      {workflows.length > 0 ? (
        <ScrollView horizontal contentContainerStyle={styles.tableScroll}>
          <View style={styles.table}>
            <View style={[styles.row, styles.headRow]}>
              {["Workflow", "Jobs", "Run p50", "Run p90", "Run p99"].map((c, i) => (
                <Text key={c} style={[styles.head, i === 0 ? styles.workflowCell : styles.headFigure]}>
                  {c}
                </Text>
              ))}
            </View>
            {workflows.map((w) => (
              <View key={w.workflow} style={styles.row}>
                <Text numberOfLines={1} style={[styles.name, styles.workflowCell]}>
                  {w.workflow}
                </Text>
                <Text style={[styles.figure, styles.cell]}>{grouped(w.jobs)}</Text>
                <Figure label={`${w.workflow} run p50`} ms={w.run.p50_ms} lease={w.run.p50_lease} />
                <Figure label={`${w.workflow} run p90`} ms={w.run.p90_ms} lease={w.run.p90_lease} />
                <Figure label={`${w.workflow} run p99`} ms={w.run.p99_ms} lease={w.run.p99_lease} />
              </View>
            ))}
          </View>
        </ScrollView>
      ) : null}
    </View>
  );
}

function TierRow({ tier, before, compared, names }: { tier: TierStats; before: TierStats | undefined; compared: boolean; names: string[] }) {
  // A TIER THAT RAN NONE BEFORE is new beside a comparison, and nothing without one.
  const jobsBefore = compared ? (before?.jobs ?? 0) : undefined;

  return (
    <View style={styles.tierBlock}>
      <View style={styles.row}>
        <Text numberOfLines={1} style={[styles.name, styles.nameCell]}>
          {tier.tier}
        </Text>
        <Cell value={grouped(tier.jobs)} change={countChange(tier.jobs, jobsBefore)} />
        <Figure label={`${tier.tier} wait p50`} ms={tier.wait.p50_ms} lease={tier.wait.p50_lease} />
        <Figure label={`${tier.tier} wait p90`} ms={tier.wait.p90_ms} lease={tier.wait.p90_lease} change={timeChange(tier.wait.p90_ms, before?.wait.p90_ms)} />
        <Figure label={`${tier.tier} run p50`} ms={tier.run.p50_ms} lease={tier.run.p50_lease} />
        <Figure label={`${tier.tier} run p90`} ms={tier.run.p90_ms} lease={tier.run.p90_lease} change={timeChange(tier.run.p90_ms, before?.run.p90_ms)} />
        <Cell value={vcpuWords(tier)} />
        <Cell value={cpuWords(tier)} muted={tier.cpu_used === null || tier.cpu_used === undefined} />
      </View>
      <View style={styles.histograms}>
        <Histogram title="Wait" tier={tier.tier} counts={tier.wait_histogram ?? []} names={names} p={tier.wait} tone={colors.warn} />
        <Histogram title="Run" tier={tier.tier} counts={tier.run_histogram ?? []} names={names} p={tier.run} tone={colors.ok} />
      </View>
    </View>
  );
}

// changeTone is how a change reads: a longer time worse, a shorter better, a count neither.
function changeTone(change: string, timed: boolean) {
  if (!timed || change === "" || change === "same") {
    return styles.change;
  }

  return change.startsWith("+") ? styles.changeWorse : styles.changeBetter;
}

function Cell({ value, change = "", muted }: { value: string; change?: string; muted?: boolean }) {
  return (
    <View style={styles.cell}>
      <Text style={muted ? styles.mutedFigure : styles.figure}>{value}</Text>
      {change !== "" ? <Text style={changeTone(change, false)}>{change}</Text> : null}
    </View>
  );
}

// Figure is a percentile, a link to the job that holds it, with its change where one is given.
function Figure({ label, ms, lease, change = "" }: { label: string; ms: number | null | undefined; lease: string; change?: string }) {
  return (
    <View style={styles.cell}>
      {lease === "" ? (
        <Text style={styles.mutedFigure}>{shortDuration(ms)}</Text>
      ) : (
        <Link
          href={{ pathname: "/jobs/[lease]", params: { lease } }}
          aria-label={`${label} ${shortDuration(ms)}${change !== "" ? `, ${change} on the window before` : ""}`}
          style={styles.figureLink}
        >
          {shortDuration(ms)}
        </Link>
      )}
      {change !== "" ? <Text style={changeTone(change, true)}>{change}</Text> : null}
    </View>
  );
}

// Histogram is one measure's jobs by its buckets, as bars on one scale; what a screen reader hears
// is every bucket's count.
function Histogram({ title, tier, counts, names, p, tone }: { title: string; tier: string; counts: number[]; names: string[]; p: Percentiles; tone: string }) {
  const top = Math.max(1, ...counts);
  const heard = counts.map((n, i) => `${names[i] ?? i} ${grouped(n)}`).join(", ");

  return (
    <View style={styles.histogram} role="img" aria-label={`${tier} ${title.toLowerCase()} by bucket: ${p.count === 0 ? "none recorded" : heard}`}>
      <Text style={styles.histTitle}>{`${title} (${grouped(p.count)})`}</Text>
      <View style={styles.bars}>
        {counts.map((n, i) => (
          <View key={names[i] ?? i} style={styles.barSlot}>
            <View style={[styles.bar, { height: `${Math.round((n / top) * 100)}%`, backgroundColor: n > 0 ? tone : "transparent" }]} />
          </View>
        ))}
      </View>
      <View style={styles.histAxis}>
        <Text style={styles.axisText}>{names[0] ?? ""}</Text>
        <Text style={styles.axisText}>{names[names.length - 1] ?? ""}</Text>
      </View>
    </View>
  );
}

const styles = StyleSheet.create({
  overTime: { gap: space.m, marginTop: space.xl },
  header: { flexDirection: "row", flexWrap: "wrap", justifyContent: "space-between", alignItems: "center", gap: space.s, zIndex: 3 },
  titleRow: { flexDirection: "row", alignItems: "center", gap: space.s },
  link: { fontSize: 13, color: colors.accent },
  toolbar: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: space.s, zIndex: 2 },
  body: { gap: space.m },
  cover: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: space.s, zIndex: 1 },
  coverText: { fontSize: type.small, color: colors.text2, fontFamily: type.mono },
  notCompared: { fontSize: type.small, fontWeight: "600", color: colors.warn },
  again: { paddingHorizontal: space.s, paddingVertical: 2, borderWidth: 1, borderColor: colors.line, borderRadius: radius },
  againText: { fontSize: type.small, color: colors.accent },
  section: { fontSize: type.body, fontWeight: "700", color: colors.text, marginTop: space.s },
  empty: { fontSize: type.small, color: colors.muted },
  tableScroll: { flexGrow: 1 },
  table: { flexGrow: 1, minWidth: 760, borderWidth: 1, borderColor: colors.line, borderRadius: radius, backgroundColor: colors.raise },
  row: { flexDirection: "row", alignItems: "flex-start", paddingVertical: 6, paddingHorizontal: space.m, gap: space.s },
  headRow: { borderBottomWidth: 1, borderBottomColor: colors.line },
  head: { fontSize: 11, fontWeight: "600", color: colors.muted, letterSpacing: 0.4, textTransform: "uppercase" },
  tierBlock: { borderBottomWidth: 1, borderBottomColor: colors.line, paddingBottom: space.s },
  // THE NAME TAKES THE ROW'S SPARE WIDTH, so a long tier is shown whole and every figure sits
  // under its header at the row's right.
  nameCell: { flexGrow: 1, flexBasis: 0, minWidth: 160 },
  workflowCell: { flexGrow: 1, flexBasis: 0, minWidth: 260 },
  cell: { width: 82, alignItems: "flex-end" },
  // A FIGURE'S HEADER IS ALIGNED AS ITS FIGURES ARE, to the column's right edge.
  headFigure: { width: 82, textAlign: "right" },
  name: { fontSize: type.body, fontWeight: "600", color: colors.text },
  figure: { fontSize: 13, color: colors.text, fontFamily: type.mono },
  mutedFigure: { fontSize: 13, color: colors.muted, fontFamily: type.mono },
  figureLink: { fontSize: 13, color: colors.accent, fontFamily: type.mono },
  change: { fontSize: 11, color: colors.muted, fontFamily: type.mono },
  changeWorse: { fontSize: 11, color: colors.bad, fontFamily: type.mono },
  changeBetter: { fontSize: 11, color: colors.ok, fontFamily: type.mono },
  histograms: { flexDirection: "row", gap: space.l, paddingHorizontal: space.m },
  histogram: { flexGrow: 1, flexBasis: 0, gap: 2 },
  histTitle: { fontSize: 11, color: colors.muted },
  bars: { flexDirection: "row", alignItems: "flex-end", height: 36, gap: 2, borderBottomWidth: 1, borderBottomColor: colors.line },
  barSlot: { flexGrow: 1, flexBasis: 0, height: "100%", justifyContent: "flex-end" },
  bar: { width: "100%", borderTopLeftRadius: 1, borderTopRightRadius: 1 },
  histAxis: { flexDirection: "row", justifyContent: "space-between" },
  axisText: { fontSize: 10, color: colors.muted, fontFamily: type.mono },
});
