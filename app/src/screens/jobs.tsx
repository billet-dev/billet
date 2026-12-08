// The jobs a person may see, newest first, narrowed by what the API's list takes and paged by its
// cursor. Who may see which job is the API's: a job of a repository the person may not see is
// never in a page, and a page the API could not read is said as could-not-tell, never as none.
import { Link } from "expo-router";
import { useRef, useState } from "react";
import { Pressable, StyleSheet, Text, useWindowDimensions, View } from "react-native";

import type { Api } from "../api/client";
import { Refusal } from "../api/client";
import { durationWords, refWords, runUrl, stateWord, when, windowOf, windows, workflowOf, type Job } from "../jobs/words";
import { spanTop, WaitRunBar } from "../ui/charts";
import { Body, Button, Choice, colors, Input, Loading, OutLink, Refused, Row, Screen, Title } from "../ui/kit";
import { useLoad } from "../ui/load";
import { jobStatus, StatusMark, toneOf, type StatusKind } from "../ui/status";
import { radius, space, type } from "../ui/theme";

// pageSize is how many jobs one page asks for.
export const pageSize = 50;

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

// Filters are what the list is narrowed by, each as the API's parameter takes it; empty narrows
// nothing.
export interface Filters {
  repository: string;
  workflow: string;
  tier: string;
  days: string;
}

const noFilters: Filters = { repository: "", workflow: "", tier: "", days: "7" };

function asRefusal(err: unknown): Refusal {
  return err instanceof Refusal ? err : new Refusal(0, "failed", "The jobs could not be asked for.");
}

// Pages is what the list holds: every job read so far, where to continue, and whether the last
// page came back short with a cursor, which is a scan that stopped before it filled.
interface Pages {
  jobs: Job[];
  cursor: string;
  short: boolean;
}

export function JobsScreen({ api, ask, now = () => new Date() }: { api: Api; ask: Ask; now?: () => Date }) {
  const [draft, setDraft] = useState<Filters>(noFilters);
  const [asked, setAsked] = useState<{ filters: Filters; since: string; until: string }>(() => ({
    filters: noFilters,
    ...windowOf(Number(noFilters.days), now()),
  }));
  const [more, setMore] = useState<Pages | null>(null);
  const [view, setView] = useState<ListView>("Jobs");
  const [moreBusy, setMoreBusy] = useState(false);
  const [moreRefusal, setMoreRefusal] = useState<Refusal | null>(null);
  // generation counts the list's loads from its first page, so an answer to More asked of an
  // earlier load (other filters, or a list read again) is dropped rather than appended to this one.
  const generation = useRef(0);

  const query = (cursor: string) => ({
    ...(asked.filters.repository ? { repository: asked.filters.repository } : {}),
    ...(asked.filters.workflow ? { workflow: asked.filters.workflow } : {}),
    ...(asked.filters.tier ? { tier: asked.filters.tier } : {}),
    since: asked.since,
    until: asked.until,
    limit: pageSize,
    ...(cursor ? { cursor } : {}),
  });

  const [first, reload] = useLoad(async () => {
    generation.current++;
    setMore(null);
    setMoreBusy(false);
    setMoreRefusal(null);
    const page = await ask(api.GET("/api/v1/jobs", { params: { query: query("") } }));

    return { jobs: page.jobs ?? [], cursor: page.next_cursor, short: (page.jobs ?? []).length < pageSize };
  }, [asked]);

  // THE COUNTS OF THE LIST'S REPOSITORY, TIER AND DAYS, read beside it and never in its way: a
  // count that cannot be read is said under the filters, and the list is shown whatever became of
  // it. Their window ends when the control plane read it, up to a minute before the list's.
  const [counts, recount] = useLoad(
    () =>
      ask(
        api.GET("/api/v1/jobs/counts", {
          params: {
            query: {
              window: countsWindow[asked.filters.days as (typeof windows)[number]],
              ...(asked.filters.repository ? { repository: asked.filters.repository } : {}),
              ...(asked.filters.tier ? { tier: asked.filters.tier } : {}),
            },
          },
        }),
      ),
    [asked],
  );

  const apply = () => {
    const filters = { ...draft, repository: draft.repository.trim(), workflow: draft.workflow.trim(), tier: draft.tier.trim() };
    setAsked({ filters, ...windowOf(Number(filters.days), now()) });
  };

  const pages: Pages | null = more ?? (first.state === "ok" ? first.value : null);

  const loadMore = () => {
    if (!pages || pages.cursor === "") {
      return;
    }
    const mine = generation.current;
    setMoreBusy(true);
    setMoreRefusal(null);
    ask(api.GET("/api/v1/jobs", { params: { query: query(pages.cursor) } })).then(
      (page) => {
        if (mine !== generation.current) {
          return;
        }
        const jobs = page.jobs ?? [];
        setMore({ jobs: [...pages.jobs, ...jobs], cursor: page.next_cursor, short: jobs.length < pageSize });
        setMoreBusy(false);
      },
      (err: unknown) => {
        if (mine !== generation.current) {
          return;
        }
        setMoreRefusal(asRefusal(err));
        setMoreBusy(false);
      },
    );
  };

  return (
    <Screen>
      <View style={styles.header}>
        <Title>Jobs</Title>
        <Link href="/jobs/stats" style={styles.link}>
          How long jobs waited and ran, by tier
        </Link>
      </View>
      <View style={styles.filters}>
        <View style={styles.filterRow}>
          <View style={styles.filter}>
            <Input label="Repository" value={draft.repository} onChange={(v) => setDraft({ ...draft, repository: v })} placeholder="owner/name" />
          </View>
          <View style={[styles.filter, styles.wide]}>
            <Input
              label="Workflow"
              value={draft.workflow}
              onChange={(v) => setDraft({ ...draft, workflow: v })}
              placeholder="owner/name/.github/workflows/ci.yml, @ref for one ref"
            />
          </View>
          <View style={styles.filter}>
            <Input label="Tier" value={draft.tier} onChange={(v) => setDraft({ ...draft, tier: v })} />
          </View>
        </View>
        <View style={styles.filterRow}>
          <Choice
            label="Assigned in the last (days)"
            options={windows}
            chosen={[draft.days]}
            onChoose={(days) => setDraft({ ...draft, days })}
          />
          <Row>
            <Button title="Show" kind="primary" onPress={apply} />
            <Button
              title="Clear"
              onPress={() => {
                setDraft(noFilters);
                setAsked({ filters: noFilters, ...windowOf(Number(noFilters.days), now()) });
              }}
            />
          </Row>
        </View>
      </View>

      {counts.state === "ok" ? (
        <CountsStrip counts={counts.value} byWorkflow={asked.filters.workflow !== ""} />
      ) : null}
      {counts.state === "loading" ? <Text style={styles.detail}>Counting…</Text> : null}
      {counts.state === "refused" ? <Refused refusal={counts.refusal} retry={recount} /> : null}
      {first.state === "loading" ? <Loading /> : null}
      {first.state === "refused" ? <Refused refusal={first.refusal} retry={reload} /> : null}
      {pages ? <JobListView pages={pages} view={view} onView={setView} /> : null}
      {moreRefusal ? <Refused refusal={moreRefusal} retry={loadMore} /> : null}
      {pages && pages.cursor !== "" ? (
        <Button title={moreBusy ? "Reading…" : "More"} disabled={moreBusy} onPress={loadMore} />
      ) : null}
    </Screen>
  );
}

// countsWindow is the counts' window for the days the list was asked over.
export const countsWindow: Record<(typeof windows)[number], string> = { "1": "24h", "7": "7d", "30": "30d" };

// spanWords is a counts' window in words, from the window the answer says it counted.
export function spanWords(window: string): string {
  switch (window) {
    case "24h":
      return "the last day";
    case "7d":
      return "the last 7 days";
    case "30d":
      return "the last 30 days";
    default:
      return `a window of ${window}`;
  }
}

// countOrder is the order a count's kinds are said in: what needs a look first.
const countOrder: StatusKind[] = ["failed", "running", "waiting", "ok", "cancelled", "ended", "unknown"];

export type Counts = { window: string; since: string; until: string; partial: boolean; jobs: number; states: { state: string; result: string; jobs: number }[] | null };

// countsByKind is a count's jobs by the mark the list gives each, in countOrder; a kind no job
// is in is left out.
export function countsByKind(c: Counts): [StatusKind, number][] {
  const by = new Map<StatusKind, number>();
  for (const s of c.states ?? []) {
    const k = jobStatus(s.state, s.result);
    by.set(k, (by.get(k) ?? 0) + s.jobs);
  }
  const order = [...countOrder, ...[...by.keys()].filter((k) => !countOrder.includes(k))];

  return order.filter((k) => by.has(k)).map((k) => [k, by.get(k)!]);
}

function CountsStrip({ counts, byWorkflow }: { counts: Counts; byWorkflow: boolean }) {
  const kinds = countsByKind(counts);
  const span = spanWords(counts.window);

  return (
    <View style={styles.countsStrip}>
      <View style={styles.countsLine}>
        <Text style={styles.countsTotal}>
          {`${counts.partial ? "At least " : ""}${counts.jobs} ${counts.jobs === 1 ? "job" : "jobs"} assigned in ${span}`}
        </Text>
        {kinds.map(([k, n]) => (
          <View key={k} style={styles.count}>
            <StatusMark kind={k} />
            <Text style={styles.detail}>{`${n} ${countWords[k]}`}</Text>
          </View>
        ))}
      </View>
      <Text style={styles.detail}>
        {`Counted as of ${when(counts.until)}, shared for a minute.`}
        {counts.partial ? " The window held more jobs than one count reads, so each is at least what it says." : ""}
        {byWorkflow ? " Counts are of every workflow; the list below is narrowed to one." : ""}
      </Text>
    </View>
  );
}

// stackFrom is the narrowest list a row is laid out across rather than stacked in.
const stackFrom = 760;

// countWords is how a run's count of each kind is said.
const countWords: Record<StatusKind, string> = {
  waiting: "waiting",
  running: "running",
  busy: "busy",
  ok: "succeeded",
  failed: "failed",
  cancelled: "cancelled",
  ended: "ended, no result recorded",
  paused: "paused",
  attention: "needing attention",
  off: "off",
  unknown: "with a result not known",
};

// runWords names a run and its attempt. Jobs whose attempt is not recorded are one group, which
// may hold more than one attempt, and is never read as the first.
export function runWords(run: number, attempt: number): string {
  return `Run ${run}, ${attempt > 0 ? `attempt ${attempt}` : "attempts not recorded yet"}`;
}

// A Run is the jobs of the list that ran in one attempt of one workflow run, in the list's order,
// or those of one run whose attempt GitHub's record has not given yet; a job with no run recorded
// is a group of its own.
export interface Run {
  key: string;
  repository: string;
  run: number;
  attempt: number;
  jobs: Job[];
}

// runsOf groups the loaded jobs by the run attempt they ran in, each group where its newest job
// is: never two jobs no run is known for, whose run of 0 says nothing they share.
export function runsOf(jobs: Job[]): Run[] {
  const out: Run[] = [];
  const at = new Map<string, Run>();
  for (const job of jobs) {
    if (job.run_id <= 0) {
      out.push({ key: `lease:${job.lease}`, repository: job.repository, run: 0, attempt: 0, jobs: [job] });
      continue;
    }
    const key = `${job.repository.toLowerCase()}#${job.run_id}#${job.run_attempt}`;
    const run = at.get(key);
    if (run) {
      run.jobs.push(job);
    } else {
      const made = { key, repository: job.repository, run: job.run_id, attempt: job.run_attempt, jobs: [job] };
      at.set(key, made);
      out.push(made);
    }
  }

  return out;
}

const views = ["Jobs", "By run"] as const;
type ListView = (typeof views)[number];

function JobListView({ pages, view, onView }: { pages: Pages; view: ListView; onView: (v: ListView) => void }) {
  const { width } = useWindowDimensions();
  const stacked = width < stackFrom;
  // ONE SCALE FOR EVERY BAR LOADED, so a long wait stands out against its neighbours.
  const top = spanTop(pages.jobs.map((j) => ({ wait: j.wait_ms, run: j.run_ms })));

  return (
    <View style={styles.list}>
      {pages.jobs.length === 0 && pages.cursor === "" ? (
        <Body muted>No job you may see was assigned in this window.</Body>
      ) : null}
      {pages.jobs.length > 0 ? (
        <View style={styles.toolbar}>
          <Choice label="View" options={views} chosen={[view]} onChoose={(v) => onView(v as ListView)} />
          <Legend top={top} />
        </View>
      ) : null}
      {view === "Jobs" ? (
        <View style={styles.table}>
          {pages.jobs.map((job) => (
            <JobRow key={job.lease} job={job} top={top} stacked={stacked} />
          ))}
        </View>
      ) : (
        <>
          {pages.jobs.length > 0 ? (
            <Body muted>
              Grouped from the jobs loaded here, each run attempt once, and those whose attempt GitHub's record has not given yet apart; More loads further jobs into their runs.
            </Body>
          ) : null}
          {runsOf(pages.jobs).map((run) => (
            <RunGroup key={run.key} run={run} top={top} stacked={stacked} />
          ))}
        </>
      )}
      {pages.short && pages.cursor !== "" ? (
        <Body muted>The control plane stopped looking before this page was full, so there may be more.</Body>
      ) : null}
    </View>
  );
}

function Legend({ top }: { top: number }) {
  const swatch = (parts: { tone: string; tall: boolean }[], word: string) => (
    <View style={styles.legendItem}>
      <svg width={12 * parts.length - 2} height={8} viewBox={`0 0 ${12 * parts.length - 2} 8`} aria-hidden>
        {parts.map((p, i) => (
          <rect key={i} x={i * 12} y={p.tall ? 0.5 : 2} width={10} height={p.tall ? 7 : 4} style={{ fill: p.tone }} />
        ))}
      </svg>
      <Text style={styles.muted}>{word}</Text>
    </View>
  );

  return (
    <View style={styles.legend}>
      {swatch([{ tone: colors.warn, tall: false }], "waited")}
      {swatch(
        [
          { tone: colors.ok, tall: true },
          { tone: colors.bad, tall: true },
        ],
        "ran, in its state's colour",
      )}
      {top > 0 ? <Text style={styles.muted}>{`bars to ${durationWords(top)}, the longest loaded`}</Text> : null}
    </View>
  );
}

// shortSha is a commit as people read it; none where none is recorded.
export function shortSha(sha: string | undefined): string {
  return (sha ?? "").slice(0, 7);
}

function JobRow({ job, top, stacked }: { job: Job; top: number; stacked: boolean }) {
  const workflow = workflowOf(job.workflow_ref);
  const kind: StatusKind = jobStatus(job.state, job.result);
  const where = [job.head_branch, shortSha(job.head_sha)].filter((w) => w !== "").join(" · ");
  const state = (
    <Text style={[styles.state, { color: toneOf(kind) }]}>
      {stateWord(job.state)}
      {job.result ? ` · ${job.result}` : ""}
    </Text>
  );

  return (
    <Link href={{ pathname: "/jobs/[lease]", params: { lease: job.lease } }} asChild>
      <Pressable role="link" style={StyleSheet.flatten([styles.row, stacked ? styles.rowStacked : null])}>
        <View style={StyleSheet.flatten([styles.cellName, stacked ? styles.cellStacked : null])}>
          <View style={styles.nameLine}>
            <StatusMark kind={kind} />
            <Text style={styles.name}>{job.job_name || "(no name recorded)"}</Text>
            {stacked ? <View style={styles.stateBeside}>{state}</View> : null}
          </View>
          <Text style={styles.detail}>
            {workflow.file || "(no workflow recorded)"}
            {workflow.ref ? ` @ ${refWords(workflow.ref)}` : ""}
          </Text>
        </View>
        <View style={StyleSheet.flatten([styles.cellWhere, stacked ? styles.cellStacked : null])}>
          <Text style={styles.repo}>{job.repository || "(no repository recorded)"}</Text>
          {where ? <Text style={styles.mono}>{where}</Text> : null}
        </View>
        <View style={StyleSheet.flatten([styles.cellTime, stacked ? styles.cellStacked : null])}>
          <WaitRunBar wait={job.wait_ms} run={job.run_ms} top={top} tone={toneOf(kind)} />
          <Text style={styles.detail}>{`tier ${job.tier} · waited ${durationWords(job.wait_ms)} · ran ${durationWords(job.run_ms)}`}</Text>
        </View>
        {stacked ? null : <View style={styles.cellState}>{state}</View>}
      </Pressable>
    </Link>
  );
}

function RunGroup({ run, top, stacked }: { run: Run; top: number; stacked: boolean }) {
  const first = run.jobs[0]!;
  const workflow = workflowOf(first.workflow_ref);
  // THE FIRST JOB THAT HAS EACH, since a run's newest job may not have GitHub's record yet.
  const branch = run.jobs.find((j) => j.head_branch)?.head_branch ?? "";
  const sha = run.jobs.find((j) => j.head_sha)?.head_sha ?? "";
  const url = runUrl(run.repository, run.run, run.attempt);
  const counts = new Map<StatusKind, number>();
  for (const job of run.jobs) {
    const k = jobStatus(job.state, job.result);
    counts.set(k, (counts.get(k) ?? 0) + 1);
  }
  const where = [branch, shortSha(sha)].filter((w) => w !== "").join(" · ");

  return (
    <View style={styles.group}>
      <View style={styles.groupHead}>
        <View style={styles.groupTitle}>
          <Text style={styles.name}>{run.run > 0 ? workflow.file || "(no workflow recorded)" : "No run recorded"}</Text>
          <Text style={styles.detail}>
            {run.repository || "(no repository recorded)"}
            {where ? ` · ${where}` : ""}
          </Text>
        </View>
        <View style={styles.counts}>
          {[...counts.entries()].map(([k, n]) => (
            <View key={k} style={styles.count}>
              <StatusMark kind={k} />
              <Text style={styles.detail}>{`${n} ${countWords[k]}`}</Text>
            </View>
          ))}
          {url ? <OutLink href={url}>{runWords(run.run, run.attempt)}</OutLink> : null}
        </View>
      </View>
      <View style={styles.table}>
        {run.jobs.map((job) => (
          <JobRow key={job.lease} job={job} top={top} stacked={stacked} />
        ))}
      </View>
    </View>
  );
}

const styles = StyleSheet.create({
  header: { flexDirection: "row", flexWrap: "wrap", justifyContent: "space-between", alignItems: "baseline", gap: space.s },
  link: { fontSize: type.body, color: colors.accent, textDecorationLine: "underline" },
  filters: {
    gap: space.m,
    padding: space.m,
    borderWidth: 1,
    borderColor: colors.line,
    borderRadius: radius,
    backgroundColor: colors.panel,
  },
  filterRow: { flexDirection: "row", flexWrap: "wrap", gap: space.m, alignItems: "flex-end", justifyContent: "space-between" },
  filter: { flexGrow: 1, flexBasis: 180, minWidth: 160 },
  wide: { flexGrow: 2, flexBasis: 320 },
  list: { gap: space.m },
  toolbar: { flexDirection: "row", flexWrap: "wrap", gap: space.m, alignItems: "flex-end", justifyContent: "space-between" },
  legend: { flexDirection: "row", flexWrap: "wrap", gap: space.m, alignItems: "center", flexShrink: 1 },
  legendItem: { flexDirection: "row", gap: 6, alignItems: "center" },
  table: { borderWidth: 1, borderColor: colors.line, borderRadius: radius, overflow: "hidden", backgroundColor: colors.raise },
  row: {
    flexDirection: "row",
    alignItems: "center",
    gap: space.l,
    paddingVertical: 10,
    paddingHorizontal: space.m,
    borderTopWidth: 1,
    borderTopColor: colors.line,
    marginTop: -1,
  },
  rowStacked: { flexDirection: "column", alignItems: "stretch", gap: 6 },
  // LONGHANDS ONLY, never flex: a stacked row's cells override them, and a shorthand beside its
  // longhands in one inline style is left behind when the row widens again.
  cellName: { flexGrow: 3, flexShrink: 1, flexBasis: 0, minWidth: 0, gap: 2 },
  nameLine: { flexDirection: "row", alignItems: "center", gap: space.s },
  cellWhere: { flexGrow: 2, flexShrink: 1, flexBasis: 0, minWidth: 0, gap: 2 },
  cellTime: { flexGrow: 3, flexShrink: 1, flexBasis: 0, minWidth: 0, gap: 2 },
  cellState: { flex: 1.4, minWidth: 0, alignItems: "flex-end" },
  stateBeside: { flex: 1, alignItems: "flex-end" },
  cellStacked: { flexGrow: 0, flexShrink: 0, flexBasis: "auto" },
  name: { fontSize: type.body, fontWeight: "600", color: colors.text },
  repo: { fontSize: 13, color: colors.text2 },
  mono: { fontSize: type.small, color: colors.muted, fontFamily: type.mono },
  state: { fontSize: 13, fontWeight: "500", textAlign: "right" },
  detail: { fontSize: type.small, color: colors.muted },
  muted: { fontSize: type.small, color: colors.muted },
  group: { gap: space.s },
  groupHead: { flexDirection: "row", flexWrap: "wrap", justifyContent: "space-between", alignItems: "flex-end", gap: space.s },
  groupTitle: { gap: 2 },
  counts: { flexDirection: "row", flexWrap: "wrap", gap: space.m, alignItems: "center" },
  count: { flexDirection: "row", gap: 4, alignItems: "center" },
  countsStrip: { gap: 4 },
  countsLine: { flexDirection: "row", flexWrap: "wrap", gap: space.m, alignItems: "center" },
  countsTotal: { fontSize: type.body, fontWeight: "600", color: colors.text },
});
