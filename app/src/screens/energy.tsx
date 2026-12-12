// The energy of the jobs a person may see over a window, as the API counts it: the whole fleet's,
// over time, and by tier, workflow, repository and host. EACH SOURCE IS KEPT APART (a CPU's
// counter, a meter at the wall plug, macOS's estimate, a model's estimate), never summed with
// another, and a job no host measured is said as not measured, never as none.
import { Link } from "expo-router";
import { useState } from "react";
import { StyleSheet, Text, View } from "react-native";

import type { Api } from "../api/client";
import type { components } from "../api/schema";
import { grouped, joulesWords, kwhWords } from "../jobs/words";

export { kwhWords };
import { Chips, colors, Hint, Loading, Refused, Screen, Title, ToolbarField } from "../ui/kit";
import { useLoad } from "../ui/load";
import { radius, space, type } from "../ui/theme";
import { bucketWords, stretchWords } from "./overview";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

export type JobEnergy = components["schemas"]["api.JobEnergy"];
export type EnergyGroup = components["schemas"]["api.EnergyGroup"];
export type EnergySource = components["schemas"]["api.EnergySource"];

const windowChoices = (["24h", "7d", "30d"] as const).map((w) => ({ value: w, title: w }));

// sourceLook is how each source is named and drawn, the ones the API knows; any other is drawn
// quietly under its own name.
const sourceLook: Record<string, { name: string; short: string; tone: string; about: string }> = {
  rapl: {
    name: "CPU energy counter",
    short: "RAPL",
    tone: colors.accent,
    about: "the CPU package's own energy counter on a Linux host, split by CPU time into each job's share and the host's idle draw",
  },
  "rapl-unsplit": {
    name: "CPU energy counter, idle inside",
    short: "RAPL, unsplit",
    tone: colors.accentSoft,
    about: "the CPU's counter with no idle baseline, so the host's idle draw is inside each job's figure",
  },
  meter: { name: "Wall-plug meter", short: "meter", tone: colors.warn, about: "a meter at the wall plug, for the whole machine (a Mac)" },
  process: { name: "macOS estimate", short: "process", tone: colors.ok, about: "macOS's own estimate for the VM's process, without the machine's idle draw" },
  estimate: {
    name: "Estimated, not measured",
    short: "estimate",
    tone: colors.quiet,
    about: "a model's estimate for a bought cloud shape no host measured: its vCPUs over its run at an assumed CPU load",
  },
};

export function lookOf(source: string) {
  return sourceLook[source] ?? { name: source || "source not recorded", short: source || "?", tone: colors.text2, about: "a source this app does not know" };
}


interface Asked {
  window: string;
  repository: string;
  tier: string;
}

export function EnergyScreen({ api, ask }: { api: Api; ask: Ask }) {
  const [draft, setDraft] = useState({ repository: "", tier: "" });
  const [asked, setAsked] = useState<Asked>({ window: "7d", repository: "", tier: "" });
  const [energy, reload] = useLoad(
    () =>
      ask(
        api.GET("/api/v1/jobs/energy", {
          params: {
            query: {
              window: asked.window,
              ...(asked.repository ? { repository: asked.repository } : {}),
              ...(asked.tier ? { tier: asked.tier } : {}),
            },
          },
        }),
      ),
    [asked],
  );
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
          <Title>Energy</Title>
          <Hint about="this page">
            {
              "What every job you may see used, measured from outside its VM by the host that ran it: on Linux the CPU's own energy counter (RAPL), split by CPU time into each job's share and the host's idle draw; on a Mac a meter at the wall plug; on a bought cloud shape a labelled estimate. Each source is kept apart, never added to another, since they measure different things."
            }
          </Hint>
        </View>
        <Link href="/jobs" style={styles.link}>
          Jobs
        </Link>
      </View>
      <View style={styles.toolbar}>
        <ToolbarField label="Repository" value={draft.repository} onChange={(repository) => setDraft({ ...draft, repository })} onApply={apply} placeholder="owner/name" />
        <ToolbarField label="Tier" value={draft.tier} onChange={(tier) => setDraft({ ...draft, tier })} onApply={apply} placeholder="tier" width={120} />
        <Chips label="Window" options={windowChoices} chosen={asked.window} onChoose={(window) => setAsked((a) => (a.window === window ? a : { ...a, window }))} />
      </View>
      {energy.state === "loading" ? <Loading /> : null}
      {energy.state === "refused" ? <Refused refusal={energy.refusal} retry={reload} /> : null}
      {energy.state === "ok" ? <EnergyView energy={energy.value} /> : null}
    </Screen>
  );
}

export function EnergyView({ energy }: { energy: JobEnergy }) {
  const total = energy.total;
  // AN ESTIMATE IS NOT A MEASUREMENT: its jobs are counted apart.
  const measuredJobs = (total.sources ?? []).filter((s) => s.source !== "estimate").reduce((n, s) => n + s.jobs, 0);
  const estimatedJobs = (total.sources ?? []).find((s) => s.source === "estimate")?.jobs ?? 0;
  const lead = (total.sources ?? [])[0];

  if (total.jobs === 0) {
    return <Text style={styles.empty}>No job you may see started in this window.</Text>;
  }

  return (
    <View style={styles.body}>
      <Text style={styles.cover}>
        {`${stretchWords(energy.since, new Date(energy.until).getTime() - new Date(energy.since).getTime(), energy.window)} · ${grouped(total.jobs)} jobs${energy.partial ? " · the jobs you may see in it are more than one read takes, so their oldest are left out" : ""}`}
      </Text>

      <View style={styles.tiles}>
        {(total.sources ?? []).map((s) => (
          <Tile
            key={s.source}
            title={lookOf(s.source).name}
            value={kwhWords(s.active_uj)}
            tone={lookOf(s.source).tone}
            note={`${grouped(s.jobs)} jobs${s.idle_uj > 0 ? ` · +${kwhWords(s.idle_uj)} idle draw` : ""}`}
          />
        ))}
        {lead ? (
          <Tile
            title="Jobs per kWh"
            value={lead.active_uj > 0 ? grouped(lead.jobs / (lead.active_uj / 3.6e12), 0) : "-"}
            note={`by the ${lookOf(lead.source).short} jobs`}
          />
        ) : null}
        <Tile
          title="Energy per job"
          value={lead ? joulesWords(lead.p50_uj) : "-"}
          note={lead ? `median, p90 ${joulesWords(lead.p90_uj)}` : "none measured"}
        />
        <Tile
          title="Measured"
          value={`${Math.round((measuredJobs / total.jobs) * 100)}%`}
          note={
            [estimatedJobs > 0 ? `${grouped(estimatedJobs)} estimated` : "", total.unmeasured > 0 ? `${grouped(total.unmeasured)} not measured` : ""]
              .filter((w) => w !== "")
              .join(" · ") || "every job"
          }
        />
      </View>

      <EnergyChart energy={energy} />

      <GroupTable title="By tier" about="Each tier's jobs and their energy." groups={(energy.tiers ?? [])} total={total} />
      <GroupTable
        title="Workflows that used the most"
        about="The fifteen workflows whose jobs used the most energy in the window, the most first."
        groups={(energy.workflows ?? [])}
        total={total}
      />
      <GroupTable title="By repository" about="Each repository's jobs and their energy." groups={(energy.repositories ?? [])} total={total} />
      <GroupTable
        title="By host"
        about="Each machine's jobs and their energy: a host billet runs on by its node name, and a bought cloud shape whose job no node is recorded for by its type."
        groups={(energy.nodes ?? [])}
        total={total}
      />
    </View>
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

const w = 720;
const h = 140;

// EnergyChart is each bucket's active energy, one bar a source side by side, never stacked: a
// stack would read as a sum.
function EnergyChart({ energy }: { energy: JobEnergy }) {
  const [at, setAt] = useState<number | null>(null);
  const buckets = energy.buckets ?? [];
  const sources = (energy.total.sources ?? []).map((s) => s.source);
  const top = Math.max(1, ...buckets.flatMap((b) => (b.sources ?? []).map((s) => s.active_uj)));
  const slot = w / Math.max(1, buckets.length);
  const bar = (slot * 0.8) / Math.max(1, sources.length);
  const shown = at !== null ? buckets[at] : null;

  return (
    <View style={styles.chart}>
      <View style={styles.chartHead}>
        <Text style={styles.chartTitle}>Energy over time</Text>
        <View style={styles.legend}>
          {sources.map((s) => (
            <View key={s} style={styles.legendItem}>
              <View style={[styles.swatch, { backgroundColor: lookOf(s).tone }]} />
              <Text style={styles.legendText}>{lookOf(s).short}</Text>
            </View>
          ))}
          <Text style={styles.legendText}>{`top ${kwhWords(top)} a bucket`}</Text>
        </View>
      </View>
      <Text style={styles.readout}>
        {shown
          ? `${stretchWords(shown.name, energy.bucket_ms, energy.window)} · ${grouped(shown.jobs)} jobs · ${
              (shown.sources ?? []).length > 0 ? (shown.sources ?? []).map((s) => `${lookOf(s.source).short} ${kwhWords(s.active_uj)}`).join(" · ") : "none measured"
            }`
          : "Point at a bar to read its stretch."}
      </Text>
      <View style={styles.plot}>
        <svg width="100%" height={h} viewBox={`0 0 ${w} ${h}`} preserveAspectRatio="none" aria-hidden onMouseLeave={() => setAt(null)}>
          {buckets.map((b, i) => (
            <g key={b.name}>
              <rect x={i * slot} y={0} width={slot} height={h} style={{ fill: at === i ? colors.accentSoft : "transparent" }} onMouseEnter={() => setAt(i)} />
              {sources.map((s, k) => {
                const v = (b.sources ?? []).find((x) => x.source === s)?.active_uj ?? 0;
                const bh = (v / top) * (h - 6);
                return v > 0 ? (
                  <rect
                    key={s}
                    x={i * slot + slot * 0.1 + k * bar}
                    y={h - bh}
                    width={Math.max(1, bar - 1)}
                    height={bh}
                    style={{ fill: lookOf(s).tone, pointerEvents: "none" }}
                  />
                ) : null;
              })}
            </g>
          ))}
        </svg>
      </View>
      <View style={styles.axis}>
        <Text style={styles.axisText}>{buckets[0] ? bucketWords(buckets[0].name, energy.window) : ""}</Text>
        <Text style={styles.axisText}>now</Text>
      </View>
    </View>
  );
}

// GroupTable is a list of groups, each source's energy on a line of its own with its share of that
// source's whole window, so two sources are never compared as one number.
function GroupTable({
  title,
  about,
  groups,
  total,
  name = (n: string) => n,
  link,
}: {
  title: string;
  about: string;
  groups: EnergyGroup[];
  total: EnergyGroup;
  name?: (n: string) => string;
  link?: (n: string) => string;
}) {
  const whole = (source: string) => (total.sources ?? []).find((s) => s.source === source)?.active_uj ?? 0;

  return (
    <View style={styles.table}>
      <View style={styles.titleRow}>
        <Text style={styles.chartTitle}>{title}</Text>
        <Hint about={title.toLowerCase()}>{about}</Hint>
      </View>
      <View style={styles.head}>
        <Text style={[styles.headText, styles.cellName]}>Name</Text>
        <Text style={[styles.headText, styles.cellNum]}>Jobs</Text>
        <Text style={[styles.headText, styles.cellSource]}>Source</Text>
        <Text style={[styles.headText, styles.cellNum]}>Used</Text>
        <Text style={[styles.headText, styles.cellNum]}>Idle draw</Text>
        <Text style={[styles.headText, styles.cellNum]}>Per job</Text>
        <Text style={[styles.headText, styles.cellShare]}>Share</Text>
      </View>
      {groups.map((g) => (
        <View key={g.name} style={styles.row}>
          <View style={styles.cellName}>
            {link ? (
              <Link href={link(g.name) as never} style={styles.name}>
                {name(g.name) || "(not recorded)"}
              </Link>
            ) : (
              <Text style={styles.name} numberOfLines={1}>
                {name(g.name) || "(not recorded)"}
              </Text>
            )}
            {g.unmeasured > 0 ? <Text style={styles.sub}>{`${grouped(g.unmeasured)} not measured`}</Text> : null}
          </View>
          <Text style={[styles.num, styles.cellNum]}>{grouped(g.jobs)}</Text>
          <View style={styles.lines}>
            {(g.sources ?? []).length === 0 ? <Text style={styles.sub}>none measured</Text> : null}
            {(g.sources ?? []).map((s) => {
              const share = whole(s.source) > 0 ? s.active_uj / whole(s.source) : 0;
              return (
                <View key={s.source} style={styles.line}>
                  <Text style={[styles.sourceText, styles.cellSource, { color: lookOf(s.source).tone }]}>{lookOf(s.source).short}</Text>
                  <Text style={[styles.num, styles.cellNum]}>{kwhWords(s.active_uj)}</Text>
                  <Text style={[styles.num, styles.cellNum]}>{s.idle_uj > 0 ? kwhWords(s.idle_uj) : "-"}</Text>
                  <Text style={[styles.num, styles.cellNum]}>{joulesWords(s.p50_uj)}</Text>
                  <View style={styles.cellShare}>
                    <View style={styles.track}>
                      <View style={[styles.fill, { width: `${Math.max(1, share * 100)}%`, backgroundColor: lookOf(s.source).tone }]} />
                    </View>
                    <Text style={styles.shareText}>{`${Math.round(share * 100)}%`}</Text>
                  </View>
                </View>
              );
            })}
          </View>
        </View>
      ))}
    </View>
  );
}

const styles = StyleSheet.create({
  header: { flexDirection: "row", alignItems: "center", justifyContent: "space-between", gap: space.m, zIndex: 4 },
  titleRow: { flexDirection: "row", alignItems: "center", gap: space.s, zIndex: 3 },
  link: { fontSize: 13, color: colors.accent },
  toolbar: { flexDirection: "row", flexWrap: "wrap", gap: space.s, alignItems: "center", zIndex: 3 },
  body: { gap: space.xl },
  empty: { fontSize: type.body, color: colors.muted },
  cover: { fontSize: type.small, color: colors.muted, fontFamily: type.mono },
  tiles: { flexDirection: "row", flexWrap: "wrap", gap: space.m },
  tile: { flexGrow: 1, flexBasis: 170, gap: 2, padding: space.m, borderWidth: 1, borderColor: colors.line, borderRadius: radius, backgroundColor: colors.raise },
  tileTitle: { fontSize: 11, fontWeight: "600", color: colors.muted, letterSpacing: 0.4, textTransform: "uppercase" },
  tileValue: { fontSize: 26, fontWeight: "700", color: colors.text, fontFamily: type.mono },
  tileNote: { fontSize: type.small, color: colors.muted, fontFamily: type.mono, minHeight: 16 },
  chart: { gap: space.xs },
  chartHead: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", justifyContent: "space-between", gap: space.s },
  chartTitle: { fontSize: type.body, fontWeight: "700", color: colors.text },
  legend: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: space.m },
  legendItem: { flexDirection: "row", alignItems: "center", gap: 4 },
  swatch: { width: 10, height: 6, borderRadius: 1 },
  legendText: { fontSize: type.small, color: colors.muted },
  readout: { fontSize: type.small, color: colors.text2, fontFamily: type.mono, minHeight: 16 },
  plot: { borderWidth: 1, borderColor: colors.line, borderRadius: radius, overflow: "hidden", backgroundColor: colors.raise },
  axis: { flexDirection: "row", justifyContent: "space-between" },
  axisText: { fontSize: 11, color: colors.muted, fontFamily: type.mono },
  table: { gap: space.xs },
  head: { flexDirection: "row", gap: space.m, paddingVertical: space.xs, borderBottomWidth: 1, borderBottomColor: colors.line },
  headText: { fontSize: 11, fontWeight: "600", color: colors.muted, letterSpacing: 0.4, textTransform: "uppercase" },
  row: { flexDirection: "row", gap: space.m, paddingVertical: space.s, borderBottomWidth: 1, borderBottomColor: colors.line },
  lines: { flexGrow: 5, flexShrink: 1, flexBasis: 0, gap: 2 },
  line: { flexDirection: "row", gap: space.m, alignItems: "center" },
  cellName: { flexGrow: 3, flexShrink: 1, flexBasis: 0, minWidth: 160 },
  cellNum: { width: 84, textAlign: "right" },
  cellSource: { width: 96 },
  cellShare: { flexGrow: 1, flexBasis: 120, flexDirection: "row", alignItems: "center", gap: space.s },
  name: { fontSize: 13, color: colors.text, fontFamily: type.mono },
  sub: { fontSize: type.small, color: colors.muted },
  num: { fontSize: 13, color: colors.text, fontFamily: type.mono },
  sourceText: { fontSize: type.small, fontFamily: type.mono },
  track: { flexGrow: 1, height: 6, borderRadius: 3, backgroundColor: colors.line, overflow: "hidden" },
  fill: { height: 6 },
  shareText: { width: 36, fontSize: type.small, color: colors.muted, fontFamily: type.mono, textAlign: "right" },
});
