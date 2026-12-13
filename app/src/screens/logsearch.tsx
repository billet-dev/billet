// A search of the logs of the jobs a person may see, as the API answers it: the lines that hold
// the query's terms, newest first, each with its job and its text read from the node that ran
// it. EVERY LINE IS WHAT THE JOB WROTE: shown as text under the API's own notice, never as
// markup, with the terminal's escape sequences taken out. A line whose text was not read says
// why, as the API says it, never as no line; and the count is the API's, over the jobs the person
// may see and nothing else.
import { Link } from "expo-router";
import { useState } from "react";
import { Pressable, StyleSheet, Text, View } from "react-native";

import type { Api } from "../api/client";
import type { components } from "../api/schema";
import { agoWords, grouped, plainText } from "../jobs/words";
import { Chips, colors, Hint, Loading, Refused, Screen, Title, ToolbarField } from "../ui/kit";
import { useLoad } from "../ui/load";
import { radius, space, type } from "../ui/theme";
import { bucketWords, stretchWords } from "./overview";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

export type LogSearch = components["schemas"]["api.LogSearch"];
export type LogSearchLine = components["schemas"]["api.LogSearchLine"];
type Histogram = components["schemas"]["api.LogHistogram"];

// The histogram's drawing size; it is drawn to the page's width.
const hw = 720;
const hh = 48;

// busiestWords says the stretch the most matches reached the control plane in, for a screen reader.
export function busiestWords(h: Histogram, since: string, window: string): string {
  const counts = h.counts ?? [];
  let at = -1;
  counts.forEach((c, i) => {
    if (c > 0 && (at < 0 || c > counts[at]!)) {
      at = i;
    }
  });
  if (at < 0) {
    return "no match in any stretch";
  }
  const start = new Date(new Date(since).getTime() + at * h.bucket_ms).toISOString();
  // THE LAST STRETCH HOLDS ANY LINE THAT ARRIVED AFTER THE WINDOW'S END too.
  const later = at === counts.length - 1 ? " and after" : "";

  return `most matches ${stretchWords(start, h.bucket_ms, window)}${later}: ${grouped(counts[at]!)}`;
}

// MatchHistogram is when the matches reached the control plane, stretch by stretch of the window.
function MatchHistogram({ found }: { found: LogSearch }) {
  const h = found.histogram;
  const counts = h.counts ?? [];
  const n = counts.length;
  if (n === 0 || found.matches === 0) {
    return null;
  }
  const step = hw / n;
  const top = Math.max(1, ...counts);
  const cut = found.at_least || found.partial;

  return (
    <View style={styles.histogram}>
      <View style={styles.histogramHead}>
        <Text style={styles.summaryText}>{`when they reached billet, in stretches of ${h.bucket_ms >= 6 * 3_600_000 ? "6 hours" : "an hour"} · top ${grouped(top)}`}</Text>
        {cut ? (
          <Hint about="a cut histogram">This search stopped counting at its bound or is partial, so any stretch may hold more matches than it shows: the search reads lines in its own order, not as they arrived, and a job it left out may have written in any.</Hint>
        ) : null}
      </View>
      <View
        role="img"
        aria-label={`Matches over the window: ${busiestWords(h, found.since, found.window)}. The last stretch also holds lines that arrived after the window ended.`}
        style={styles.plot}
      >
        <svg width="100%" height={hh} viewBox={`0 0 ${hw} ${hh}`} preserveAspectRatio="none" aria-hidden>
          {counts.map((c, i) => {
            if (c <= 0) {
              return null;
            }
            // A STRETCH THAT MATCHED IS SEEN, however few beside the busiest.
            const bh = Math.max(1, (c / top) * (hh - 4));

            return <rect key={i} data-part={`stretch-${i}`} x={i * step + step * 0.15} y={hh - bh} width={step * 0.7} height={bh} style={{ fill: colors.accent }} />;
          })}
        </svg>
      </View>
      <View style={styles.axis}>
        <Text style={styles.axisText}>{bucketWords(found.since, found.window)}</Text>
        <Text style={styles.axisText}>{`${bucketWords(found.until, found.window)}; the last bar holds later lines too`}</Text>
      </View>
    </View>
  );
}

const windowChoices = [
  { value: "24h", title: "24h" },
  { value: "7d", title: "7d" },
] as const;

const levelChoices = [
  { value: "", title: "Any" },
  { value: "error", title: "Errors" },
  { value: "warning", title: "Warnings" },
  { value: "other", title: "Other" },
] as const;

// A Search is what was asked: nothing is asked until a query is given.
export interface Search {
  q: string;
  repository: string;
  level: string;
  window: string;
}

const systemNow = () => new Date();

export function LogSearchScreen({ api, ask, now = systemNow }: { api: Api; ask: Ask; now?: () => Date }) {
  const [draft, setDraft] = useState({ q: "", repository: "" });
  const [asked, setAsked] = useState<Search>({ q: "", repository: "", level: "", window: "24h" });

  // A SEARCH ALREADY SHOWN is never asked for again, since its results are keyed by what was
  // asked: a person searches ten times a minute.
  const apply = () => setAsked((a) => ({ ...a, q: draft.q.trim(), repository: draft.repository.trim() }));
  const choose = (change: Partial<Search>) =>
    setAsked((a) => (Object.entries(change).every(([k, v]) => a[k as keyof Search] === v) ? a : { ...a, ...change }));

  return (
    <Screen>
      <View style={styles.header}>
        <View style={styles.titleRow}>
          <Title>Logs</Title>
          <Hint about="this search">
            {
              'Finds the lines of the logs of the jobs you may see that started in the window. Terms are separated by spaces and each must be in the line; "double quotes" make a phrase and a leading minus excludes a term. Each term needs at least three characters. A line\'s text is read from the node that ran its job.'
            }
          </Hint>
        </View>
        <Link href="/jobs" style={styles.link}>
          Jobs
        </Link>
      </View>
      <View style={styles.toolbar}>
        <ToolbarField
          label="Search the logs"
          value={draft.q}
          onChange={(q) => setDraft({ ...draft, q })}
          onApply={apply}
          placeholder='error -timeout "exit code 1"'
          width={320}
        />
        <ToolbarField
          label="Repository"
          value={draft.repository}
          onChange={(repository) => setDraft({ ...draft, repository })}
          onApply={apply}
          placeholder="owner/name"
        />
        <Chips label="Level" options={levelChoices} chosen={asked.level} onChoose={(level) => choose({ level })} />
        <Chips label="Window" options={windowChoices} chosen={asked.window} onChoose={(window) => choose({ window })} />
        <Pressable role="button" onPress={apply} style={styles.go}>
          <Text style={styles.goText}>Search</Text>
        </Pressable>
      </View>
      {asked.q === "" ? (
        <Text style={styles.empty}>Search for a term the lines of your jobs' logs hold.</Text>
      ) : (
        <Results key={JSON.stringify(asked)} asked={asked} api={api} ask={ask} now={now} />
      )}
    </Screen>
  );
}

function Results({ asked, api, ask, now }: { asked: Search; api: Api; ask: Ask; now: () => Date }) {
  const [found, reload] = useLoad(
    () =>
      ask(
        api.GET("/api/v1/logs/search", {
          params: {
            query: {
              q: asked.q,
              window: asked.window,
              ...(asked.repository ? { repository: asked.repository } : {}),
              ...(asked.level ? { level: asked.level } : {}),
            },
          },
        }),
      ),
    [],
  );

  switch (found.state) {
    case "loading":
      return <Loading />;
    case "refused":
      return found.refusal.status === 400 || found.refusal.status === 501 ? (
        <Text style={styles.said}>{found.refusal.message}</Text>
      ) : (
        <Refused refusal={found.refusal} retry={reload} />
      );
    case "ok":
      return <Found found={found.value} now={now()} />;
  }
}

// matchWords is how many lines matched, as the API counted them; a count the API says may be inexact
// says so, never shown as an exact one.
export function matchWords(s: Pick<LogSearch, "matches" | "at_least" | "matches_inexact">): string {
  const n = `${grouped(s.matches)}${s.at_least ? "+" : ""}`;
  const words = s.matches === 1 && !s.at_least ? "1 line" : `${n} lines`;

  return s.matches_inexact ? `${words}, count may be inexact` : words;
}

// unreadWords is why a line's text is not shown, in the API's closed set.
export function unreadWords(unread: string): string {
  switch (unread) {
    case "node_away":
      return "text not read: its node cannot be asked now";
    case "not_held":
      return "text not read: its node no longer keeps this job's log";
    case "not_in_time":
      return "text not read in time";
    default:
      return "text could not be read";
  }
}

function Found({ found, now }: { found: LogSearch; now: Date }) {
  const lines = found.lines ?? [];

  return (
    <View style={styles.body}>
      <View style={styles.summary}>
        <Text style={styles.summaryText}>{`${matchWords(found)} · last ${found.window}`}</Text>
        {found.partial ? (
          <>
            <Text style={styles.partial}>partial</Text>
            <Hint about="a partial search">
              A bound stopped this search before it read every line: the jobs you may see in the window are more than one read takes, or the search read as many lines as one
              search reads, or ran out of time. Narrow it by repository or level, or search the last day.
            </Hint>
          </>
        ) : null}
        <Hint about="what these lines are">{found.notice}</Hint>
      </View>
      <MatchHistogram found={found} />
      {lines.length === 0 ? <Text style={styles.empty}>No line of a job you may see matched.</Text> : null}
      {lines.length > 0 ? (
        <View style={styles.list}>
          {lines.map((l) => (
            <FoundLine key={`${l.lease}/${l.line}`} line={l} now={now} />
          ))}
        </View>
      ) : null}
    </View>
  );
}

function FoundLine({ line, now }: { line: LogSearchLine; now: Date }) {
  const tone = line.level === "error" ? colors.bad : line.level === "warning" ? colors.warn : colors.lineStrong;

  return (
    <View style={styles.row} aria-label={`${line.job} in ${line.repository}, line ${line.line}`}>
      <View style={[styles.mark, { backgroundColor: tone }]} />
      <View style={styles.meta}>
        <View style={styles.metaRow}>
          <Link href={{ pathname: "/jobs/[lease]", params: { lease: line.lease } }} style={styles.job}>
            {line.job || line.lease.slice(0, 8)}
          </Link>
          <Text numberOfLines={1} style={styles.detail}>
            {[line.repository, plainText(line.step_name), `line ${line.line}`, agoWords(line.received_at, now)].filter((w) => w !== "").join(" · ")}
          </Text>
        </View>
        {line.unread === "" ? <Text style={styles.text}>{plainText(line.text)}</Text> : <Text style={styles.unread}>{unreadWords(line.unread)}</Text>}
      </View>
    </View>
  );
}

const styles = StyleSheet.create({
  header: { flexDirection: "row", flexWrap: "wrap", justifyContent: "space-between", alignItems: "center", gap: space.s, zIndex: 3 },
  titleRow: { flexDirection: "row", alignItems: "center", gap: space.s },
  link: { fontSize: 13, color: colors.accent },
  toolbar: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: space.s, zIndex: 2 },
  go: { paddingHorizontal: space.m, paddingVertical: 5, borderRadius: radius, backgroundColor: colors.accent },
  goText: { fontSize: type.small, fontWeight: "600", color: colors.accentInk },
  body: { gap: space.m },
  summary: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: space.s, zIndex: 1 },
  summaryText: { fontSize: type.small, color: colors.text2, fontFamily: type.mono },
  partial: { fontSize: type.small, fontWeight: "600", color: colors.warn },
  histogram: { gap: space.xs },
  histogramHead: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: space.s, zIndex: 1 },
  plot: { borderWidth: 1, borderColor: colors.line, borderRadius: radius, overflow: "hidden", backgroundColor: colors.raise },
  axis: { flexDirection: "row", justifyContent: "space-between" },
  axisText: { fontSize: type.small, color: colors.muted },

  said: { fontSize: type.body, color: colors.warn },
  empty: { fontSize: type.small, color: colors.muted },
  list: { borderWidth: 1, borderColor: colors.line, borderRadius: radius, backgroundColor: colors.raise },
  row: { flexDirection: "row", gap: space.s, paddingVertical: 6, paddingHorizontal: space.m, borderBottomWidth: 1, borderBottomColor: colors.line },
  mark: { width: 3, borderRadius: 1 },
  meta: { flexGrow: 1, flexShrink: 1, flexBasis: 0, minWidth: 0, gap: 2 },
  metaRow: { flexDirection: "row", alignItems: "baseline", gap: space.s, minWidth: 0 },
  job: { fontSize: 13, fontWeight: "600", color: colors.accent, flexShrink: 0 },
  detail: { fontSize: type.small, color: colors.muted, flexShrink: 1, minWidth: 0 },
  text: { fontSize: 12, color: colors.text, fontFamily: type.mono },
  unread: { fontSize: 12, color: colors.muted, fontStyle: "italic" },
});
