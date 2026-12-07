// One job's log as the API answers it: its steps from the control plane's index, and each
// step's lines read from the node that ran the job when the person opens it. EVERY LINE IS
// WHAT THE JOB WROTE: shown as text under the API's own notice, never as markup, with the
// terminal's escape sequences taken out so they do not show as noise. That the node no longer
// keeps the lines, or cannot be asked, is said as the API says it, never as no lines.
import { useState } from "react";
import { StyleSheet, Text, View } from "react-native";

import type { Api } from "../api/client";
import { Refusal } from "../api/client";
import type { components } from "../api/schema";
import { plainText } from "../jobs/words";
import { Body, Button, colors, Loading, Refused } from "../ui/kit";
import { useLoad } from "../ui/load";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

type Step = components["schemas"]["api.JobLogStep"];
type Line = components["schemas"]["api.JobLogLine"];
type Range = components["schemas"]["api.LogRange"];

// maxLines is the most lines one read asks for, the API's own bound.
export const maxLines = 2048;

function asRefusal(err: unknown): Refusal {
  return err instanceof Refusal ? err : new Refusal(0, "failed", "The log could not be asked for.");
}

export function JobLogView({ lease, api, ask }: { lease: string; api: Api; ask: Ask }) {
  const [log, reload] = useLoad(() => ask(api.GET("/api/v1/jobs/{lease}/logs", { params: { path: { lease } } })), [lease]);

  switch (log.state) {
    case "loading":
      return <Loading />;
    case "refused":
      return log.refusal.status === 501 ? (
        <Body muted>{log.refusal.message}</Body>
      ) : (
        <Refused refusal={log.refusal} retry={reload} />
      );
    case "ok": {
      const steps = log.value.steps ?? [];

      return (
        <>
          <Body muted>{log.value.notice}</Body>
          {steps.length === 0 ? <Body muted>No line of this job's log is held here.</Body> : null}
          {log.value.incomplete ? (
            <Body muted>The control plane holds only part of this log's lines, so a step may be missing or shown in part.</Body>
          ) : null}
          {steps.map((s) => (
            <StepView key={s.step} lease={lease} step={s} api={api} ask={ask} />
          ))}
          {log.value.cut ? <Body muted>The log holds more than one answer names; its last steps are left out.</Body> : null}
          <Button title="Read the steps again" onPress={reload} />
        </>
      );
    }
  }
}

// stepTitle is a step as the runner's own log named it, which the job could have written, or
// the runner's own part where it gave none.
export function stepTitle(s: Step): string {
  return `${plainText(s.name) || "The runner's own setup or cleanup"} (${s.lines} lines)`;
}

// readsOf is the reads a step's lines take: each of its ranges, and only its, in windows of at
// most the API's bound, so a step never shows another's lines that run between its own.
export function readsOf(s: Step): Range[] {
  const ranges = s.ranges && s.ranges.length > 0 ? s.ranges : [{ first: s.first_line, last: s.last_line }];
  const out: Range[] = [];
  for (const r of ranges) {
    for (let first = r.first; first <= r.last; first += maxLines) {
      out.push({ first, last: Math.min(first + maxLines - 1, r.last) });
    }
  }

  return out;
}

// Shown is a step's lines read so far, the reads still to make, and what the node said.
interface Shown {
  lines: Line[];
  todo: Range[];
  held: boolean;
  unreadable: number;
}

function StepView({ lease, step, api, ask }: { lease: string; step: Step; api: Api; ask: Ask }) {
  const [shown, setShown] = useState<Shown | null>(null);
  const [busy, setBusy] = useState(false);
  const [refusal, setRefusal] = useState<Refusal | null>(null);

  const read = (todo: Range[], before: Shown | null) => {
    const range = todo[0];
    if (!range) {
      return;
    }
    setBusy(true);
    setRefusal(null);
    ask(api.GET("/api/v1/jobs/{lease}/logs/lines", { params: { path: { lease }, query: range } })).then(
      (got) => {
        const lines = got.lines ?? [];
        // A READ A BOUND CUT SHORT GOES ON FROM THE LINE AFTER THE LAST ONE IT GAVE. One cut
        // short that gave none is could-not-tell: going on past it would hide lines unsaid.
        if (got.held && got.cut && lines.length === 0) {
          setRefusal(new Refusal(0, "cut", "The node stopped before it sent any of these lines; try again."));
          setBusy(false);

          return;
        }
        const reached = got.cut && lines.length > 0 ? lines[lines.length - 1]!.line : range.last;
        const rest = reached < range.last ? [{ first: reached + 1, last: range.last }, ...todo.slice(1)] : todo.slice(1);
        setShown({
          lines: [...(before?.lines ?? []), ...lines],
          todo: rest,
          held: got.held,
          unreadable: (before?.unreadable ?? 0) + got.unreadable,
        });
        setBusy(false);
      },
      (err: unknown) => {
        setRefusal(asRefusal(err));
        setBusy(false);
      },
    );
  };

  return (
    <View style={styles.step}>
      <Button title={stepTitle(step)} pressed={shown !== null} disabled={busy} onPress={() => (shown ? setShown(null) : read(readsOf(step), null))} />
      {refusal ? <Refused refusal={refusal} retry={() => read(shown?.todo ?? readsOf(step), shown)} /> : null}
      {shown && shown.lines.length > 0 ? (
        <View style={styles.lines}>
          {shown.lines.map((l) => (
            <Text key={l.line} selectable style={styles.line}>
              {`${l.line}  ${plainText(l.text)}`}
            </Text>
          ))}
        </View>
      ) : null}
      {shown && !shown.held ? <Body muted>The node that ran this job no longer keeps these lines.</Body> : null}
      {shown && shown.unreadable > 0 ? (
        <Body muted>{`The node could not read back ${shown.unreadable} of its parts of this log.`}</Body>
      ) : null}
      {shown && shown.held && shown.todo.length > 0 ? (
        <Button title={busy ? "Reading…" : "More lines"} disabled={busy} onPress={() => read(shown.todo, shown)} />
      ) : null}
      {busy && !shown ? <Loading /> : null}
    </View>
  );
}

const styles = StyleSheet.create({
  step: { gap: 6 },
  lines: { padding: 8, borderRadius: 6, backgroundColor: colors.panel },
  line: { fontFamily: "monospace", fontSize: 12, color: colors.text },
});
