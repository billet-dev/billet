// A tier recommended for each job a person may see, from what its runs measurably used, as `billet
// jobs rightsize` decides it (#519 phase 5): smaller, larger or keep, with the figures it rests on and
// how many runs; none for a job with too few measured runs, never a guess. The thresholds are the
// report's own, said in a hint.
import { useState } from "react";
import { StyleSheet, Text, View } from "react-native";

import type { Api } from "../api/client";
import type { components } from "../api/schema";
import { grouped } from "../jobs/words";
import { Chips, colors, Hint, Loading, Refused, Screen, Title } from "../ui/kit";
import { useLoad } from "../ui/load";
import { radius, space, type } from "../ui/theme";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

export type RightsizeReport = components["schemas"]["api.RightsizeReport"];
export type RightsizeJob = components["schemas"]["api.RightsizeJob"];

const windowChoices = (["7d", "30d"] as const).map((w) => ({ value: w, title: w }));

// recommendationWords is a recommendation in a person's words, and the tone it is marked in.
export function recommendationWords(j: RightsizeJob): { words: string; tone: string } {
  switch (j.recommendation) {
    case "smaller":
      return { words: j.recommended_tier ? `smaller: ${j.recommended_tier}` : "smaller", tone: colors.ok };
    case "larger":
      return { words: j.recommended_tier ? `larger: ${j.recommended_tier}` : "larger; no tier named", tone: colors.warn };
    case "keep":
      return { words: "keep", tone: colors.muted };
    default:
      return { words: "no recommendation", tone: colors.muted };
  }
}

// share words a fraction as a percentage, or not measured: a figure with nothing behind it is never
// a zero.
export function share(v: number | null | undefined): string {
  return v === null || v === undefined ? "not measured" : `${Math.round(v * 100)}%`;
}

// memoryWords is the memory a recommendation rests on, by the source it names, each figure over its
// own runs; with no source named, each that was measured.
function memoryWords(j: RightsizeJob): string {
  const guest = `memory ${share(j.guest_p95)} (the VM's word, ${grouped(j.guest_runs)} runs)`;
  const host = `memory ${share(j.host_p95)} (host peak, ${grouped(j.host_runs)} runs)`;
  if (j.memory_source === "guest") {
    return guest;
  }
  if (j.memory_source === "host") {
    return host;
  }
  const measured = [j.guest_p95 !== null && j.guest_p95 !== undefined ? guest : "", j.host_p95 !== null && j.host_p95 !== undefined ? host : ""].filter((x) => x !== "");

  return measured.length === 0 ? "memory not measured" : measured.join(" · ");
}

// figuresWords is what a recommendation rests on: CPU busy at p90, memory at p95 by whose word,
// OOM kills where a host counted them, and the runs it is over.
export function figuresWords(j: RightsizeJob): string {
  const runs = `${grouped(j.samples)} measured ${j.samples === 1 ? "run" : "runs"}${j.not_measured > 0 ? `, ${grouped(j.not_measured)} not measured` : ""}`;
  const kills = j.oom_kills !== null && j.oom_kills !== undefined && j.oom_kills > 0 ? ` · ${grouped(j.oom_kills)} OOM killed` : "";

  return `CPU ${share(j.busy_p90)} · ${memoryWords(j)}${kills} · ${runs}`;
}

export function SizingView({ report }: { report: RightsizeReport }) {
  const jobs = report.jobs ?? [];
  // A MOVE IS ONE WITH A TIER TO MOVE TO; one the report names none for says why in its reason.
  const moves = jobs.filter((j) => (j.recommendation === "smaller" || j.recommendation === "larger") && j.recommended_tier !== "");

  return (
    <View style={styles.body}>
      <View style={styles.head}>
        <Text style={styles.muted}>
          {`${grouped(jobs.length)} jobs · ${grouped(moves.length)} to move${report.partial ? " · the jobs you may see in the window are more than one read takes, so their oldest are left out" : ""}`}
        </Text>
        <Hint about="how a recommendation is made">{`${report.thresholds} ${report.covers}`}</Hint>
      </View>
      {jobs.length === 0 ? (
        <Text style={styles.muted}>No job you may see started in this window.</Text>
      ) : (
        <View style={styles.table} role="table">
          {jobs.map((j) => {
            const rec = recommendationWords(j);

            return (
              <View key={`${j.repository} ${j.workflow} ${j.job}`} style={styles.row} role="row">
                <View style={styles.name}>
                  <Text style={styles.job} role="rowheader">
                    {j.job}
                  </Text>
                  <Text style={styles.muted}>{`${j.repository} · ${j.workflow.split("/").pop() ?? j.workflow}`}</Text>
                </View>
                <Text style={styles.tier} role="cell">
                  {j.tier}
                </Text>
                <View style={styles.rec} role="cell">
                  <Text style={[styles.recText, { color: rec.tone }]}>{rec.words}</Text>
                  <Text style={styles.muted}>{j.confidence ? `${j.confidence} confidence · ${j.reason}` : j.reason}</Text>
                </View>
                <Text style={styles.figures} role="cell">
                  {figuresWords(j)}
                </Text>
              </View>
            );
          })}
        </View>
      )}
    </View>
  );
}

export function SizingScreen({ api, ask }: { api: Api; ask: Ask }) {
  const [window, setWindow] = useState("7d");
  const [report, reload] = useLoad(() => ask(api.GET("/api/v1/jobs/rightsize", { params: { query: { window } } })), [window]);

  return (
    <Screen>
      <Title>Sizing</Title>
      <Chips label="Window" options={windowChoices} chosen={window} onChoose={setWindow} />
      {report.state === "loading" ? <Loading /> : null}
      {report.state === "refused" ? <Refused refusal={report.refusal} retry={reload} /> : null}
      {report.state === "ok" ? <SizingView report={report.value} /> : null}
    </Screen>
  );
}

const styles = StyleSheet.create({
  body: { gap: space.l },
  head: { flexDirection: "row", alignItems: "center", gap: space.s, flexWrap: "wrap" },
  table: { borderWidth: 1, borderColor: colors.line, borderRadius: radius, overflow: "hidden" },
  row: {
    flexDirection: "row",
    flexWrap: "wrap",
    gap: space.m,
    paddingVertical: space.s,
    paddingHorizontal: space.m,
    borderBottomWidth: 1,
    borderBottomColor: colors.line,
  },
  name: { flexBasis: 260, flexGrow: 1, gap: 2 },
  job: { fontSize: type.body, color: colors.text, fontWeight: "600" },
  tier: { fontSize: type.body, fontFamily: type.mono, color: colors.text, flexBasis: 160 },
  rec: { flexBasis: 220, gap: 2 },
  recText: { fontSize: type.body, fontWeight: "600" },
  figures: { fontSize: type.small, color: colors.muted, flexBasis: 300, flexGrow: 1 },
  muted: { fontSize: type.small, color: colors.muted },
});
