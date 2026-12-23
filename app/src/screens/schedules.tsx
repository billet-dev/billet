// A person's schedules, and one schedule with its runs and their pull requests.
import { Link } from "expo-router";
import { Pressable, StyleSheet, Text, View } from "react-native";

import type { Refusal } from "../api/client";
import type { Run, Schedule } from "../schedules/form";
import {
  BackLink, Body, Button, colors, ConfirmButton, Field, Heading, Loading, OutLink, Refused, Row, Screen, Title } from "../ui/kit";

function when(rfc3339: string | undefined): string {
  if (!rfc3339) {
    return "";
  }
  const t = new Date(rfc3339);

  return Number.isNaN(t.getTime()) ? rfc3339 : `${t.toLocaleString()} your time`;
}

// words is one of the API's closed words as a person reads it.
function words(w: string): string {
  return w.replaceAll("_", " ");
}

// prLine is a run's pull request: billet opened it only where GitHub answered billet's own
// open; one found open was there already.
function prLine(r: Run): string {
  const by = r.pr_by === "billet" ? ", opened by billet" : r.pr_by === "found" ? ", found open on GitHub" : "";

  return `Pull request${r.pr_number ? ` #${r.pr_number}` : ""}${by}`;
}

export function ScheduleListView({ schedules, onNew }: { schedules: Schedule[]; onNew: () => void }) {
  return (
    <Screen>
      <Title>Schedules</Title>
      <Row>
        <Button title="New schedule" onPress={onNew} />
      </Row>
      {schedules.length === 0 ? <Body muted>You have no schedule.</Body> : null}
      {schedules.map((s) => (
        <Link key={s.id} href={{ pathname: "/schedules/[id]", params: { id: s.id } }} asChild>
          <Pressable role="link" style={styles.item}>
            <View style={styles.head}>
              <Text style={styles.name}>{s.name}</Text>
              <Text style={styles.muted}>{s.paused ? "Paused" : s.next_run_in ? `Next ${s.next_run_in}` : ""}</Text>
            </View>
            <Text style={styles.muted}>{`${s.repository} · ${s.description}`}</Text>
          </Pressable>
        </Link>
      ))}
    </Screen>
  );
}

// runLine is a run's state and how it ended, in the API's closed words.
export function runLine(r: Run): string {
  const parts = [r.manual ? "run now" : when(r.slot), r.state];
  if (r.outcome) {
    parts.push(r.reason ? `${r.outcome} (${r.reason.replaceAll("_", " ")})` : r.outcome);
  }

  return parts.filter((p) => p !== "").join(" · ");
}

function RunView({ run }: { run: Run }) {
  return (
    <View style={styles.item}>
      <Text style={styles.name}>{runLine(run)}</Text>
      {run.workspace_id ? (
        <Link href={{ pathname: "/workspaces/[id]", params: { id: run.workspace_id } }} style={styles.link}>
          {run.workspace_name || run.workspace_id}
        </Link>
      ) : null}
      {run.branch ? <Text style={styles.muted}>{`Branch ${run.branch} (as its guest said)`}</Text> : null}
      {run.pr_url ? (
        <OutLink href={run.pr_url}>{prLine(run)}</OutLink>
      ) : run.publish ? (
        <Text style={styles.muted}>{`Pull request: ${run.publish}${run.publish_detail ? ` (${words(run.publish_detail)})` : ""}`}</Text>
      ) : null}
      {run.session_url ? <OutLink href={run.session_url}>Its agent&apos;s session on claude.ai</OutLink> : null}
      {run.removal || run.removal_detail ? (
        <Text style={styles.muted}>
          {`Workspace removal: ${run.removal || "refused for now"}${run.removal_detail ? ` (${words(run.removal_detail)})` : ""}${
            !run.removal && run.remove_after ? `, asked again ${when(run.remove_after)}` : ""
          }`}
        </Text>
      ) : null}
      {run.suspension ? (
        <Text style={styles.muted}>
          {`Workspace suspension: ${run.suspension}${
            run.suspension === "done" ? " (it stays, counted against your workspaces, until you resume or remove it)" : ""
          }`}
        </Text>
      ) : null}
    </View>
  );
}

export interface ScheduleActions {
  onEdit: () => void;
  onPause: (paused: boolean) => void;
  onRunNow: () => void;
  onDelete: () => void;
}

export function ScheduleView({
  schedule: s,
  runs,
  retryRuns,
  busy,
  refusal,
  actions,
}: {
  schedule: Schedule;
  // runs is its runs, their refusal, or null while they are read.
  runs: Run[] | Refusal | null;
  retryRuns?: () => void;
  busy: string;
  refusal: Refusal | null;
  actions: ScheduleActions;
}) {
  return (
    <Screen>
      <BackLink href="/schedules">Schedules</BackLink>
      <Title>{s.name}</Title>
      <Field label="Repository">{s.repository}</Field>
      {s.ref ? <Field label="Ref">{s.ref}</Field> : null}
      <Field label="When">{`${s.description} (${s.timezone})`}</Field>
      {s.deleted ? (
        <Body>Deleted: it runs nothing again, and its runs below are kept.</Body>
      ) : (
        <Field label="Next">{s.paused ? "paused" : `${s.next_run_in ?? ""}${s.next_run_at ? `, ${when(s.next_run_at)}` : ""}`}</Field>
      )}
      <Field label="Permission mode">{s.permission_mode}</Field>
      {s.permission_note ? <Body muted>{s.permission_note}</Body> : null}
      {s.held_note ? <Body muted>{s.held_note}</Body> : null}
      {s.revocation_note ? <Body muted>{s.revocation_note}</Body> : null}
      {s.confirmation ? <Body muted>{s.confirmation}</Body> : null}
      <Field label="Time limit">{s.time_limit}</Field>
      <Field label="After a run">{s.end === "keep_hours" ? `keep ${s.keep_hours} hours` : s.end}</Field>
      <Field label="Prompt">{s.prompt}</Field>
      {s.made_by?.description ? <Field label="Made">{`${s.made_by.description} (billet's record)`}</Field> : null}
      {s.changed_by?.description ? (
        <Field label="Last changed">{`${s.changed_by.description} (billet's record)`}</Field>
      ) : null}
      {refusal ? <Refused refusal={refusal} /> : null}
      {s.deleted ? null : (
        <Row>
          <Button title="Edit" disabled={busy !== ""} onPress={actions.onEdit} />
          <Button title={s.paused ? "Resume" : "Pause"} disabled={busy !== ""} onPress={() => actions.onPause(!s.paused)} />
          <Button title="Run now" disabled={busy !== ""} onPress={actions.onRunNow} />
          <ConfirmButton title="Delete" confirm="Press again to delete" disabled={busy !== ""} onPress={actions.onDelete} />
        </Row>
      )}
      {busy ? <Body muted>{busy}</Body> : null}
      <Heading>Runs</Heading>
      {runs === null ? (
        <Loading />
      ) : Array.isArray(runs) ? (
        runs.length === 0 ? (
          <Body muted>It has not run yet.</Body>
        ) : (
          runs.map((r) => <RunView key={r.id} run={r} />)
        )
      ) : (
        <Refused refusal={runs} retry={retryRuns} />
      )}
    </Screen>
  );
}

const styles = StyleSheet.create({
  item: { padding: 12, borderWidth: 1, borderColor: colors.line, borderRadius: 6, gap: 4 },
  head: { flexDirection: "row", justifyContent: "space-between", gap: 8 },
  name: { fontSize: 15, fontWeight: "600", color: colors.text },
  muted: { fontSize: 13, color: colors.muted },
  link: { fontSize: 14, color: colors.accent },
});
