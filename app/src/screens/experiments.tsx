// What the data showed: the EE 798 study's checks of billet's measurements and its seven
// experiments with them, in the talk's order and in its words, each drawn as the comparison it
// made. EVERY PANEL IS A ONE-TIME EXPERIMENT WITH ITS DATE, never a live figure: the deployment's
// own figures are the Energy page's. A simulation is said as one, a result that could not tell
// says so, and the Mac's memory check is a fail.
import { Link } from "expo-router";
import type { ReactNode } from "react";
import { StyleSheet, Text, View } from "react-native";

import { colors, Hint, Screen, Title } from "../ui/kit";
import { radius, space, type } from "../ui/theme";

// The outcomes, in slide 21's words, and how each is drawn.
type Outcome = "Fail: Mac memory" | "Close match" | "Measured" | "Yes" | "Can't tell" | "Pass (simulated)" | "Mixed" | "Pass, before the fix";

const outcomeTone: Record<Outcome, { tone: string; soft: string }> = {
  "Fail: Mac memory": { tone: colors.bad, soft: colors.badSoft },
  "Close match": { tone: colors.ok, soft: colors.okSoft },
  Measured: { tone: colors.accent, soft: colors.accentSoft },
  Yes: { tone: colors.warn, soft: colors.warnSoft },
  "Can't tell": { tone: colors.quiet, soft: colors.quietSoft },
  "Pass (simulated)": { tone: colors.ok, soft: colors.okSoft },
  Mixed: { tone: colors.warn, soft: colors.warnSoft },
  "Pass, before the fix": { tone: colors.ok, soft: colors.okSoft },
};

// glance is slide 21, every row in its words.
export const glance: { id: string; question: string; outcome: Outcome; line: string }[] = [
  { id: "checks", question: "Are billet's numbers right?", outcome: "Fail: Mac memory", line: "Linux all right; Mac memory ~0.5 GB high" },
  { id: "meter", question: "Does the energy meter match the wall?", outcome: "Close match", line: "near-perfect straight line" },
  { id: "third", question: "Do jobs use what they're given?", outcome: "Measured", line: "about a third; sizes match GitHub" },
  { id: "cores", question: "Do shared cores slow jobs?", outcome: "Yes", line: "up to 43% slower when packed" },
  { id: "boost", question: "Does a slower CPU save energy?", outcome: "Measured", line: "mostly no, it costs ~20% more" },
  { id: "real", question: "Does pinning help real CI?", outcome: "Can't tell", line: "busier weeks were slower either way" },
  { id: "idle", question: "Does turning off idle servers help?", outcome: "Pass (simulated)", line: "94 to 98% less idle energy" },
  { id: "queue", question: "Does a smarter queue help?", outcome: "Mixed", line: "small jobs faster, huge jobs slower" },
  { id: "snapshot", question: "Are snapshot starts faster?", outcome: "Pass, before the fix", line: "about 8x faster to be ready" },
];

const outcomeOf = (id: string) => glance.find((g) => g.id === id)!.outcome;

export function ExperimentsScreen() {
  return (
    <Screen>
      <View style={styles.header}>
        <View style={styles.titleRow}>
          <Title>What the data showed</Title>
          <Hint about="this page">
            {
              "The EE 798 study, fall 2026, on billet's own fleet: first whether billet's measurements are right, then seven experiments that used them to try to save energy and time. Each panel is one experiment, run once on the date it says; none is a live figure. Your fleet's own energy, now, is on the Energy page."
            }
          </Hint>
        </View>
        <Link href="/energy" style={styles.link}>
          Your fleet's energy now
        </Link>
      </View>

      <ExperimentsBody />
    </Screen>
  );
}

// ExperimentsBody is the page below its header: the glance, the checks and the experiments.
export function ExperimentsBody() {
  return (
    <>
      <View style={styles.glance}>
        <Text style={styles.kicker}>Results at a glance</Text>
        {glance.map((g, i) => (
          <View key={g.id} style={[styles.glanceRow, i === 2 ? styles.glanceBreak : null]}>
            <Text style={styles.glanceQ}>{g.question}</Text>
            <Chip outcome={g.outcome} />
            <Text style={styles.glanceLine}>{g.line}</Text>
          </View>
        ))}
      </View>

      <Text style={styles.section}>First: are the numbers right?</Text>
      <View style={styles.grid}>
        <Panel
          title="Known-load checks"
          question="Does billet measure what a job was built to use?"
          outcome={outcomeOf("checks")}
          when="Linux runs 12 to 16; Mac 5 runs"
          against="what each job was built to use"
        >
          <RatioChart />
          <MarginBar />
        </Panel>
        <Panel
          title="The CPU's meter against the wall"
          question="Does the CPU's energy counter (RAPL) track what the server draws at the wall?"
          outcome={outcomeOf("meter")}
          when="drained server, 40 runs"
          against="a meter at the wall plug"
          caveat="On AMD, RAPL is a model of the package's energy; this check is why it is trusted. About 80 W of the server's idle draw is outside the CPU package."
        >
          <WallLine />
          <Figures
            items={[
              ["0.891", "of the energy above idle reaches a job"],
              ["26 of 40", "runs within 0.85 to 1.02"],
            ]}
          />
        </Panel>
      </View>

      <Text style={styles.section}>Then: what the data showed</Text>
      <View style={styles.grid}>
        <Panel
          title="Jobs use a third of what they get"
          question="Are jobs given more than they use?"
          outcome={outcomeOf("third")}
          when="300 random jobs of 3,027 on one server, Oct 9"
          against="GitHub's own records"
          caveat="Memory includes the host's page cache for the job, so it reads high; size suggestions use the VM's own memory."
        >
          <Bars
            unit="%"
            max={100}
            rows={[
              { label: "CPU, median", value: 29.3, tone: colors.accent },
              { label: "CPU, p90", value: 54.7, tone: colors.accent, faint: true },
              { label: "Memory, median", value: 35.3, tone: colors.warn },
              { label: "Memory, p90", value: 92.2, tone: colors.warn, faint: true },
            ]}
            caption="Used, as a share of what the job was given"
          />
          <Split
            caption="Size suggestions, week ending Nov 4"
            parts={[
              { label: "keep", value: 30, tone: colors.ok },
              { label: "larger", value: 7, tone: colors.warn },
              { label: "smaller", value: 6, tone: colors.accent },
            ]}
          />
          <Figures
            items={[
              ["78 of 78", "suggestions matched GitHub"],
              ["977 J", "a typical job's energy (p90 4,900 J)"],
            ]}
          />
        </Panel>

        <Panel
          title="Packing jobs onto shared cores slows them"
          question="Does it matter which CPU cores a job runs on?"
          outcome={outcomeOf("cores")}
          when="drained server, Oct 23: 112 runs, 736 VMs, 3 runs each"
          against="today's default, no pinning"
        >
          <Groups
            unit="s"
            caption="Seconds per VM, mean of 3 runs (lower is better)"
            series={[
              { name: "unpinned (today)", tone: colors.quiet },
              { name: "packed", tone: colors.warn },
              { name: "spread", tone: colors.accent },
            ]}
            groups={[
              { label: "build ×4", values: [36.9, 46.5, 32.5] },
              { label: "build ×8", values: [44.7, 54.0, 41.5] },
              { label: "memory ×4", values: [79.4, 103.5, 82.2] },
              { label: "memory ×8", values: [148.7, 154.5, 148.5] },
            ]}
          />
          <Figures
            items={[
              ["+43%", "packed against spread, 4-VM build (+26% against today)"],
              ["−12 to 13%", "package energy packed, memory ×8, for ~4% more time"],
              ["0.9 s vs 6.6 s", "spread's spread of times against unpinned; not faster (p 0.36)"],
            ]}
          />
        </Panel>

        <Panel
          title="Slowing the CPU down wasted energy"
          question="Does a slower CPU save energy?"
          outcome={outcomeOf("boost")}
          when="drained server: 3 runs each spread, 2 packed"
          against="normal speed, boost on"
          caveat="The packed result (−15%) is from 2 runs."
        >
          <Groups
            unit=" kJ"
            caption="CPU package energy per run (lower is better)"
            series={[
              { name: "boost on", tone: colors.accent },
              { name: "boost off", tone: colors.warn },
            ]}
            groups={[
              { label: "packed ×4", values: [6.12, 5.18] },
              { label: "spread ×4", values: [4.94, 5.99] },
              { label: "spread ×8", values: [7.84, 9.3] },
            ]}
          />
          <Figures
            items={[
              ["+50 to 64%", "longer to run, spread, boost off"],
              ["+19 to 21%", "more package energy (+28 to 29% at the wall)"],
              ["no saving", "from capping an idle CPU (3 readings); restoring took 19 to 22 ms"],
            ]}
          />
        </Panel>

        <Panel
          title="On real traffic, the effect was too noisy"
          question="Does spreading help real CI jobs?"
          outcome={outcomeOf("real")}
          when="the live server, weeks with and without pinning, Nov"
          against="weeks without pinning"
          caveat="Inconclusive: whichever period was busier was slower, so load hid the effect. The controlled test above is the result to trust."
        >
          <Split
            caption="First look: 21 job types"
            parts={[
              { label: "slower with pinning", value: 19, tone: colors.warn },
              { label: "faster", value: 2, tone: colors.accent },
            ]}
          />
          <Split
            caption="Second look, cache on in both: 82 job types"
            parts={[
              { label: "slower", value: 18, tone: colors.warn },
              { label: "faster", value: 64, tone: colors.accent },
            ]}
          />
          <Figures
            items={[
              ["4,221 vs 2,617", "jobs a day in the first look: the pinned weeks were busier"],
              ["2,405 vs 2,918", "in the second: the unpinned weeks were busier"],
            ]}
          />
        </Panel>

        <Panel
          title="Turning off idle rented servers saves energy"
          question="How much energy do idle rented servers waste?"
          outcome={outcomeOf("idle")}
          when="a simulated work week: 1,500 jobs, 3-minute lead time"
          against="keeping the servers on all week"
          caveat="A simulation, not a measurement, and rented servers only: billet cannot put its own server to sleep."
        >
          <Stacks
            unit=" h"
            caption="Server-hours in a week"
            series={[
              { name: "busy", tone: colors.accent },
              { name: "idle", tone: colors.warn },
            ]}
            rows={[
              { label: "never released", values: [41.7, 294.0] },
              { label: "after 1 h idle", values: [41.3, 16.4] },
              { label: "after 20 min", values: [41.3, 9.8] },
              { label: "after 5 min", values: [40.4, 6.9] },
            ]}
          />
          <Figures
            items={[
              ["44.1 → 1.0 kWh", "idle energy a week: 94 to 98% less"],
              ["1m27s → 4m04s", "worst waits (p99): the first jobs each morning wait for a server"],
            ]}
          />
        </Panel>

        <Panel
          title="A smarter queue: mixed results"
          question="Can a smarter queue cut long waits?"
          outcome={outcomeOf("queue")}
          when="a real week of 19,757 jobs replayed through billet's scheduler"
          against="the two existing rules, fair (the default) and fill"
          caveat="A replay, not a live run. Hold is off by default."
        >
          <Groups
            unit=" min"
            caption="Worst wait (p99) by job size, minutes (lower is better)"
            series={[
              { name: "fair (default)", tone: colors.quiet },
              { name: "fill", tone: colors.warn },
              { name: "hold (new)", tone: colors.accent },
            ]}
            groups={[
              { label: "2 vCPU", values: [72.8, 45.7, 11.7] },
              { label: "4 vCPU", values: [35.2, 51.1, 13.1] },
              { label: "8 vCPU", values: [149.6, 56.0, 122.6] },
              { label: "16 vCPU", values: [11.0, 239.0, 103.1] },
            ]}
          />
          <Figures
            items={[
              ["78%", "of 30,253 real jobs ran within 2x of the predicted time"],
              ["1h43m vs 11m", "the largest jobs' worst wait, hold against fair"],
            ]}
          />
        </Panel>

        <Panel
          title="Starting from a snapshot: 8x faster, with a catch"
          question="Can a job start from a saved snapshot instead of booting?"
          outcome={outcomeOf("snapshot")}
          when="20 real GitHub jobs, alternating cold boots and restores"
          against="a normal fresh boot"
          caveat="Measured before each restored VM was made unique (#938), which now adds 2.7 to 9.3 s to a restore; snapshots for real jobs are still in progress (#939). 0.76 s is not today's restore time."
        >
          <Pairs
            rows={[
              { label: "runner ready", before: 6.5, after: 0.76, unit: " s" },
              { label: "GitHub started the job", before: 10, after: 5, unit: " s" },
              { label: "host memory", before: 651, after: 310, unit: " MiB" },
            ]}
          />
          <Figures
            items={[
              ["8.6x", "faster to be ready"],
              ["48%", "of the memory"],
            ]}
          />
        </Panel>
      </View>

      <Text style={styles.foot}>
        The EE 798 study on billet's own fleet, fall 2026: each figure as its experiment measured it, from the project's results and records. The tools comparison
        in the talk was a feature comparison from public docs, not a test, and is not drawn here.
      </Text>
    </>
  );
}

function Chip({ outcome }: { outcome: Outcome }) {
  const t = outcomeTone[outcome];

  return (
    <View style={[styles.chip, { backgroundColor: t.soft }]}>
      <Text style={[styles.chipText, { color: t.tone }]}>{outcome}</Text>
    </View>
  );
}

function Panel({
  title,
  question,
  outcome,
  when,
  against,
  caveat,
  children,
}: {
  title: string;
  question: string;
  outcome: Outcome;
  when: string;
  against: string;
  caveat?: string;
  children: ReactNode;
}) {
  return (
    <View style={styles.panel}>
      <View style={styles.panelHead}>
        <Text style={styles.panelTitle}>{title}</Text>
        <Chip outcome={outcome} />
      </View>
      <Text style={styles.question}>{question}</Text>
      <View style={styles.panelBody}>{children}</View>
      {caveat ? <Text style={styles.caveat}>{caveat}</Text> : null}
      <Text style={styles.meta}>{`${when} · compared to ${against}`}</Text>
    </View>
  );
}

function Figures({ items }: { items: [string, string][] }) {
  return (
    <View style={styles.figures}>
      {items.map(([value, words]) => (
        <View key={value + words} style={styles.figure}>
          <Text style={styles.figureValue}>{value}</Text>
          <Text style={styles.figureWords}>{words}</Text>
        </View>
      ))}
    </View>
  );
}

// fmt is a chart's value as it was measured: a whole number past a hundred, a tenth below.
const fmt = (v: number) => (v >= 100 ? String(Math.round(v * 10) / 10) : String(v));

// Bars is labelled horizontal bars against one maximum.
function Bars({ rows, max, unit, caption }: { rows: { label: string; value: number; tone: string; faint?: boolean }[]; max: number; unit: string; caption: string }) {
  return (
    <View style={styles.chart}>
      <Text style={styles.caption}>{caption}</Text>
      {rows.map((r) => (
        <View key={r.label} style={styles.barRow}>
          <Text style={styles.barLabel}>{r.label}</Text>
          <View style={styles.barTrack}>
            <View style={[styles.barFill, { width: `${(r.value / max) * 100}%`, backgroundColor: r.tone, opacity: r.faint ? 0.5 : 1 }]} />
          </View>
          <Text style={styles.barValue}>{`${fmt(r.value)}${unit}`}</Text>
        </View>
      ))}
    </View>
  );
}

// Groups is each group's series as horizontal bars side by side under it, on one scale.
function Groups({
  groups,
  series,
  unit,
  caption,
}: {
  groups: { label: string; values: number[] }[];
  series: { name: string; tone: string }[];
  unit: string;
  caption: string;
}) {
  const max = Math.max(...groups.flatMap((g) => g.values));

  return (
    <View style={styles.chart}>
      <Text style={styles.caption}>{caption}</Text>
      <Legend series={series} />
      {groups.map((g) => (
        <View key={g.label} style={styles.group}>
          <Text style={styles.groupLabel}>{g.label}</Text>
          {g.values.map((v, i) => (
            <View key={series[i]!.name} style={styles.barRow}>
              <View style={styles.barTrackWide}>
                <View style={[styles.barFill, { width: `${(v / max) * 100}%`, backgroundColor: series[i]!.tone }]} />
              </View>
              <Text style={styles.barValue}>{`${fmt(v)}${unit}`}</Text>
            </View>
          ))}
        </View>
      ))}
    </View>
  );
}

// Stacks is each row's parts end to end on one scale.
function Stacks({
  rows,
  series,
  unit,
  caption,
}: {
  rows: { label: string; values: number[] }[];
  series: { name: string; tone: string }[];
  unit: string;
  caption: string;
}) {
  const max = Math.max(...rows.map((r) => r.values.reduce((a, b) => a + b, 0)));

  return (
    <View style={styles.chart}>
      <Text style={styles.caption}>{caption}</Text>
      <Legend series={series} />
      {rows.map((r) => (
        <View key={r.label} style={styles.barRow}>
          <Text style={styles.barLabel}>{r.label}</Text>
          <View style={[styles.barTrack, styles.stack]}>
            {r.values.map((v, i) => (
              <View key={series[i]!.name} style={[styles.barFill, { width: `${(v / max) * 100}%`, backgroundColor: series[i]!.tone }]} />
            ))}
          </View>
          <Text style={styles.barValue}>{r.values.map((v) => `${fmt(v)}${unit}`).join(" + ")}</Text>
        </View>
      ))}
    </View>
  );
}

// Split is one whole in its parts, each with its count.
function Split({ parts, caption }: { parts: { label: string; value: number; tone: string }[]; caption: string }) {
  const total = parts.reduce((n, p) => n + p.value, 0);

  return (
    <View style={styles.chart}>
      <Text style={styles.caption}>{caption}</Text>
      <View style={[styles.splitTrack]}>
        {parts.map((part) => (
          <View key={part.label} style={StyleSheet.flatten([styles.splitPart, { flex: part.value, backgroundColor: part.tone }])} />
        ))}
      </View>
      <View style={styles.legend}>
        {parts.map((p) => (
          <View key={p.label} style={styles.legendItem}>
            <View style={[styles.swatch, { backgroundColor: p.tone }]} />
            <Text style={styles.legendText}>{`${p.value} ${p.label} (${Math.round((p.value / total) * 100)}%)`}</Text>
          </View>
        ))}
      </View>
    </View>
  );
}

// Pairs is a before and an after for each measure, the after's bar against the before's.
function Pairs({ rows }: { rows: { label: string; before: number; after: number; unit: string }[] }) {
  return (
    <View style={styles.chart}>
      <Legend
        series={[
          { name: "fresh boot", tone: colors.quiet },
          { name: "snapshot", tone: colors.ok },
        ]}
      />
      {rows.map((r) => (
        <View key={r.label} style={styles.group}>
          <Text style={styles.groupLabel}>{r.label}</Text>
          <View style={styles.barRow}>
            <View style={styles.barTrackWide}>
              <View style={[styles.barFill, { width: "100%", backgroundColor: colors.quiet }]} />
            </View>
            <Text style={styles.barValue}>{`${r.before}${r.unit}`}</Text>
          </View>
          <View style={styles.barRow}>
            <View style={styles.barTrackWide}>
              <View style={[styles.barFill, { width: `${(r.after / r.before) * 100}%`, backgroundColor: colors.ok }]} />
            </View>
            <Text style={styles.barValue}>{`${r.after}${r.unit}`}</Text>
          </View>
        </View>
      ))}
    </View>
  );
}

function Legend({ series }: { series: { name: string; tone: string }[] }) {
  return (
    <View style={styles.legend}>
      {series.map((s) => (
        <View key={s.name} style={styles.legendItem}>
          <View style={[styles.swatch, { backgroundColor: s.tone }]} />
          <Text style={styles.legendText}>{s.name}</Text>
        </View>
      ))}
    </View>
  );
}

// RatioChart is each measure as measured over what the job was built to use, against 1.0, Linux
// and the Mac side by side.
function RatioChart() {
  const rows = [
    { label: "CPU", linux: 1.0, mac: 0.987 },
    { label: "Network", linux: 1.052, mac: 1.052 },
    { label: "Disk", linux: 1.011, mac: 1.0 },
  ];
  const lo = 0.9;
  const hi = 1.1;
  const at = (v: number) => `${((v - lo) / (hi - lo)) * 100}%`;

  return (
    <View style={styles.chart}>
      <Text style={styles.caption}>Measured over built-in load (1.000 is exact)</Text>
      <Legend
        series={[
          { name: "Linux", tone: colors.accent },
          { name: "Mac", tone: colors.warn },
        ]}
      />
      {rows.map((r) => (
        <View key={r.label} style={styles.barRow}>
          <Text style={styles.barLabel}>{r.label}</Text>
          <View style={styles.dotTrack}>
            <View style={[styles.exact, { left: at(1) as unknown as number }]} />
            <View style={[styles.dot, { left: at(r.linux) as unknown as number, backgroundColor: colors.accent }]} />
            <View style={[styles.dot, styles.dotLow, { left: at(r.mac) as unknown as number, backgroundColor: colors.warn }]} />
          </View>
          <Text style={styles.barValue}>{`${r.linux.toFixed(3)} · ${r.mac.toFixed(3)}`}</Text>
        </View>
      ))}
    </View>
  );
}

// MarginBar is the Mac's memory error against the margin it had to stay within: a fail.
function MarginBar() {
  return (
    <View style={styles.chart}>
      <Text style={styles.caption}>Mac memory: how far over a 6 GiB load, against the margin allowed</Text>
      <View style={styles.barRow}>
        <Text style={styles.barLabel}>off by</Text>
        <View style={styles.barTrack}>
          <View style={[styles.barFill, { width: `${(527 / 600) * 100}%`, backgroundColor: colors.bad }]} />
          <View style={[styles.exact, { left: `${(371 / 600) * 100}%` as unknown as number }]} />
        </View>
        <Text style={[styles.barValue, { color: colors.bad }]}>527 MiB</Text>
      </View>
      <Text style={styles.small}>Over the 371 MiB margin on all 5 runs: a fail.</Text>
    </View>
  );
}

// WallLine is the fit of the server's wall power to its CPU package's: a straight line.
function WallLine() {
  const w = 320;
  const h = 150;
  const maxX = 250;
  const maxY = 62.3 + 1.256 * maxX;
  const px = (x: number) => (x / maxX) * w;
  const py = (y: number) => h - (y / maxY) * h;

  return (
    <View style={styles.chart}>
      <Text style={styles.caption}>Wall power against CPU package power (W)</Text>
      <View style={styles.plot}>
        <svg width="100%" height={h} viewBox={`0 0 ${w} ${h}`} preserveAspectRatio="none" aria-hidden>
          <line x1={px(0)} y1={py(62.3)} x2={px(maxX)} y2={py(maxY)} vectorEffect="non-scaling-stroke" style={{ stroke: colors.ok, strokeWidth: 2 }} />
          <line x1={0} y1={py(62.3)} x2={w} y2={py(62.3)} vectorEffect="non-scaling-stroke" style={{ stroke: colors.muted, strokeWidth: 1, strokeDasharray: "4 3" }} />
        </svg>
      </View>
      <Text style={styles.small}>wall = 62.3 W + 1.256 × RAPL · r² 0.985 · dashed: the server's draw outside the CPU</Text>
    </View>
  );
}

const styles = StyleSheet.create({
  header: { flexDirection: "row", alignItems: "center", justifyContent: "space-between", gap: space.m, zIndex: 4 },
  titleRow: { flexDirection: "row", alignItems: "center", gap: space.s, zIndex: 3 },
  link: { fontSize: 13, color: colors.accent },
  kicker: { fontSize: 11, fontWeight: "600", color: colors.muted, letterSpacing: 0.4, textTransform: "uppercase", marginBottom: space.xs },
  section: { fontSize: type.lead, fontWeight: "700", color: colors.text, marginTop: space.m },
  glance: { padding: space.m, borderWidth: 1, borderColor: colors.line, borderRadius: radius, backgroundColor: colors.raise, gap: 2 },
  glanceRow: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: space.m, paddingVertical: 6, borderTopWidth: 1, borderTopColor: colors.line },
  glanceBreak: { borderTopColor: colors.lineStrong },
  glanceQ: { flexBasis: 300, flexGrow: 1, fontSize: type.body, color: colors.text },
  glanceLine: { flexBasis: 300, flexGrow: 1, fontSize: 13, color: colors.text2 },
  chip: { width: 170, paddingHorizontal: 8, paddingVertical: 3, borderRadius: 10, alignItems: "center" },
  chipText: { fontSize: 12, fontWeight: "700" },
  grid: { flexDirection: "row", flexWrap: "wrap", gap: space.m },
  panel: { flexGrow: 1, flexBasis: 440, gap: space.s, padding: space.l, borderWidth: 1, borderColor: colors.line, borderRadius: radius, backgroundColor: colors.panel },
  panelHead: { flexDirection: "row", alignItems: "center", justifyContent: "space-between", gap: space.s, flexWrap: "wrap" },
  panelTitle: { flexShrink: 1, fontSize: type.lead, fontWeight: "700", color: colors.text },
  question: { fontSize: 13, color: colors.text2, fontStyle: "italic" },
  panelBody: { gap: space.m, paddingVertical: space.s },
  caveat: { fontSize: type.small, lineHeight: 16, color: colors.warn },
  meta: { fontSize: type.small, color: colors.muted, fontFamily: type.mono },
  figures: { flexDirection: "row", flexWrap: "wrap", gap: space.l },
  figure: { flexBasis: 150, flexGrow: 1, gap: 2 },
  figureValue: { fontSize: 20, fontWeight: "700", color: colors.text, fontFamily: type.mono },
  figureWords: { fontSize: type.small, lineHeight: 16, color: colors.muted },
  chart: { gap: 6 },
  caption: { fontSize: type.small, fontWeight: "600", color: colors.text2 },
  small: { fontSize: type.small, color: colors.muted, fontFamily: type.mono },
  barRow: { flexDirection: "row", alignItems: "center", gap: space.s },
  barLabel: { width: 110, fontSize: type.small, color: colors.text2 },
  barTrack: { flexGrow: 1, flexBasis: 0, height: 12, borderRadius: 3, backgroundColor: colors.line, overflow: "hidden", position: "relative" },
  barTrackWide: { flexGrow: 1, flexBasis: 0, height: 10, borderRadius: 3, backgroundColor: colors.line, overflow: "hidden" },
  stack: { flexDirection: "row" },
  barFill: { height: "100%", borderRadius: 3 },
  barValue: { width: 120, fontSize: type.small, color: colors.text, fontFamily: type.mono, textAlign: "right" },
  group: { gap: 3 },
  groupLabel: { fontSize: type.small, color: colors.text2 },
  splitTrack: { flexDirection: "row", height: 14, borderRadius: 3, overflow: "hidden", gap: 2 },
  splitPart: { height: "100%" },
  legend: { flexDirection: "row", flexWrap: "wrap", gap: space.m },
  legendItem: { flexDirection: "row", alignItems: "center", gap: 4 },
  swatch: { width: 10, height: 8, borderRadius: 2 },
  legendText: { fontSize: type.small, color: colors.muted },
  dotTrack: { flexGrow: 1, flexBasis: 0, height: 16, borderRadius: 3, backgroundColor: colors.line, position: "relative" },
  exact: { position: "absolute", top: 0, bottom: 0, width: 2, backgroundColor: colors.text2 },
  dot: { position: "absolute", top: 1, width: 7, height: 7, borderRadius: 4, marginLeft: -3 },
  dotLow: { top: 8 },
  plot: { borderWidth: 1, borderColor: colors.line, borderRadius: radius, overflow: "hidden", backgroundColor: colors.raise },
  foot: { fontSize: type.small, color: colors.muted, maxWidth: 820, marginTop: space.m },
});
