// billet's status vocabulary (#519): one mark for each kind of state, told apart by its shape as
// well as its colour, so it reads in either theme and to anyone who does not tell the colours
// apart. A mark is always beside its word (Status), or carries the word as its label.
import { StyleSheet, Text, View } from "react-native";

import { colors, type } from "./theme";

export type StatusKind =
  | "waiting"
  | "running"
  | "busy"
  | "ok"
  | "failed"
  | "cancelled"
  | "ended"
  | "paused"
  | "attention"
  | "off"
  | "unknown";

// tone is each kind's colour.
const tone: Record<StatusKind, string> = {
  waiting: colors.warn,
  running: colors.accent,
  busy: colors.accent,
  ok: colors.ok,
  failed: colors.bad,
  cancelled: colors.quiet,
  ended: colors.quiet,
  paused: colors.warn,
  attention: colors.warn,
  off: colors.quiet,
  unknown: colors.quiet,
};

// glyph is each kind's shape inside a 16-unit box: a ring for what is not settled, a solid
// disc with a cut-out sign for what is, and the sign's own shape telling them apart.
function glyph(kind: StatusKind, c: string, cut: string) {
  const ring = (dash?: string) => (
    <circle cx={8} cy={8} r={6.25} style={{ fill: "none", stroke: c, strokeWidth: 1.75, strokeDasharray: dash }} />
  );
  const disc = <circle cx={8} cy={8} r={7} style={{ fill: c }} />;
  const line = (d: string) => <path d={d} style={{ fill: "none", stroke: cut, strokeWidth: 1.9, strokeLinecap: "round", strokeLinejoin: "round" }} />;

  switch (kind) {
    case "waiting":
      return ring("2.2 2.4");
    case "running":
      return (
        <>
          {ring()}
          <path d="M8 3.25 A4.75 4.75 0 0 1 8 12.75 Z" style={{ fill: c }} />
        </>
      );
    case "busy":
      return (
        <>
          {ring()}
          <path d="M8 4.5 L8 8 L10.5 9.5" style={{ fill: "none", stroke: c, strokeWidth: 1.6, strokeLinecap: "round" }} />
        </>
      );
    case "ok":
      return (
        <>
          {disc}
          {line("M4.8 8.3 L7.1 10.5 L11.3 5.7")}
        </>
      );
    case "failed":
      return (
        <>
          {disc}
          {line("M5.4 5.4 L10.6 10.6 M10.6 5.4 L5.4 10.6")}
        </>
      );
    case "cancelled":
      return (
        <>
          {ring()}
          <path d="M4.2 11.8 L11.8 4.2" style={{ fill: "none", stroke: c, strokeWidth: 1.75, strokeLinecap: "round" }} />
        </>
      );
    case "ended":
      return (
        <>
          {ring()}
          <path d="M5 8 L11 8" style={{ fill: "none", stroke: c, strokeWidth: 1.75, strokeLinecap: "round" }} />
        </>
      );
    case "paused":
      return (
        <>
          {ring()}
          <path d="M6.5 5.5 L6.5 10.5 M9.5 5.5 L9.5 10.5" style={{ fill: "none", stroke: c, strokeWidth: 1.75, strokeLinecap: "round" }} />
        </>
      );
    case "attention":
      return (
        <>
          {ring()}
          <path d="M8 4.6 L8 8.7" style={{ fill: "none", stroke: c, strokeWidth: 1.9, strokeLinecap: "round" }} />
          <circle cx={8} cy={11.2} r={1.05} style={{ fill: c }} />
        </>
      );
    case "off":
      return ring();
    case "unknown":
      return (
        <>
          {ring("0.1 2.6")}
          <circle cx={8} cy={8} r={1.4} style={{ fill: c }} />
        </>
      );
  }
}

// toneOf is a kind's colour, for a word that should carry it too.
export function toneOf(kind: StatusKind): string {
  return tone[kind];
}

// StatusMark is a kind's mark: labelled for whoever cannot see it where it stands alone, and
// hidden from them beside the word it repeats (label omitted), so the state is heard once.
export function StatusMark({ kind, label, size = 14 }: { kind: StatusKind; label?: string; size?: number }) {
  const named = label === undefined ? { "aria-hidden": true } : { role: "img", "aria-label": label };

  return (
    <svg width={size} height={size} viewBox="0 0 16 16" {...named}>
      {glyph(kind, tone[kind], colors.page)}
    </svg>
  );
}

// Status is a mark beside its word, in the kind's colour where the word should carry it.
export function Status({ kind, word, strong }: { kind: StatusKind; word: string; strong?: boolean }) {
  return (
    <View style={styles.status}>
      <StatusMark kind={kind} />
      <Text style={[styles.word, strong ? { color: tone[kind], fontWeight: "600" } : null]}>{word}</Text>
    </View>
  );
}

// jobStatus is a job's kind: its state, and once it has finished GitHub's result, any result
// but the three billet knows being could-not-tell, never a success.
export function jobStatus(state: string, result: string): StatusKind {
  switch (state) {
    case "waiting":
      return "waiting";
    case "running":
      return "running";
    case "ended":
      return "ended";
    case "finished":
      if (result === "succeeded") return "ok";
      if (result === "failed") return "failed";
      if (result === "cancelled" || result === "canceled") return "cancelled";
      return "unknown";
    default:
      return "unknown";
  }
}

// workspaceStatus is a workspace's kind by its state as the API shows it, and whether a request
// is carrying it from that state to another.
export function workspaceStatus(state: string, moving = false): StatusKind {
  if (moving && state === "running") {
    return "busy";
  }
  switch (state) {
    case "running":
      return "running";
    case "creating":
    case "resuming":
    case "suspending":
    case "destroying":
      return "busy";
    case "suspended":
      return "paused";
    case "destroyed":
      return "off";
    case "failed":
    case "store_lost":
      return "failed";
    case "needs_recovery":
      return "attention";
    default:
      return "unknown";
  }
}

const styles = StyleSheet.create({
  status: { flexDirection: "row", alignItems: "center", gap: 6 },
  word: { fontSize: type.body, color: colors.text2 },
});
