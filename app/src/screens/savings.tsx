// How billet uses what it measures to save energy and time: each technique the measurement made
// possible, what it decides from which measurements, how it was tested and what it found, with an
// honest status (live, built but off, opt-in, simulated or measured once), and beside it the live
// figures of this deployment that show why it matters. The results are the study's (EE 798, fall
// 2026, billet's own fleet), dated and sourced; the live figures are the API's.
import { Link } from "expo-router";
import { StyleSheet, Text, View } from "react-native";

import type { Api } from "../api/client";
import { grouped } from "../jobs/words";
import { colors, Hint, Loading, Screen, Title } from "../ui/kit";
import { useLoad } from "../ui/load";
import { radius, space, type } from "../ui/theme";
import { kwhWords, type JobEnergy } from "./energy";
import type { JobStats } from "./jobstats";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

// The statuses a technique can have, each said the same way everywhere.
type Status = "live" | "advice" | "off" | "optin" | "replay" | "experiment";

const statusLook: Record<Status, { word: string; tone: string; soft: string }> = {
  live: { word: "Live", tone: colors.ok, soft: colors.okSoft },
  advice: { word: "Built · advice only", tone: colors.ok, soft: colors.okSoft },
  optin: { word: "Built · opt-in", tone: colors.accent, soft: colors.accentSoft },
  off: { word: "Built · off by default", tone: colors.accent, soft: colors.accentSoft },
  replay: { word: "Simulated in replay", tone: colors.warn, soft: colors.warnSoft },
  experiment: { word: "Measured once · not adopted", tone: colors.quiet, soft: colors.quietSoft },
};

interface Technique {
  name: string;
  saves: "energy" | "time" | "energy and time";
  decides: string;
  uses: string;
  tested: string;
  found: string[];
  status: Status;
  how?: string;
}

// techniques are the study's, in the order a job meets them: before it is queued, while it waits,
// as it starts, while it runs, and after.
export const techniques: Technique[] = [
  {
    name: "Right-sizing",
    saves: "energy and time",
    decides: "Whether a job should keep its machine size, take a smaller one or a larger one, and how sure that is.",
    uses: "The CPU its host measured busy at p90 over each run, the memory its own VM reported at p95, over at least 10 runs.",
    tested: "Offline over a week of 7,277 real jobs, each suggestion checked by hand against GitHub's own record of the job.",
    found: ["Matched GitHub on 78 of 78 jobs checked", "30 keep, 7 larger, 6 smaller, 24 too few runs to say", "Jobs use about a third of the CPU they are given"],
    status: "advice",
    how: "billet jobs rightsize, and the Sizing page of billet jobs site",
  },
  {
    name: "Runtime prediction",
    saves: "time",
    decides: "How long a job will take before it starts, from its own history, its matrix siblings, its tier, or a 10-minute default.",
    uses: "Each job's run time over the last 14 days.",
    tested: "Offline over 30,253 real jobs.",
    found: ["78% of predictions within 2x of the real time", "84 to 96% on the 8 and 16 vCPU tiers", "Median error 41 s to 3m13s"],
    status: "live",
    how: "billet jobs runtimes; feeds the hold queue below",
  },
  {
    name: "A smarter queue (hold)",
    saves: "time",
    decides: "Which waiting job gets a machine when one frees up, holding room for a big job about to finish rather than first come, first served.",
    uses: "The runtime predictions and each tier's size.",
    tested: "Replayed through billet's real scheduler with simulated VMs: a made-up mix of 2,000 jobs over 4 seeds, and a real week of 19,757 jobs.",
    found: ["Met its wait target on every made-up seed", "Real week: 2 and 4 vCPU p99 wait about 12 min", "But 16 vCPU p99 wait 1h43m against fair's 11m: mixed"],
    status: "optin",
    how: "the scheduler's admission order, hold (fair is the default)",
  },
  {
    name: "CPU placement",
    saves: "energy",
    decides: "Which of a host's cores each VM gets: packed together on one chiplet (compact), spread out, or left to Linux.",
    uses: "The host's chiplet and hyper-thread layout, and each VM's vCPUs.",
    tested: "Live on a drained host: 112 runs and 736 VMs over two made-up workloads; then two weeks on real CI.",
    found: [
      "Compact used 12 to 13% less CPU energy (6 to 7% at the wall) for 4% more time on a memory workload",
      "But compact made compiles 41 to 43% slower",
      "Spread was steadier, not faster; on real CI the effect was inside the noise",
    ],
    status: "off",
    how: "node.firecracker.cpu_placement",
  },
  {
    name: "Idle power policy",
    saves: "energy",
    decides: "Lower an idle host's CPU clocks and turbo boost, and raise them again before the next job starts.",
    uses: "Whether the node holds any job.",
    tested: "Live on a drained host, repeated rounds against a wall meter.",
    found: ["No measurable saving: the last round within 0.4 W (p 0.51)", "Raising the clocks again took 19 to 22 ms, every time"],
    status: "optin",
    how: "node.power",
  },
  {
    name: "Turbo boost off under load",
    saves: "energy",
    decides: "Whether the CPU may boost its clock while jobs run.",
    uses: "Energy and run time of the same jobs with boost on and off.",
    tested: "Live on a drained host.",
    found: ["Boost off made jobs 50 to 64% slower", "and used 19 to 21% more CPU energy (28 to 29% at the wall)", "So boost stays on"],
    status: "experiment",
  },
  {
    name: "Releasing idle rented servers",
    saves: "energy",
    decides: "Hand a rented server back once it has sat idle past a limit, and rent one ahead of demand.",
    uses: "Each host's idle time and the jobs' arrival pattern, priced at a server's 150 W idle draw.",
    tested: "Replayed through billet's scheduler: a made-up week of 1,500 jobs.",
    found: ["Idle energy down 94 to 98%: 44.1 to 1.0 kWh a week", "p99 wait 1m27s to about 3m30s with a 3-minute rent lead time", "20 minutes idle recommended before release"],
    status: "replay",
    how: "a pool's idle_after, for rented hosts",
  },
  {
    name: "Starting from a snapshot",
    saves: "time",
    decides: "Restore a ready-booted runner from a snapshot instead of booting one cold.",
    uses: "A golden VM image captured after boot.",
    tested: "Live: 20 real 30-second jobs each way.",
    found: ["Ready to register in 0.76 s against 6.5 s: 8x faster", "Started by GitHub in 5 s against 10 s, and 310 against 651 MiB", "The catch: the uniqueness barrier each fork now passes takes 2.7 to 9.3 s"],
    status: "experiment",
    how: "used by workspaces; real CI jobs still boot cold",
  },
];

// checks are how the measurements themselves were proved right before anything was decided from
// them.
const checks: { name: string; found: string; pass: boolean | null }[] = [
  { name: "Known-load jobs on Linux", found: "CPU 1.000, network 1.052, disk 1.011 of what each job was built to use: pass", pass: true },
  { name: "Known-load jobs on the Mac", found: "Memory reads about 527 MiB high, 0 of 5 runs right: a fail, which the Mac's pages say", pass: false },
  { name: "CPU counter against a wall meter", found: "wall = 62.3 W + 1.256 x RAPL, r² 0.985", pass: true },
  { name: "Energy charged to jobs", found: "0.891 of the energy above idle reaches a job; 26 of 40 runs within 0.85 to 1.02", pass: null },
];

export function SavingsScreen({ api, ask }: { api: Api; ask: Ask }) {
  // THE LIVE FIGURES are a week of this deployment's own jobs; a page that cannot read them still
  // says the study.
  const [live] = useLoad(async () => {
    const [stats, energy] = await Promise.all([
      ask(api.GET("/api/v1/jobs/stats", { params: { query: { window: "7d" } } })),
      ask(api.GET("/api/v1/jobs/energy", { params: { query: { window: "7d" } } })),
    ]);
    return { stats, energy };
  }, []);

  return (
    <Screen>
      <View style={styles.header}>
        <View style={styles.titleRow}>
          <Title>Savings</Title>
          <Hint about="this page">
            {
              "What billet does with what it measures: each technique the measurement made possible, what it decides and from which measurements, how it was tested, what it found, and whether it is on. The results are the EE 798 study's, on billet's own fleet in fall 2026; the figures under This deployment are your own jobs' this week."
            }
          </Hint>
        </View>
        <Link href="/energy" style={styles.link}>
          Energy
        </Link>
      </View>

      <Text style={styles.lead}>
        Measuring every job, energy included, is what makes these possible. Eight techniques were built or tested; here is what each one decides, what it found, and
        whether it is switched on.
      </Text>

      {live.state === "loading" ? <Loading /> : null}
      {live.state === "ok" ? <LiveStrip stats={live.value.stats} energy={live.value.energy} /> : null}

      <Text style={styles.section}>Checked first</Text>
      <View style={styles.checks}>
        {checks.map((c) => (
          <View key={c.name} style={styles.check}>
            <Text style={[styles.checkMark, { color: c.pass === null ? colors.text2 : c.pass ? colors.ok : colors.bad }]}>
              {c.pass === null ? "≈" : c.pass ? "✓" : "✗"}
            </Text>
            <View style={styles.checkBody}>
              <Text style={styles.checkName}>{c.name}</Text>
              <Text style={styles.checkFound}>{c.found}</Text>
            </View>
          </View>
        ))}
      </View>

      <Text style={styles.section}>Techniques</Text>
      <View style={styles.cards}>
        {techniques.map((t) => (
          <Card key={t.name} t={t} />
        ))}
      </View>

      <Text style={styles.foot}>
        Results from the EE 798 study on billet's own fleet, fall 2026: Results Data and the progress reports. None of the energy techniques is on by default; each is
        said here as it stands.
      </Text>
    </Screen>
  );
}

function Card({ t }: { t: Technique }) {
  const s = statusLook[t.status];

  return (
    <View style={styles.card}>
      <View style={styles.cardHead}>
        <Text style={styles.cardTitle}>{t.name}</Text>
        <View style={[styles.badge, { backgroundColor: s.soft }]}>
          <Text style={[styles.badgeText, { color: s.tone }]}>{s.word}</Text>
        </View>
      </View>
      <Text style={styles.saves}>{`Saves ${t.saves}`}</Text>
      <Text style={styles.decides}>{t.decides}</Text>
      <View style={styles.facts}>
        <Fact label="Uses">{t.uses}</Fact>
        <Fact label="Tested">{t.tested}</Fact>
      </View>
      <View style={styles.found}>
        {t.found.map((f) => (
          <Text key={f} style={styles.foundText}>{`· ${f}`}</Text>
        ))}
      </View>
      {t.how ? <Text style={styles.how}>{t.how}</Text> : null}
    </View>
  );
}

function Fact({ label, children }: { label: string; children: string }) {
  return (
    <View style={styles.fact}>
      <Text style={styles.factLabel}>{label}</Text>
      <Text style={styles.factText}>{children}</Text>
    </View>
  );
}

// LiveStrip is this deployment's own week, the figures that say why each technique matters here:
// how much of the CPU it was charged its jobs used, and how much energy the hosts drew idle.
export function LiveStrip({ stats, energy }: { stats: JobStats; energy: JobEnergy }) {
  let used = 0;
  let measured = 0;
  let vcpuHours = 0;
  for (const t of (stats.tiers ?? [])) {
    if (t.cpu_used !== null && t.cpu_used !== undefined) {
      used += t.cpu_used * t.cpu_measured;
      measured += t.cpu_measured;
    }
    vcpuHours += t.vcpu_hours ?? 0;
  }
  const share = measured > 0 ? used / measured : null;
  const rapl = (energy.total.sources ?? []).find((s) => s.source === "rapl");

  return (
    <View style={styles.live}>
      <Text style={styles.liveTitle}>This deployment, last 7 days</Text>
      <View style={styles.liveRow}>
        <LiveFigure
          value={share !== null ? `${Math.round(share * 100)}%` : "-"}
          words={share !== null ? `of the CPU its jobs were given was used, over ${grouped(measured)} measured jobs: room right-sizing can give back` : "CPU not measured"}
        />
        <LiveFigure value={`${grouped(vcpuHours, 0)}`} words="vCPU-hours charged to jobs" />
        <LiveFigure value={rapl ? kwhWords(rapl.active_uj) : "-"} words={rapl ? `used by ${grouped(rapl.jobs)} jobs on Linux hosts, by the CPU's counter` : "no CPU counter energy"} />
        <LiveFigure
          value={rapl && rapl.active_uj > 0 ? `${Math.round((rapl.idle_uj / rapl.active_uj) * 100)}%` : "-"}
          words={rapl ? `on top of that, drawn by the hosts while idle (${kwhWords(rapl.idle_uj)}): what idle release and the power policy go after` : ""}
        />
      </View>
    </View>
  );
}

function LiveFigure({ value, words }: { value: string; words: string }) {
  return (
    <View style={styles.liveFigure}>
      <Text style={styles.liveValue}>{value}</Text>
      <Text style={styles.liveWords}>{words}</Text>
    </View>
  );
}

const styles = StyleSheet.create({
  header: { flexDirection: "row", alignItems: "center", justifyContent: "space-between", gap: space.m, zIndex: 4 },
  titleRow: { flexDirection: "row", alignItems: "center", gap: space.s, zIndex: 3 },
  link: { fontSize: 13, color: colors.accent },
  lead: { fontSize: type.lead, lineHeight: 22, color: colors.text2, maxWidth: 820 },
  section: { fontSize: 11, fontWeight: "600", color: colors.muted, letterSpacing: 0.4, textTransform: "uppercase", marginTop: space.s },
  live: { gap: space.s, padding: space.m, borderWidth: 1, borderColor: colors.line, borderRadius: radius, backgroundColor: colors.raise },
  liveTitle: { fontSize: 11, fontWeight: "600", color: colors.muted, letterSpacing: 0.4, textTransform: "uppercase" },
  liveRow: { flexDirection: "row", flexWrap: "wrap", gap: space.l },
  liveFigure: { flexGrow: 1, flexBasis: 180, gap: 2 },
  liveValue: { fontSize: 24, fontWeight: "700", color: colors.text, fontFamily: type.mono },
  liveWords: { fontSize: type.small, lineHeight: 16, color: colors.muted },
  checks: { flexDirection: "row", flexWrap: "wrap", gap: space.m },
  check: { flexGrow: 1, flexBasis: 260, flexDirection: "row", gap: space.s, padding: space.m, borderWidth: 1, borderColor: colors.line, borderRadius: radius },
  checkMark: { fontSize: 18, fontWeight: "700", width: 18 },
  checkBody: { flexShrink: 1, gap: 2 },
  checkName: { fontSize: type.body, fontWeight: "600", color: colors.text },
  checkFound: { fontSize: type.small, lineHeight: 16, color: colors.text2 },
  cards: { flexDirection: "row", flexWrap: "wrap", gap: space.m },
  card: { flexGrow: 1, flexBasis: 360, gap: space.s, padding: space.l, borderWidth: 1, borderColor: colors.line, borderRadius: radius, backgroundColor: colors.panel },
  cardHead: { flexDirection: "row", alignItems: "center", justifyContent: "space-between", gap: space.s },
  cardTitle: { fontSize: type.lead, fontWeight: "700", color: colors.text },
  badge: { paddingHorizontal: 8, paddingVertical: 2, borderRadius: 10 },
  badgeText: { fontSize: 11, fontWeight: "700" },
  saves: { fontSize: 11, fontWeight: "600", color: colors.muted, letterSpacing: 0.4, textTransform: "uppercase" },
  decides: { fontSize: type.body, lineHeight: 20, color: colors.text },
  facts: { gap: space.xs },
  fact: { flexDirection: "row", gap: space.s },
  factLabel: { width: 52, fontSize: type.small, color: colors.muted },
  factText: { flexShrink: 1, fontSize: type.small, lineHeight: 16, color: colors.text2 },
  found: { gap: 2, paddingTop: space.xs, borderTopWidth: 1, borderTopColor: colors.line },
  foundText: { fontSize: 13, lineHeight: 18, color: colors.text, fontFamily: type.mono },
  how: { fontSize: type.small, color: colors.muted, fontFamily: type.mono },
  foot: { fontSize: type.small, color: colors.muted, maxWidth: 820 },
});
