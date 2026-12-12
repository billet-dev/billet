// The deployment's fleet as its viewers see it (#519 phase 5): every host the fleet still expects
// to answer, what the ledger charges each of what it contributes, and each tier's queue. Every
// figure is the ledger's charge, never a reading of a host's load, and a queue the API could not
// read is said so, never drawn as one nobody waits in. Read again every five seconds while shown.
import { StyleSheet, Text, View } from "react-native";

import type { Api } from "../api/client";
import type { components } from "../api/schema";
import { agoWords, bytesWords, grouped } from "../jobs/words";
import { colors, Hint, Loading, Refused, Screen, Title } from "../ui/kit";
import { useLoad } from "../ui/load";
import { usePoll } from "../ui/poll";
import { radius, space, type } from "../ui/theme";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

export type Fleet = components["schemas"]["api.Fleet"];
export type Host = components["schemas"]["api.FleetHost"];
export type Tier = components["schemas"]["api.FleetTier"];
export type Store = components["schemas"]["api.FleetStore"];

// storeWords is a host's cache store in a person's words: in a breaker's terms, closed is in use
// and open is not answering.
export const storeWords: Record<string, { words: string; tone: string }> = {
  closed: { words: "in use", tone: colors.ok },
  probation: { words: "trying again", tone: colors.warn },
  open: { words: "not answering; jobs start cold", tone: colors.bad },
};

// stateWords is a host's state in a person's words, and the tone it is marked in.
const stateWords: Record<string, { words: string; tone: string }> = {
  serving: { words: "serving", tone: colors.ok },
  draining: { words: "draining", tone: colors.warn },
  offline: { words: "offline", tone: colors.bad },
};

// share is part of whole as a percentage for a bar, between 0 and 100; a whole of nothing is none.
export function share(part: number, whole: number): number {
  if (whole <= 0) {
    return 0;
  }

  return Math.max(0, Math.min(100, Math.round((part / whole) * 100)));
}

// totals is what the hosts in contact contribute, what every host is charged (an offline host's
// charge still counts against the ceiling), and how many are in each state.
export function totals(hosts: Host[]) {
  const live = hosts.filter((h) => h.state !== "offline");

  return {
    vcpu: live.reduce((s, h) => s + h.vcpu, 0),
    chargedVcpu: hosts.reduce((s, h) => s + h.charged_vcpu, 0),
    memory: live.reduce((s, h) => s + h.memory_bytes, 0),
    chargedMemory: hosts.reduce((s, h) => s + h.charged_memory_bytes, 0),
    serving: hosts.filter((h) => h.state === "serving").length,
    draining: hosts.filter((h) => h.state === "draining").length,
    offline: hosts.filter((h) => h.state === "offline").length,
  };
}

// waitingWords is a tier's queue in a person's words: nothing waiting, how many wait and since
// when, or that it could not be told.
export function waitingWords(t: Tier, now: Date): string {
  if (t.unread) {
    return "could not tell: its last report could not be read";
  }
  if (t.observed_at === "") {
    return "could not tell: its listener has reported nothing";
  }
  const age = agoWords(t.observed_at, now);
  const reported = age === "" || age === "now" ? "reported just now" : `reported ${age} ago`;
  if (t.waiting === 0) {
    // A SHORTAGE OR A REFUSAL IS SAID WITH NOTHING IN LINE: a tier with no place in the admission
    // order can have work it could not buy room for.
    const held = t.host_shortage ? ", short of a host with room" : t.refusal ? `, last refused: ${t.refusal}` : "";

    return `nothing waiting in line${held}; ${reported}`;
  }
  const since = t.waiting_since ? `, the first for ${agoWords(t.waiting_since, now)}` : "";
  const why = t.host_shortage ? " for a host with room" : t.refusal ? ` (${t.refusal})` : "";

  return `${grouped(t.waiting)} waiting${why}${since}; ${reported}`;
}

// waitingTotal is the jobs waiting across every tier, as a person may read it: unknown when no
// tier's queue is known, at least the known part when only some are, never a partial sum
// written as the whole.
export function waitingTotal(tiers: Tier[]): { value: string; note: string } {
  const known = tiers.filter((x) => !x.unread && x.observed_at !== "");
  const sum = known.reduce((s, x) => s + x.waiting, 0);
  if (tiers.length > 0 && known.length === 0) {
    return { value: "unknown", note: "no tier's queue could be told" };
  }
  if (known.length < tiers.length) {
    return { value: `at least ${grouped(sum)}`, note: `${tiers.length - known.length} of ${tiers.length} tiers' queues could not be told` };
  }

  return { value: grouped(sum), note: "for room, across every tier" };
}

// readWords is when the fleet was read, in a person's words.
export function readWords(readAt: string, now: Date): string {
  const ago = agoWords(readAt, now);

  return ago === "" || ago === "now" ? "Read just now" : `Read ${ago} ago`;
}

function Bar({ part, whole, tone }: { part: number; whole: number; tone: string }) {
  return (
    <View style={styles.track} aria-hidden>
      <View style={[styles.fill, { width: `${share(part, whole)}%`, backgroundColor: tone }]} />
    </View>
  );
}

function Tile({ label, value, note }: { label: string; value: string; note: string }) {
  return (
    <View style={styles.tile}>
      <Text style={styles.tileLabel}>{label}</Text>
      <Text style={styles.tileValue}>{value}</Text>
      <Text style={styles.tileNote}>{note}</Text>
    </View>
  );
}

function HostCard({ host }: { host: Host }) {
  const state = stateWords[host.state] ?? { words: host.state, tone: colors.muted };

  return (
    <View style={styles.card} role="group" aria-label={host.name}>
      <View style={styles.cardHead}>
        <Text style={styles.hostName}>{host.name}</Text>
        <Text style={[styles.state, { color: state.tone }]}>● {state.words}</Text>
      </View>
      <Text style={styles.muted}>{[host.provider, host.site].filter((s) => s !== "").join(" · ")}</Text>
      <View style={styles.measure}>
        <Text style={styles.muted}>vCPU</Text>
        <Text style={styles.figure}>{`${grouped(host.charged_vcpu)} / ${grouped(host.vcpu)}`}</Text>
      </View>
      <Bar part={host.charged_vcpu} whole={host.vcpu} tone={colors.accent} />
      <View style={styles.measure}>
        <Text style={styles.muted}>Memory</Text>
        <Text style={styles.figure}>{`${bytesWords(host.charged_memory_bytes)} / ${bytesWords(host.memory_bytes)}`}</Text>
      </View>
      <Bar part={host.charged_memory_bytes} whole={host.memory_bytes} tone={colors.accent} />
      <Text style={styles.holds}>
        {`${grouped(host.job_leases)} ${host.job_leases === 1 ? "job" : "jobs"} · ${grouped(host.computes)} workspace ${host.computes === 1 ? "compute" : "computes"}`}
        {host.state === "offline" ? " · as last charged; the host is not in contact" : ""}
      </Text>
    </View>
  );
}

export function FleetView({ fleet, now }: { fleet: Fleet; now: Date }) {
  const hosts = fleet.hosts ?? [];
  const tiers = fleet.tiers ?? [];
  const t = totals(hosts);
  const waiting = waitingTotal(tiers);

  return (
    <View style={styles.body}>
      <View style={styles.tiles}>
        <Tile label="vCPU CHARGED" value={`${grouped(t.chargedVcpu)} / ${grouped(t.vcpu)}`} note={`of the hosts in contact · ceiling ${grouped(fleet.max_vcpu)}`} />
        <Tile label="MEMORY CHARGED" value={`${bytesWords(t.chargedMemory)} / ${bytesWords(t.memory)}`} note={`of the hosts in contact · ceiling ${bytesWords(fleet.max_memory_bytes)}`} />
        <Tile label="HOSTS" value={grouped(hosts.length)} note={`${t.serving} serving · ${t.draining} draining · ${t.offline} offline`} />
        <Tile label="JOBS WAITING" value={waiting.value} note={waiting.note} />
      </View>

      <View style={styles.sectionHead}>
        <Text style={styles.section}>Hosts</Text>
        <Hint about="hosts">
          What the ledger charges each host of what it contributes: its jobs' leases and its workspace computes, never a reading of its load. The totals are every host's charge against what the hosts in contact contribute; a lease not yet placed on a host is no host's and is in neither.
        </Hint>
      </View>
      {hosts.length === 0 ? (
        <Text style={styles.muted}>No hosts are in the fleet now.</Text>
      ) : (
        <View style={styles.cards}>
          {hosts.map((h) => (
            <HostCard key={h.name} host={h} />
          ))}
        </View>
      )}

      <Text style={styles.section}>Cache stores</Text>
      {(fleet.stores ?? []).length === 0 ? (
        <Text style={styles.muted}>No host has reported a cache store.</Text>
      ) : (
        <View style={styles.table} role="table">
          {(fleet.stores ?? []).map((s) => {
            const state = storeWords[s.state] ?? { words: s.state, tone: colors.muted };

            return (
              <View key={s.node} style={styles.tableRow} role="row">
                <Text style={styles.tierName} role="rowheader">
                  {s.node}
                </Text>
                <Text style={[styles.tierWaiting, { color: state.tone }]} role="cell">
                  {`${s.store}: ${state.words}${s.failures > 0 ? ` · opened after ${grouped(s.failures)} ${s.failures === 1 ? "failure" : "failures"}` : ""}${s.reason ? ` (${s.reason})` : ""}${s.since ? ` · since ${agoWords(s.since, now)} ago` : ""}${s.live ? "" : ` · last reported ${agoWords(s.reported_at, now)} ago; the host is not in contact`}`}
                </Text>
              </View>
            );
          })}
        </View>
      )}

      <Text style={styles.section}>Queues</Text>
      <View style={styles.table} role="table">
        {tiers.map((x) => (
          <View key={x.tier} style={styles.tableRow} role="row">
            <Text style={styles.tierName} role="rowheader">
              {x.tier}
            </Text>
            <Text style={[styles.tierWaiting, x.unread || x.observed_at === "" ? { color: colors.warn } : x.waiting > 0 ? { color: colors.text } : null]} role="cell">
              {waitingWords(x, now)}
            </Text>
          </View>
        ))}
      </View>
      <Text style={styles.muted}>{`${readWords(fleet.read_at, now)}; read again every five seconds.`}</Text>
    </View>
  );
}

export function FleetScreen({ api, ask, now = () => new Date() }: { api: Api; ask: Ask; now?: () => Date }) {
  const [fleet, reload, refresh] = useLoad(() => ask(api.GET("/api/v1/fleet")));
  // A REFUSAL OF WHO THE READER IS ENDS WHAT WAS SHOWN: a viewer the deployment stopped naming,
  // a session that ended, or one whose ownership GitHub could not answer, is shown the refusal,
  // never the fleet as it last was.
  const withdrawn =
    fleet.state === "ok" && fleet.stale !== undefined && (fleet.stale.status === 401 || fleet.stale.status === 403 || fleet.stale.code === "access_untold");
  usePoll(fleet.state === "ok" && !withdrawn, refresh);

  return (
    <Screen>
      <Title>Capacity</Title>
      {fleet.state === "loading" ? <Loading /> : null}
      {fleet.state === "refused" ? <Refused refusal={fleet.refusal} retry={reload} /> : null}
      {withdrawn && fleet.state === "ok" && fleet.stale ? <Refused refusal={fleet.stale} retry={reload} /> : null}
      {fleet.state === "ok" && !withdrawn ? (
        <>
          {fleet.stale ? <Text style={styles.stale}>{`The last read failed (${fleet.stale.message}); this is the fleet as it was ${readWords(fleet.value.read_at, now()).replace("Read ", "")}.`}</Text> : null}
          <FleetView fleet={fleet.value} now={now()} />
        </>
      ) : null}
    </Screen>
  );
}

const styles = StyleSheet.create({
  body: { gap: space.l },
  tiles: { flexDirection: "row", flexWrap: "wrap", gap: space.m },
  tile: {
    flexGrow: 1,
    flexBasis: 180,
    padding: space.m,
    borderRadius: radius,
    borderWidth: 1,
    borderColor: colors.line,
    backgroundColor: colors.panel,
    gap: 4,
  },
  tileLabel: { fontSize: type.small, color: colors.muted, letterSpacing: 0.6 },
  tileValue: { fontSize: type.title, fontFamily: type.mono, color: colors.text },
  tileNote: { fontSize: type.small, color: colors.muted },
  sectionHead: { flexDirection: "row", alignItems: "center", gap: space.s },
  section: { fontSize: type.lead, fontWeight: "600", color: colors.text },
  cards: { flexDirection: "row", flexWrap: "wrap", gap: space.m },
  card: {
    flexGrow: 1,
    flexBasis: 320,
    padding: space.m,
    borderRadius: radius,
    borderWidth: 1,
    borderColor: colors.line,
    backgroundColor: colors.panel,
    gap: 6,
  },
  cardHead: { flexDirection: "row", justifyContent: "space-between", alignItems: "center" },
  hostName: { fontSize: type.body, fontFamily: type.mono, color: colors.text, fontWeight: "600" },
  state: { fontSize: type.small },
  measure: { flexDirection: "row", justifyContent: "space-between" },
  figure: { fontSize: type.body, fontFamily: type.mono, color: colors.text },
  track: { height: 6, borderRadius: 3, backgroundColor: colors.line, overflow: "hidden" },
  fill: { height: "100%", borderRadius: 3 },
  holds: { fontSize: type.small, color: colors.muted },
  muted: { fontSize: type.small, color: colors.muted },
  table: { borderWidth: 1, borderColor: colors.line, borderRadius: radius, overflow: "hidden" },
  tableRow: {
    flexDirection: "row",
    gap: space.m,
    paddingVertical: space.s,
    paddingHorizontal: space.m,
    borderBottomWidth: 1,
    borderBottomColor: colors.line,
  },
  tierName: { fontSize: type.body, fontFamily: type.mono, color: colors.text, flexBasis: 260, flexShrink: 0 },
  tierWaiting: { fontSize: type.body, color: colors.muted, flex: 1 },
  stale: { fontSize: type.small, color: colors.warn },
});
