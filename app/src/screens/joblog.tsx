// One job's log as the API answers it: its steps from the control plane's index, and each
// step's lines read from the node that ran the job when the person opens it. EVERY LINE IS
// WHAT THE JOB WROTE: shown as text under the API's own notice, never as markup, with the
// terminal's escape sequences taken out so they do not show as noise. That the node no longer
// keeps the lines, or cannot be asked, is said as the API says it, never as no lines.
import { useEffect, useRef, useState } from "react";
import { Pressable, StyleSheet, Text, View } from "react-native";

import type { Api } from "../api/client";
import { Refusal } from "../api/client";
import type { components } from "../api/schema";
import { grouped, plainText } from "../jobs/words";
import { Body, Button, colors, Input, Loading, Refused } from "../ui/kit";
import { useLoad } from "../ui/load";
import { radius, space, type } from "../ui/theme";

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
  // open is the steps shown, by number, which the bar and each step's own button both change.
  const [open, setOpen] = useState<ReadonlySet<number>>(new Set());
  const [find, setFind] = useState("");
  const toggle = (step: number) =>
    setOpen((was) => {
      const next = new Set(was);
      if (next.has(step)) {
        next.delete(step);
      } else {
        next.add(step);
      }

      return next;
    });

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
          {steps.length > 0 ? <StepBar steps={steps} open={open} onToggle={toggle} /> : null}
          {steps.length > 0 ? (
            <>
              <Input label="Find in the lines read" value={find} onChange={setFind} placeholder="Text in a line of an opened step" />
              {find.trim() !== "" ? <Body muted>Only the lines of the steps opened are searched, and only those read so far.</Body> : null}
            </>
          ) : null}
          {steps.map((s) => (
            <StepView key={s.step} lease={lease} step={s} api={api} ask={ask} open={open.has(s.step)} onToggle={() => toggle(s.step)} find={find} />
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
  return `${plainText(s.name) || "The runner's own setup or cleanup"} (${grouped(s.lines)} lines)`;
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

// StepBar draws the steps side by side, each as wide as the lines it wrote against the job's, so a
// step that wrote much stands out; pressing one opens or closes it. It says lines, never time: the
// index holds no step's time, and the VM's own report of them is its own word. IT IS A PICTURE OF
// THE STEPS' BUTTONS, hidden from assistive technology and the tab order, so a step is heard and
// reached once, by its own button.
export function StepBar({ steps, open, onToggle }: { steps: Step[]; open: ReadonlySet<number>; onToggle: (step: number) => void }) {
  const total = steps.reduce((n, s) => n + Math.max(0, s.lines), 0);

  return (
    <View style={styles.barBox}>
      <View style={styles.bar}>
        {steps.map((s) => {
          const on = open.has(s.step);

          return (
            <Pressable
              key={s.step}
              testID={`segment-${s.step}`}
              aria-hidden
              focusable={false}
              onPress={() => onToggle(s.step)}
              style={StyleSheet.flatten([
                styles.segment,
                { flexGrow: total > 0 ? Math.max(0, s.lines) : 1 },
                on ? styles.segmentOn : null,
              ])}
            />
          );
        })}
      </View>
      <Text aria-hidden style={styles.barKey}>{`Each step as wide as the lines it wrote, of ${grouped(total)} in all; press one to open it.`}</Text>
    </View>
  );
}

// matching is the lines that hold find, without case; every line when find is empty.
export function matching(lines: Line[], find: string): Line[] {
  const f = find.trim().toLowerCase();

  return f === "" ? lines : lines.filter((l) => plainText(l.text).toLowerCase().includes(f));
}

// Shown is a step's lines read so far, the reads still to make, and what the node said.
interface Shown {
  lines: Line[];
  todo: Range[];
  held: boolean;
  unreadable: number;
}

function StepView({
  lease,
  step,
  api,
  ask,
  open,
  onToggle,
  find,
}: {
  lease: string;
  step: Step;
  api: Api;
  ask: Ask;
  open: boolean;
  onToggle: () => void;
  find: string;
}) {
  const [shown, setShown] = useState<Shown | null>(null);
  const [busy, setBusy] = useState(false);
  const [refusal, setRefusal] = useState<Refusal | null>(null);
  // generation counts the step's closings, so an answer to a read asked before the last one is
  // dropped rather than filling a step that was closed, or opened again, since.
  const generation = useRef(0);

  const read = (todo: Range[], before: Shown | null) => {
    const range = todo[0];
    if (!range) {
      return;
    }
    setBusy(true);
    setRefusal(null);
    const mine = generation.current;
    ask(api.GET("/api/v1/jobs/{lease}/logs/lines", { params: { path: { lease }, query: range } })).then(
      (got) => {
        if (mine !== generation.current) {
          return;
        }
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
        if (mine !== generation.current) {
          return;
        }
        setRefusal(asRefusal(err));
        setBusy(false);
      },
    );
  };

  // OPENED BY ITS BUTTON OR THE BAR, its lines are read once; closed, what was read is let go.
  useEffect(() => {
    if (open) {
      read(readsOf(step), null);
    } else {
      generation.current++;
      setShown(null);
      setBusy(false);
      setRefusal(null);
    }
  }, [open]);

  const lines = shown ? matching(shown.lines, find) : [];

  if (!open) {
    return (
      <View style={styles.step}>
        <Button title={stepTitle(step)} pressed={false} onPress={onToggle} />
      </View>
    );
  }

  return (
    <View style={styles.step}>
      <Button title={stepTitle(step)} pressed disabled={busy} onPress={onToggle} />
      {refusal ? <Refused refusal={refusal} retry={() => read(shown?.todo ?? readsOf(step), shown)} /> : null}
      {shown && find.trim() !== "" ? <Body muted>{`${lines.length} of the ${shown.lines.length} lines read hold it.`}</Body> : null}
      {shown && lines.length > 0 ? (
        <View style={styles.lines}>
          {lines.map((l) => (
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
  barBox: { gap: 4 },
  bar: { flexDirection: "row", gap: 2, height: 14, overflow: "hidden" },
  segment: { flexBasis: 0, minWidth: 4, borderRadius: 2, backgroundColor: colors.line },
  segmentOn: { backgroundColor: colors.accent },
  barKey: { fontSize: type.small, color: colors.muted },
  step: { gap: 6 },
  lines: { padding: space.s, borderRadius: radius, backgroundColor: colors.panel },
  line: { fontFamily: "monospace", fontSize: 12, color: colors.text },
});
