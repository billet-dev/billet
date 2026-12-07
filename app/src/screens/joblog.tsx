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
          {steps.map((s) => (
            <StepView key={s.step} lease={lease} step={s} api={api} ask={ask} />
          ))}
          {log.value.cut ? <Body muted>The log holds more than one answer names; its last steps are left out.</Body> : null}
        </>
      );
    }
  }
}

// stepTitle is a step as the runner's own log named it, which the job could have written, or
// the runner's own part where it gave none.
export function stepTitle(s: Step): string {
  return `${s.name || "The runner's own setup or cleanup"} (${s.lines} lines)`;
}

// Shown is a step's lines read so far, where the next read begins, and what the node said.
interface Shown {
  lines: Line[];
  next: number;
  held: boolean;
  unreadable: number;
}

function StepView({ lease, step, api, ask }: { lease: string; step: Step; api: Api; ask: Ask }) {
  const [shown, setShown] = useState<Shown | null>(null);
  const [busy, setBusy] = useState(false);
  const [refusal, setRefusal] = useState<Refusal | null>(null);

  const read = (from: number, before: Shown | null) => {
    const last = Math.min(from + maxLines - 1, step.last_line);
    setBusy(true);
    setRefusal(null);
    ask(api.GET("/api/v1/jobs/{lease}/logs/lines", { params: { path: { lease }, query: { first: from, last } } })).then(
      (got) => {
        const lines = got.lines ?? [];
        // A READ A BOUND CUT SHORT GOES ON FROM THE LINE AFTER THE LAST ONE IT GAVE; one that
        // gave none goes on after the range it asked for, so it never asks the same lines again.
        const reached = got.cut && lines.length > 0 ? lines[lines.length - 1]!.line : last;
        setShown({
          lines: [...(before?.lines ?? []), ...lines],
          next: reached + 1,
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
      <Button title={stepTitle(step)} pressed={shown !== null} disabled={busy} onPress={() => (shown ? setShown(null) : read(step.first_line, null))} />
      {refusal ? <Refused refusal={refusal} retry={() => read(shown?.next ?? step.first_line, shown)} /> : null}
      {shown && !shown.held ? <Body muted>The node that ran this job no longer keeps these lines.</Body> : null}
      {shown && shown.held ? (
        <View style={styles.lines}>
          {shown.lines.map((l) => (
            <Text key={l.line} selectable style={styles.line}>
              {`${l.line}  ${plainText(l.text)}`}
            </Text>
          ))}
        </View>
      ) : null}
      {shown && shown.unreadable > 0 ? (
        <Body muted>{`The node could not read back ${shown.unreadable} of its parts of this log.`}</Body>
      ) : null}
      {shown && shown.held && shown.next <= step.last_line ? (
        <Button title={busy ? "Reading…" : "More lines"} disabled={busy} onPress={() => read(shown.next, shown)} />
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
