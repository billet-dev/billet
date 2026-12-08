// How long the jobs a person may see waited and ran, tier by tier, and the workflows that ran
// longest, as the API counts them over the jobs that started in a window. Every figure is the
// API's: this screen shows them, links each percentile to the job that holds it, and says a
// figure the API could not measure as not measured, never as zero.
import { Link } from "expo-router";
import { useState } from "react";
import { StyleSheet, Text, View } from "react-native";

import type { Api } from "../api/client";
import type { components } from "../api/schema";
import { durationWords } from "../jobs/words";
import { RangeBar, RangeKey, rangeTop, type Range } from "../ui/charts";
import { Body, Button, Choice, colors, Heading, Input, Loading, Refused, Row, Screen, Title } from "../ui/kit";
import { useLoad } from "../ui/load";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

export type JobStats = components["schemas"]["api.JobStats"];
type Percentiles = components["schemas"]["api.Percentiles"];
type TierStats = components["schemas"]["api.TierStats"];

// The windows the API takes, in its own words.
export const statsWindows = ["24h", "7d", "30d"] as const;

export interface Asked {
  window: string;
  repository: string;
  tier: string;
}

export function JobStatsScreen({ api, ask }: { api: Api; ask: Ask }) {
  const [draft, setDraft] = useState<Asked>({ window: "7d", repository: "", tier: "" });
  const [asked, setAsked] = useState<Asked>(draft);

  // THE FIGURES CARRY WHAT THEY WERE ASKED FOR, so the line saying what they are over is never
  // the next ask's while their own are still shown.
  const [stats, reload] = useLoad(async () => {
    const value = await ask(
      api.GET("/api/v1/jobs/stats", {
        params: {
          query: {
            window: asked.window,
            ...(asked.repository ? { repository: asked.repository } : {}),
            ...(asked.tier ? { tier: asked.tier } : {}),
          },
        },
      }),
    );

    return { asked, value };
  }, [asked]);

  return (
    <Screen>
      <Title>Job statistics</Title>
      <Choice
        label="Jobs that started in the last"
        options={statsWindows}
        chosen={[draft.window]}
        onChoose={(window) => setDraft({ ...draft, window })}
      />
      <Input label="Repository" value={draft.repository} onChange={(v) => setDraft({ ...draft, repository: v })} placeholder="owner/name" />
      <Input label="Tier" value={draft.tier} onChange={(v) => setDraft({ ...draft, tier: v })} />
      <Row>
        <Button
          title="Show"
          kind="primary"
          onPress={() => setAsked({ window: draft.window, repository: draft.repository.trim(), tier: draft.tier.trim() })}
        />
      </Row>

      {stats.state === "loading" ? <Loading /> : null}
      {stats.state === "refused" ? <Refused refusal={stats.refusal} retry={reload} /> : null}
      {stats.state === "ok" ? <StatsView stats={stats.value.value} asked={stats.value.asked} /> : null}
    </Screen>
  );
}

// coverWords says what the figures shown are over: the jobs the person may see, narrowed as
// they were asked for, which the inputs above may no longer say once edited.
export function coverWords(asked: Asked): string {
  const narrowed = [
    asked.repository ? `in ${asked.repository}` : "",
    asked.tier ? `on tier ${asked.tier}` : "",
  ].filter((w) => w !== "");

  return narrowed.length === 0 ? "the jobs you may see" : `the jobs you may see ${narrowed.join(" ")}`;
}

// rangeOf is a measure's percentiles as a chart draws them.
function rangeOf(p: Percentiles): Range {
  return { p50: p.p50_ms, p90: p.p90_ms, p99: p.p99_ms };
}

function StatsView({ stats, asked }: { stats: JobStats; asked: Asked }) {
  const tiers = stats.tiers ?? [];
  const workflows = stats.slowest_workflows ?? [];
  // ONE SCALE FOR EVERY BAR ON THE SCREEN, so tiers and workflows compare at a glance.
  const top = rangeTop([...tiers.flatMap((t) => [rangeOf(t.wait), rangeOf(t.run)]), ...workflows.map((w) => rangeOf(w.run))]);

  return (
    <>
      <Body muted>{`Over ${coverWords(asked)} that started from ${new Date(stats.since).toLocaleString()} to ${new Date(stats.until).toLocaleString()}.`}</Body>
      {stats.partial ? (
        <Body>The window held more jobs than one read takes, so its oldest are left out of every figure.</Body>
      ) : null}

      <Heading>By tier</Heading>
      {tiers.length === 0 ? <Body muted>No job you may see started in this window.</Body> : <RangeKey />}
      {tiers.map((t) => (
        <TierView key={t.tier} tier={t} top={top} />
      ))}

      <Heading>Slowest workflows, by their runs at p90</Heading>
      {workflows.length === 0 ? <Body muted>No run of a job you may see is recorded in this window.</Body> : null}
      {workflows.map((w) => (
        <View key={w.workflow} style={styles.block}>
          <Text style={styles.name}>{w.workflow}</Text>
          <Text style={styles.detail}>{`${w.jobs} jobs`}</Text>
          <PercentilesRow label="Ran" p={w.run} top={top} />
        </View>
      ))}
    </>
  );
}

// vcpuWords is the vCPU-hours a tier's jobs were charged, or not recorded.
export function vcpuWords(t: Pick<TierStats, "vcpu_hours" | "vcpu_jobs">): string {
  if (t.vcpu_hours === null || t.vcpu_hours === undefined) {
    return "vCPU-hours charged: not recorded";
  }

  return `${t.vcpu_hours.toFixed(1)} vCPU-hours charged, over ${t.vcpu_jobs} jobs`;
}

// cpuWords is the CPU a tier's jobs used over what they were charged, or not measured.
export function cpuWords(t: Pick<TierStats, "cpu_used" | "cpu_measured">): string {
  if (t.cpu_used === null || t.cpu_used === undefined) {
    return "CPU used: not measured";
  }

  return `CPU used: ${Math.round(t.cpu_used * 100)}% of what was charged, over ${t.cpu_measured} measured jobs`;
}

function TierView({ tier, top }: { tier: TierStats; top: number }) {
  return (
    <View style={styles.block}>
      <Text style={styles.name}>{tier.tier}</Text>
      <Text style={styles.detail}>{`${tier.jobs} jobs · ${vcpuWords(tier)}`}</Text>
      <Text style={styles.detail}>{cpuWords(tier)}</Text>
      <PercentilesRow label="Waited" p={tier.wait} top={top} tone={colors.warn} />
      <PercentilesRow label="Ran" p={tier.run} top={top} />
    </View>
  );
}

function PercentilesRow({ label, p, top, tone }: { label: string; p: Percentiles; top: number; tone?: string }) {
  if (p.count === 0) {
    return <Text style={styles.detail}>{`${label}: not recorded for any of them`}</Text>;
  }
  const at = (name: string, ms: number | null | undefined, lease: string) =>
    lease === "" ? (
      <Text key={name} style={styles.detail}>{`${name} ${durationWords(ms)}`}</Text>
    ) : (
      <Link key={name} href={{ pathname: "/jobs/[lease]", params: { lease } }} style={styles.link}>
        {`${name} ${durationWords(ms)}`}
      </Link>
    );

  return (
    <View style={styles.measure}>
      <Row>
        <Text style={styles.detail}>{`${label} (${p.count}):`}</Text>
        {at("p50", p.p50_ms, p.p50_lease)}
        {at("p90", p.p90_ms, p.p90_lease)}
        {at("p99", p.p99_ms, p.p99_lease)}
      </Row>
      <RangeBar
        range={rangeOf(p)}
        top={top}
        tone={tone}
        label={`${label}: p50 ${durationWords(p.p50_ms)}, p90 ${durationWords(p.p90_ms)}, p99 ${durationWords(p.p99_ms)}`}
      />
    </View>
  );
}

const styles = StyleSheet.create({
  block: { padding: 12, borderWidth: 1, borderColor: colors.line, borderRadius: 6, gap: 6, backgroundColor: colors.raise },
  measure: { gap: 2 },
  name: { fontSize: 16, fontWeight: "600", color: colors.text },
  detail: { fontSize: 13, color: colors.muted },
  link: { fontSize: 13, color: colors.accent, textDecorationLine: "underline" },
});
