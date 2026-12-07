// The deployment's alert rules and the newest notices, as the API shows them to a person: every
// rule by its name and what it fires on, its match only where the API says every repository it
// could name is one the person may see, and only the notices about jobs they may see. Read-only:
// a mute is an operator's, on the control plane's host.
import { Link } from "expo-router";
import { StyleSheet, Text, View } from "react-native";

import type { Api } from "../api/client";
import type { components } from "../api/schema";
import { when } from "../jobs/words";
import { Body, colors, Heading, Loading, Refused, Screen, Title } from "../ui/kit";
import { useLoad } from "../ui/load";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

export type Alerts = components["schemas"]["api.AlertsResponse"];
type Rule = components["schemas"]["api.AlertRule"];
type Conditions = components["schemas"]["api.AlertConditions"];

// conditionWords is what a rule fires on, in a person's words.
export function conditionWords(c: Conditions): string {
  const words = [
    c.failed ? "a job fails" : "",
    c.cancelled ? "a job is cancelled" : "",
    c.disrupted ? "billet disrupts a job" : "",
    c.stranded ? "a job is stranded" : "",
    c.running_longer_than ? `a job runs longer than ${c.running_longer_than}` : "",
    c.waited_longer_than ? `a job waits longer than ${c.waited_longer_than}` : "",
  ].filter((w) => w !== "");

  return words.length === 0 ? "nothing" : words.join(", or ");
}

// matchWords is which jobs a rule is about, or that the API keeps it from this person.
export function matchWords(r: Rule): string {
  if (!r.match) {
    return "Its match is not shown: it can name repositories you may not see.";
  }
  const m = r.match;
  const parts = [
    m.repository ? `repository ${m.repository}` : "",
    m.workflow ? `workflow ${m.workflow}` : "",
    m.job ? `job ${m.job}` : "",
    m.step ? `step ${m.step}` : "",
    m.branch ? `branch ${m.branch}` : "",
    m.tier ? `tier ${m.tier}` : "",
  ].filter((p) => p !== "");

  return parts.length === 0 ? "Every job." : `Jobs of ${parts.join(", ")}.`;
}

const noticeWords: Record<string, string> = {
  pending: "still being sent",
  delivered: "sent",
  failed: "not sent",
};

export function AlertsScreen({ api, ask }: { api: Api; ask: Ask }) {
  const [alerts, reload] = useLoad(() => ask(api.GET("/api/v1/alerts")), []);

  switch (alerts.state) {
    case "loading":
      return <Loading />;
    case "refused":
      return (
        <Screen>
          <Title>Alerts</Title>
          {alerts.refusal.status === 501 ? (
            <Body muted>{alerts.refusal.message}</Body>
          ) : (
            <Refused refusal={alerts.refusal} retry={reload} />
          )}
        </Screen>
      );
    case "ok":
      return <AlertsView alerts={alerts.value} />;
  }
}

export function AlertsView({ alerts }: { alerts: Alerts }) {
  const rules = alerts.rules ?? [];
  const notices = alerts.notices ?? [];

  return (
    <Screen>
      <Title>Alerts</Title>
      <Body muted>The deployment's rules, which its operators set and mute.</Body>

      <Heading>Rules</Heading>
      {rules.length === 0 ? <Body muted>The deployment names no rule.</Body> : null}
      {rules.map((r) => (
        <View key={r.name} style={styles.item}>
          <Text style={styles.name}>{r.name}</Text>
          <Text style={styles.detail}>{`When ${conditionWords(r.conditions)}.`}</Text>
          <Text style={styles.detail}>{matchWords(r)}</Text>
          {r.in_a_row > 1 ? <Text style={styles.detail}>{`Only after ${r.in_a_row} in a row.`}</Text> : null}
          {r.cooldown ? <Text style={styles.detail}>{`Then quiet about that job for ${r.cooldown}.`}</Text> : null}
          {r.muted_until ? <Text style={styles.detail}>{`Muted until ${when(r.muted_until)}.`}</Text> : null}
        </View>
      ))}

      <Heading>Recent notices about jobs you may see</Heading>
      {notices.length === 0 ? (
        <Body muted>None of the 500 newest notices the deployment keeps is about a job you may see.</Body>
      ) : null}
      {notices.map((n) => (
        <View key={`${n.rule}-${n.lease}-${n.condition}`} style={styles.item}>
          <Text style={styles.name}>{`${n.rule}: ${n.condition}`}</Text>
          <Text style={styles.detail}>{`${when(n.at)} · ${noticeWords[n.state] ?? n.state}`}</Text>
          <Link href={{ pathname: "/jobs/[lease]", params: { lease: n.lease } }} style={styles.link}>
            The job
          </Link>
        </View>
      ))}
    </Screen>
  );
}

const styles = StyleSheet.create({
  item: { padding: 12, borderWidth: 1, borderColor: colors.line, borderRadius: 6, gap: 4 },
  name: { fontSize: 16, fontWeight: "600", color: colors.text },
  detail: { fontSize: 13, color: colors.muted },
  link: { fontSize: 13, color: colors.accent, textDecorationLine: "underline" },
});
