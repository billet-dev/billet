// One job's network as its host saw it (#519): each destination its connection tracker totalled,
// the names the guest's resolver answered for each address (the guest's, said as such on the row),
// how many connections went unanswered or answered slowly where the host counted that, and when the
// connections to it opened across the job, on the same axis as the steps its VM reported. What a
// listed tier's firewall and resolver refused is said whatever the host totalled. A host that did
// not total the job's traffic by destination is said as one that did not, never as nothing sent.
import { useState } from "react";
import { StyleSheet, Text, View } from "react-native";

import { barsOf, floorBytes, networkOf, replyWords, shownRows, type DestinationRow, type Direction } from "../jobs/network";
import { stripOf } from "../jobs/strip";
import { bytesWords, grouped, type JobRecord, when } from "../jobs/words";
import { Body, Chips, colors, Hint, ToolbarField } from "../ui/kit";
import { StepStrip } from "../ui/strip";
import { radius, space, type } from "../ui/theme";

const directions = [
  { value: "received", title: "Received" },
  { value: "sent", title: "Sent" },
] as const;

// Axis is the stretch of time the bars and the steps are drawn across, on the host's clock.
export interface Axis {
  from: number;
  to: number;
}

// axisOf is the time the job's host measured it, from its series' first sample to its last, or,
// without a series, from the job's start to its lease's end; null where neither is recorded, since
// a time taken from the reader's clock would move every bar each time the page is read.
export function axisOf(rec: JobRecord): Axis | null {
  const span = (a: string | undefined, b: string | undefined): Axis | null => {
    const from = Date.parse(a ?? "");
    const to = Date.parse(b ?? "");

    return Number.isNaN(from) || Number.isNaN(to) || !(to > from) ? null : { from, to };
  };

  return span(rec.usage?.series?.first, rec.usage?.series?.last) ?? span(rec.started_at, rec.finished_at);
}

export function JobNetworkView({ rec }: { rec: JobRecord }) {
  const [search, setSearch] = useState("");
  const [typed, setTyped] = useState("");
  const [direction, setDirection] = useState<Direction>("received");
  const net = networkOf(rec);
  const ended = rec.result !== "" || rec.conclusion !== "";

  return (
    <View style={styles.box}>
      <EgressView rec={rec} />
      {net.state === "none" ? (
        <Body muted>{ended ? "No usage report was recorded for this job, so there is no traffic by destination to show." : "Its traffic by destination comes with its host's usage report, when the job ends."}</Body>
      ) : null}
      {net.state === "retired" ? <Body muted>{`This job's detail was retired at ${when(net.at)}, past the deployment's retention; any traffic by destination is no longer kept.`}</Body> : null}
      {net.state === "unmeasured" ? (
        <Body muted>
          Its host did not total this job's traffic by destination: flow totals off on its node, a backend other than Firecracker, or flows it could not follow. That says nothing of what it sent.
        </Body>
      ) : null}
      {net.state === "measured" ? (
        <Destinations
          rows={net.rows}
          other={net.other}
          incomplete={net.incomplete}
          bucketSeconds={net.bucketSeconds}
          axis={axisOf(rec)}
          steps={rec.guest?.report?.steps ?? []}
          dropped={rec.guest?.report?.dropped.steps ?? 0}
          search={search}
          typed={typed}
          setTyped={setTyped}
          apply={() => setSearch(typed)}
          direction={direction}
          setDirection={setDirection}
        />
      ) : null}
    </View>
  );
}

function Destinations({
  rows: all,
  other,
  incomplete,
  bucketSeconds,
  axis,
  steps,
  dropped,
  search,
  typed,
  setTyped,
  apply,
  direction,
  setDirection,
}: {
  rows: DestinationRow[];
  other: DestinationRow | null;
  incomplete: boolean;
  bucketSeconds: number;
  axis: Axis | null;
  steps: { name: string; at_s: number }[];
  dropped: number;
  search: string;
  typed: string;
  setTyped: (v: string) => void;
  apply: () => void;
  direction: Direction;
  setDirection: (d: Direction) => void;
}) {
  const rows = shownRows(all, search, direction);
  const total = (k: Direction) => all.reduce((n, r) => n + r[k], 0) + (other?.[k] ?? 0);
  const amount = (n: number) => (incomplete ? `at least ${floorBytes(n)}` : bytesWords(n));
  const named = `${grouped(all.length)} named ${all.length === 1 ? "destination" : "destinations"}${other ? ", and other traffic" : ""}`;
  // THE BARS ARE DRAWN ONLY WHERE THERE IS AN AXIS AND THE HOST SPLIT THE TRAFFIC BY WHEN IT OPENED.
  const timed = axis !== null && bucketSeconds > 0;

  return (
    <>
      <View style={styles.summary}>
        <Text style={styles.summaryText}>{`${named}  ·  ${amount(total("received"))} received  ·  ${amount(total("sent"))} sent`}</Text>
        <Hint about="this table">
          {"Each address the job's connections went to, as its host's connection tracker totalled them. The names under an address are what the guest's resolver answered for it, which the guest chose. Each row's bars are the bytes of the connections that opened in each stretch of the job, counted where they opened, not when their bytes moved."}
        </Hint>
      </View>
      {incomplete ? <Body muted>Its host may have missed some connections, so the byte and connection totals are lower bounds, and the unanswered counts are what it observed.</Body> : null}
      {!timed ? (
        <Body muted>{bucketSeconds > 0 ? "The time its host measured the job is not recorded, so when its connections opened is not drawn." : "When its connections opened was not recorded by its host."}</Body>
      ) : null}
      <View style={styles.toolbar}>
        <ToolbarField label="Search destinations" value={typed} onChange={setTyped} onApply={apply} placeholder="Address or name" width={220} />
        <Chips label="Bytes" options={directions} chosen={direction} onChoose={(v) => setDirection(v as Direction)} />
      </View>
      {timed && steps.length > 0 ? (
        <View style={styles.line}>
          <View style={styles.left} />
          <View style={styles.right}>
            <StepStrip strip={stripOf(steps, axis.from, axis.to, dropped)} label="Its steps, by its VM's clock" />
          </View>
        </View>
      ) : null}
      {rows.length === 0 ? <Body muted>{search ? "No destination matches." : "Its host saw no connection to name."}</Body> : null}
      <View role="list" aria-label="Destinations">
        {rows.map((r) => (
          <DestinationView key={r.addr} row={r} direction={direction} bucketSeconds={bucketSeconds} axis={timed ? axis : null} />
        ))}
        {other && search.trim() === "" ? <DestinationView row={{ ...other, addr: "Every other destination" }} direction={direction} bucketSeconds={bucketSeconds} axis={timed ? axis : null} /> : null}
      </View>
    </>
  );
}

// countFacts is a row's counts: its connections, how many went unanswered where counted (none
// included), and how many of its timed first replies were slow and the slowest, where timed.
export function countFacts(row: DestinationRow): string[] {
  const out = [`${grouped(row.connections)} ${row.connections === 1 ? "connection" : "connections"}`];
  if (row.unanswered !== null) {
    out.push(`${grouped(row.unanswered)} unanswered`);
  }
  if (row.timed !== null && row.timed > 0) {
    const slowest = row.slowestMs !== null ? `, the slowest ${replyWords(row.slowestMs)}` : "";
    out.push(`${grouped(row.slow ?? 0)} of ${grouped(row.timed)} timed first replies slow${slowest}`);
  }

  return out;
}

function DestinationView({ row, direction, bucketSeconds, axis }: { row: DestinationRow; direction: Direction; bucketSeconds: number; axis: Axis | null }) {
  const bars = axis ? barsOf(row.openings, direction, bucketSeconds, axis.from, axis.to) : [];

  return (
    <View role="listitem" aria-label={row.addr} style={styles.line}>
      <View style={[styles.left, styles.who]}>
        <Text style={styles.addr}>{row.addr}</Text>
        {row.names.length > 0 ? (
          <Text style={styles.names} numberOfLines={2}>
            {`the guest's resolver answered for ${row.names.join(", ")}`}
          </Text>
        ) : null}
        <Text style={styles.facts}>{countFacts(row).join("  ·  ")}</Text>
        <Text style={styles.facts}>{`${bytesWords(row.received)} in  ·  ${bytesWords(row.sent)} out`}</Text>
      </View>
      <View style={styles.right}>
        {axis ? (
          <View style={styles.spark} data-part="openings">
            {bars.map((b, i) => (
              <View key={i} style={[styles.bar, { left: `${b.from * 100}%`, width: `${(b.to - b.from) * 100}%`, height: `${b.height * 100}%` }]} />
            ))}
          </View>
        ) : null}
      </View>
    </View>
  );
}

// EgressView is what a listed tier's firewall and resolver refused the job, said only for a tier
// with a list, whose packets were judged, and whether or not its host totalled its traffic.
function EgressView({ rec }: { rec: JobRecord }) {
  const e = rec.egress;
  if (!e || !e.listed) {
    return null;
  }
  const atLeast = e.incomplete ? "at least " : "";
  const refused = (e.refused_names ?? []).slice(0, 5).map((r) => `${r.name} (${grouped(r.count)})`);

  return (
    <View style={styles.egress}>
      <Text style={styles.figure}>
        {`Its tier lists the hosts it may reach: ${atLeast}${grouped(e.refused_queries)} of ${grouped(e.queries)} lookups refused, and ${atLeast}${grouped(e.denied_packets)} IPv4 and ${grouped(e.ipv6_packets)} IPv6 packets refused.`}
      </Text>
      {refused.length > 0 ? <Text style={styles.names}>{`Names refused, as the guest asked for them: ${refused.join(", ")}`}</Text> : null}
    </View>
  );
}

// THE LEFT COLUMN IS A SHARE OF THE WIDTH, the same on every line, so the steps and every row's bars
// are drawn across one axis at any width.
const styles = StyleSheet.create({
  box: { gap: space.m },
  summary: { flexDirection: "row", alignItems: "center", gap: space.s, zIndex: 2 },
  summaryText: { fontSize: type.small, color: colors.muted, fontFamily: type.mono },
  toolbar: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: space.m },
  line: { flexDirection: "row", alignItems: "center", paddingVertical: space.s, borderBottomWidth: 1, borderBottomColor: colors.line },
  left: { width: "40%", paddingRight: space.m },
  right: { width: "60%" },
  who: { gap: 2 },
  addr: { fontSize: type.body, color: colors.text, fontFamily: type.mono },
  names: { fontSize: type.small, color: colors.text2 },
  facts: { fontSize: type.small, color: colors.muted },
  figure: { fontSize: type.small, color: colors.text2 },
  spark: { position: "relative", height: 28, borderWidth: 1, borderColor: colors.line, borderRadius: radius, backgroundColor: colors.raise, overflow: "hidden" },
  bar: { position: "absolute", bottom: 0, minWidth: 1, minHeight: 1, backgroundColor: colors.accent },
  egress: { gap: space.xs },
});
