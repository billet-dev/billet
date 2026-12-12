// One job's network as its host saw it (#519): each destination its connection tracker totalled,
// the names each address answered for (the guest's, said as such), how many connections went
// unanswered or answered slowly where the host counted that, and when the connections to it
// opened across the job, under the steps its VM reported. A host that did not total the job's
// traffic by destination is said as one that did not, never as a job that sent nothing.
import { useState } from "react";
import { StyleSheet, Text, View } from "react-native";

import { barsOf, networkOf, shownRows, type DestinationRow, type Direction } from "../jobs/network";
import { stripOf } from "../jobs/strip";
import { bytesWords, durationWords, grouped, type JobRecord, when } from "../jobs/words";
import { Body, Chips, colors, Hint, ToolbarField } from "../ui/kit";
import { StepStrip } from "../ui/strip";
import { radius, space, type } from "../ui/theme";

const directions = [
  { value: "received", title: "Received" },
  { value: "sent", title: "Sent" },
] as const;

// axisOf is the job's time on its host's clock, from its start to its end, or to now while it
// runs; null without a start.
export function axisOf(rec: JobRecord, now: number): { from: number; to: number } | null {
  const from = Date.parse(rec.started_at);
  if (Number.isNaN(from)) {
    return null;
  }
  const end = Date.parse(rec.finished_at);

  return { from, to: Number.isNaN(end) ? now : end };
}

export function JobNetworkView({ rec, now = Date.now() }: { rec: JobRecord; now?: number }) {
  const [search, setSearch] = useState("");
  const [typed, setTyped] = useState("");
  const [direction, setDirection] = useState<Direction>("received");
  const net = networkOf(rec);

  switch (net.state) {
    case "none":
      return <Body muted>Its host recorded no usage for this job yet; its traffic comes with that report, when the job ends.</Body>;
    case "retired":
      return <Body muted>{`Its traffic by destination was deleted at ${when(net.at)}, past the deployment's retention.`}</Body>;
    case "unmeasured":
      return (
        <Body muted>
          Its host did not total this job's traffic by destination: flow totals off on its node, a backend other than Firecracker, or flows it could not follow. That says nothing of what it sent.
        </Body>
      );
    case "measured":
      break;
  }
  const axis = axisOf(rec, now);
  const steps = rec.guest?.report?.steps ?? [];
  const rows = shownRows(net.rows, search, direction);
  const total = (k: Direction) => net.rows.reduce((n, r) => n + r[k], 0) + (net.other?.[k] ?? 0);
  const lower = net.incomplete ? "at least " : "";

  return (
    <View style={styles.box}>
      <View style={styles.summary}>
        <Text style={styles.summaryText}>
          {`${grouped(net.rows.length)} ${net.rows.length === 1 ? "destination" : "destinations"}  ·  ${lower}${bytesWords(total("received"))} received  ·  ${lower}${bytesWords(total("sent"))} sent`}
        </Text>
        <Hint about="this table">
          {"Each address the job's connections went to, as its host's connection tracker totalled them. The names beside an address are what the guest's resolver answered for it, which the guest chose. Each row's bars are the bytes of the connections that opened in each stretch of the job, counted where they opened, not when their bytes moved."}
        </Hint>
      </View>
      {net.incomplete ? <Body muted>Its host may have missed some connections, so every figure here is a lower bound.</Body> : null}
      <EgressView rec={rec} />
      <View style={styles.toolbar}>
        <ToolbarField label="Search destinations" value={typed} onChange={setTyped} onApply={() => setSearch(typed)} placeholder="Address or name" width={220} />
        <Chips label="Bytes" options={directions} chosen={direction} onChoose={(v) => setDirection(v as Direction)} />
      </View>
      {axis && steps.length > 0 ? <StepStrip strip={stripOf(steps, axis.from, axis.to)} label="Its steps, by its VM's clock" /> : null}
      {rows.length === 0 ? <Body muted>{search ? "No destination matches." : "Its host saw no connection to name."}</Body> : null}
      <View role="list" aria-label="Destinations" style={styles.rows}>
        {rows.map((r) => (
          <DestinationView key={r.addr} row={r} direction={direction} bucketSeconds={net.bucketSeconds} axis={axis} />
        ))}
        {net.other && search.trim() === "" ? (
          <DestinationView row={{ ...net.other, addr: "Every other destination" }} direction={direction} bucketSeconds={net.bucketSeconds} axis={axis} />
        ) : null}
      </View>
    </View>
  );
}

function DestinationView({ row, direction, bucketSeconds, axis }: { row: DestinationRow; direction: Direction; bucketSeconds: number; axis: { from: number; to: number } | null }) {
  const bars = axis ? barsOf(row.openings, direction, bucketSeconds, axis.from, axis.to) : [];
  const facts = [
    `${grouped(row.connections)} ${row.connections === 1 ? "connection" : "connections"}`,
    ...(row.unanswered !== null && row.unanswered > 0 ? [`${grouped(row.unanswered)} unanswered`] : []),
    ...(row.slow !== null && row.slow > 0 ? [`${grouped(row.slow)} slow to answer`] : []),
    ...(row.slowestMs !== null ? [`slowest first reply ${durationWords(row.slowestMs)}`] : []),
  ];

  return (
    <View role="listitem" aria-label={row.addr} style={styles.row}>
      <View style={styles.who}>
        <Text style={styles.addr}>{row.addr}</Text>
        {row.names.length > 0 ? (
          <Text style={styles.names} numberOfLines={2}>
            {`answered for ${row.names.join(", ")}`}
          </Text>
        ) : null}
        <Text style={styles.facts}>{facts.join("  ·  ")}</Text>
      </View>
      <View style={styles.bytes}>
        <Text style={styles.figure}>{`${bytesWords(row.received)} in`}</Text>
        <Text style={styles.figure}>{`${bytesWords(row.sent)} out`}</Text>
      </View>
      <View style={styles.spark} data-part="openings">
        {bars.map((b, i) => (
          <View key={i} style={[styles.bar, { left: `${b.from * 100}%`, width: `${Math.max(0.5, (b.to - b.from) * 100)}%`, height: `${Math.max(8, b.height * 100)}%` }]} />
        ))}
      </View>
    </View>
  );
}

// EgressView is what a listed tier's firewall and resolver refused the job, said only for a tier
// with a list, whose packets were judged.
function EgressView({ rec }: { rec: JobRecord }) {
  const e = rec.egress;
  if (!e || !e.listed) {
    return null;
  }
  const refused = (e.refused_names ?? []).slice(0, 5).map((r) => `${r.name} (${grouped(r.count)})`);

  return (
    <View style={styles.egress}>
      <Text style={styles.figure}>
        {`Its tier lists the hosts it may reach: ${grouped(e.refused_queries)} of ${grouped(e.queries)} lookups refused, ${grouped(e.denied_packets)} packets refused${e.incomplete ? ", at least" : ""}.`}
      </Text>
      {refused.length > 0 ? <Text style={styles.names}>{`Names refused, as the guest asked for them: ${refused.join(", ")}`}</Text> : null}
    </View>
  );
}

const styles = StyleSheet.create({
  box: { gap: space.m },
  summary: { flexDirection: "row", alignItems: "center", gap: space.s, zIndex: 2 },
  summaryText: { fontSize: type.small, color: colors.muted, fontFamily: type.mono },
  toolbar: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: space.m },
  rows: { gap: 0 },
  row: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: space.m, paddingVertical: space.s, borderBottomWidth: 1, borderBottomColor: colors.line },
  who: { flexGrow: 1, flexBasis: 240, gap: 2 },
  addr: { fontSize: type.body, color: colors.text, fontFamily: type.mono },
  names: { fontSize: type.small, color: colors.text2 },
  facts: { fontSize: type.small, color: colors.muted },
  bytes: { width: 110, alignItems: "flex-end" },
  figure: { fontSize: type.small, color: colors.text2 },
  spark: { position: "relative", flexGrow: 2, flexBasis: 240, height: 28, borderWidth: 1, borderColor: colors.line, borderRadius: radius, backgroundColor: colors.raise, overflow: "hidden" },
  bar: { position: "absolute", bottom: 0, backgroundColor: colors.accent },
  egress: { gap: space.xs },
});
