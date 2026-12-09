// The deployment's alert rules and the newest notices, as the API shows them to a person: the
// notices about jobs they may see first, each linking its job and, while a failed job's VM is
// held for its triggering person, its terminal; then every rule by its name and what it fires
// on, its match only where the API says every repository it could name is one the person may
// see. Read-only: a mute is an operator's, on the control plane's host.
import { Link } from "expo-router";
import { StyleSheet, Text, View } from "react-native";

import type { Api } from "../api/client";
import type { components } from "../api/schema";
import { agoWords } from "../jobs/words";
import { colors, Hint, Loading, Refused, Screen, Title } from "../ui/kit";
import { useLoad } from "../ui/load";
import { usePoll } from "../ui/poll";
import { StatusMark, type StatusKind } from "../ui/status";
import { radius, space, type } from "../ui/theme";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

export type Alerts = components["schemas"]["api.AlertsResponse"];
type Rule = components["schemas"]["api.AlertRule"];
type Notice = components["schemas"]["api.AlertNotice"];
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
  pending: "sending",
  delivered: "sent",
  failed: "not sent",
};

const noticeKinds: Record<string, StatusKind> = {
  pending: "running",
  delivered: "ok",
  failed: "failed",
};

// heldWords is how long a failed job's VM is still held, as of now; empty for one no longer held.
export function heldWords(until: string, now: Date): string {
  const t = new Date(until).getTime();
  if (until === "" || Number.isNaN(t) || t <= now.getTime()) {
    return "";
  }
  const m = Math.floor((t - now.getTime()) / 60_000);

  return m < 1 ? "VM held · under a minute left" : `VM held · ${m}m left`;
}

const systemNow = () => new Date();

// alertsPeriod is how often the alerts are read again while shown, so a hold's time left and its
// end are never older than a minute.
export const alertsPeriod = 60_000;

export function AlertsScreen({ api, ask, now = systemNow }: { api: Api; ask: Ask; now?: () => Date }) {
  const [alerts, reload, refresh] = useLoad(() => ask(api.GET("/api/v1/alerts")), []);
  usePoll(alerts.state === "ok", refresh, alertsPeriod);

  switch (alerts.state) {
    case "loading":
      return <Loading />;
    case "refused":
      return (
        <Screen>
          <Title>Alerts</Title>
          {alerts.refusal.status === 501 ? <Text style={styles.empty}>{alerts.refusal.message}</Text> : <Refused refusal={alerts.refusal} retry={reload} />}
        </Screen>
      );
    case "ok":
      return <AlertsView alerts={alerts.value} now={now()} />;
  }
}

export function AlertsView({ alerts, now = new Date() }: { alerts: Alerts; now?: Date }) {
  const rules = alerts.rules ?? [];
  const notices = alerts.notices ?? [];

  return (
    <Screen>
      <View style={styles.titleRow}>
        <Title>Alerts</Title>
        <Hint about="these alerts">
          The deployment's rules, which its operators set and mute on the control plane's host, and the newest notices they sent about jobs you may see. A
          failed job's VM a tier holds can be opened from its notice by the person who triggered its run, on a tier that offers a terminal in a browser.
        </Hint>
      </View>

      <Text style={styles.section}>Notices</Text>
      {notices.length === 0 ? <Text style={styles.empty}>No notice about a job you may see is kept.</Text> : null}
      {notices.length > 0 ? (
        <View style={styles.list}>
          {notices.map((n) => (
            <NoticeRow key={`${n.rule}-${n.lease}-${n.condition}`} notice={n} now={now} />
          ))}
        </View>
      ) : null}

      <Text style={styles.section}>Rules</Text>
      {rules.length === 0 ? <Text style={styles.empty}>The deployment names no rule.</Text> : null}
      {rules.length > 0 ? (
        <View style={styles.list}>
          {rules.map((r) => (
            <View key={r.name} style={styles.row}>
              <View style={styles.rowHead}>
                <Text style={styles.name}>{r.name}</Text>
                {r.muted_until ? <Text style={styles.muted}>{`muted · ${agoUntil(r.muted_until, now)}`}</Text> : null}
              </View>
              <Text style={styles.detail}>{`When ${conditionWords(r.conditions)}.`}</Text>
              <Text style={styles.detail}>
                {[matchWords(r), r.in_a_row > 1 ? `Only after ${r.in_a_row} in a row.` : "", r.cooldown ? `Then quiet about that job for ${r.cooldown}.` : ""]
                  .filter((w) => w !== "")
                  .join(" ")}
              </Text>
            </View>
          ))}
        </View>
      ) : null}
    </Screen>
  );
}

// sinceWords is how long ago a notice was first owed, tersely; "just now" for one under a second
// old or stamped ahead of this clock, and nothing for a stamp that does not read.
export function sinceWords(at: string, now: Date): string {
  const ago = agoWords(at, now);
  if (ago === "") {
    return "";
  }

  return ago === "now" ? "just now" : `${ago} ago`;
}

// agoUntil is how long until a time, tersely, for a mute.
function agoUntil(until: string, now: Date): string {
  const t = new Date(until).getTime();
  if (Number.isNaN(t)) {
    return until;
  }
  const m = Math.max(0, Math.ceil((t - now.getTime()) / 60_000));

  return m >= 120 ? `${Math.floor(m / 60)}h left` : `${m}m left`;
}

function NoticeRow({ notice: n, now }: { notice: Notice; now: Date }) {
  const held = heldWords(n.held_until, now);

  return (
    <View style={styles.row}>
      <View style={styles.rowHead}>
        <StatusMark kind={noticeKinds[n.state] ?? "unknown"} label={noticeWords[n.state] ?? n.state} />
        <Text style={styles.detail}>{noticeWords[n.state] ?? n.state}</Text>
        <Text style={styles.name}>{n.rule}</Text>
        <Text style={styles.detail}>{`${n.condition} · ${sinceWords(n.at, now)}`}</Text>
        <Link href={{ pathname: "/jobs/[lease]", params: { lease: n.lease } }} aria-label={`The job of ${n.rule}'s ${n.condition} notice`} style={styles.link}>
          Job
        </Link>
      </View>
      {held !== "" ? (
        <View style={styles.held}>
          <Text style={styles.heldText}>{held}</Text>
          <Link
            href={{ pathname: "/jobs/[lease]", params: { lease: n.lease, tab: "terminal" } }}
            aria-label={`Open a terminal in the held VM of ${n.rule}'s ${n.condition} notice`}
            style={styles.link}
          >
            Open terminal
          </Link>
        </View>
      ) : null}
    </View>
  );
}

const styles = StyleSheet.create({
  titleRow: { flexDirection: "row", alignItems: "center", gap: space.s, zIndex: 2 },
  section: { fontSize: type.body, fontWeight: "700", color: colors.text, marginTop: space.s },
  empty: { fontSize: type.small, color: colors.muted },
  list: { borderWidth: 1, borderColor: colors.line, borderRadius: radius, backgroundColor: colors.raise },
  row: { gap: 2, paddingVertical: 8, paddingHorizontal: space.m, borderBottomWidth: 1, borderBottomColor: colors.line },
  rowHead: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: space.s },
  name: { fontSize: type.body, fontWeight: "600", color: colors.text },
  detail: { fontSize: type.small, color: colors.muted },
  muted: { fontSize: type.small, fontWeight: "600", color: colors.warn },
  link: { fontSize: 13, color: colors.accent },
  held: { flexDirection: "row", alignItems: "center", gap: space.s, paddingLeft: 22 },
  heldText: { fontSize: type.small, fontWeight: "600", color: colors.warn, fontFamily: type.mono },
});
