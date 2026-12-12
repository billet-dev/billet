// The jobs a person may see, newest first, narrowed by what the API's list takes and paged by its
// cursor. Who may see which job is the API's: a job of a repository the person may not see is
// never in a page, and a page the API could not read is said as could-not-tell, never as none.
import { Link } from "expo-router";
import { useCallback, useEffect, useRef, useState } from "react";
import { Pressable, StyleSheet, Text, useWindowDimensions, View } from "react-native";

import type { Api } from "../api/client";
import { Refusal } from "../api/client";
import { customSpan, presets, presetSpan, type RangeKey, type Span } from "../jobs/range";
import { agoWords, durationWords, grouped, type Job, joulesWords, refWords, runUrl, shortDuration, when, workflowOf } from "../jobs/words";
import { spanTop, WaitRunBar } from "../ui/charts";
import { Body, Button, Chips, colors, Hint, Loading, OutLink, Refused, Screen, Title, ToolbarField } from "../ui/kit";
import { useLoad } from "../ui/load";
import { usePoll } from "../ui/poll";
import { jobStatus, StatusMark, toneOf, type StatusKind } from "../ui/status";
import { radius, space, type } from "../ui/theme";
import { JobsChart } from "./jobschart";

// pageSize is how many jobs one page asks for.
export const pageSize = 50;

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

// Filters are what the list is narrowed by, each as the API's parameter takes it; empty narrows
// nothing. range is a preset's name or custom, and from and to a custom range's ends as typed;
// state and result a status chip's.
export interface Filters {
  repository: string;
  workflow: string;
  tier: string;
  range: RangeKey;
  from: string;
  to: string;
  state: string;
  result: string;
}

const noFilters: Filters = { repository: "", workflow: "", tier: "", range: "7d", from: "", to: "", state: "", result: "" };

// spanOf is the window filters read a list over at now, or why they name none.
function spanOf(f: Filters, now: Date): Span | string {
  return f.range === "custom" ? customSpan(f.from, f.to) : (presetSpan(f.range, now) ?? "That window is not one the list is read over.");
}

const sameFilters = (a: Filters, b: Filters) => (Object.keys(a) as (keyof Filters)[]).every((k) => a[k] === b[k]);

function asRefusal(err: unknown): Refusal {
  return err instanceof Refusal ? err : new Refusal(0, "failed", "The jobs could not be asked for.");
}

// Pages is what the list holds: every job read so far, where to continue, and whether the last
// page came back short with a cursor, which is a scan that stopped before it filled.
interface Pages {
  jobs: Job[];
  cursor: string;
  short: boolean;
  // window is what the first page was read over, which More reads further over.
  window: { since: string; until: string };
}

// systemNow is the clock a list reads by when it is given none: one function, so a render never
// makes a new one for the live read to restart on.
const systemNow = () => new Date();

export function JobsScreen({ api, ask, now = systemNow }: { api: Api; ask: Ask; now?: () => Date }) {
  // THE CLOCK IN A REF: the live read takes it from here, so even a new clock each render never
  // restarts the poll and lets a read start over one still unanswered.
  const clock = useRef(now);
  clock.current = now;
  const [draft, setDraft] = useState<Filters>(noFilters);
  const [asked, setAsked] = useState<{ filters: Filters; since: string; until: string }>(() => ({
    filters: noFilters,
    ...(presetSpan(noFilters.range, now()) as Span),
  }));
  // rangeWhy is why the custom range typed is none, empty while it is one.
  const [rangeWhy, setRangeWhy] = useState("");
  const [more, setMore] = useState<Pages | null>(null);
  const [view, setView] = useState<ListView>("Jobs");
  const [moreBusy, setMoreBusy] = useState(false);
  const [moreRefusal, setMoreRefusal] = useState<Refusal | null>(null);
  // generation counts the list's loads from its first page, so an answer to More asked of an
  // earlier load (other filters, or a list read again) is dropped rather than appended to this one.
  const generation = useRef(0);

  // THE WINDOW A PAGE IS READ OVER: the one asked for, moved on to now by each live read, so More
  // reads further over the same window as the page it continues. Reset before the list's load
  // runs on a new ask, since that load runs in an effect declared after this one.
  const window = useRef({ since: asked.since, until: asked.until });
  useEffect(() => {
    window.current = { since: asked.since, until: asked.until };
  }, [asked]);

  const query = (cursor: string, over: { since: string; until: string }) => ({
    ...(asked.filters.repository ? { repository: asked.filters.repository } : {}),
    ...(asked.filters.workflow ? { workflow: asked.filters.workflow } : {}),
    ...(asked.filters.tier ? { tier: asked.filters.tier } : {}),
    ...(asked.filters.state ? { state: asked.filters.state as "waiting" } : {}),
    ...(asked.filters.result ? { result: asked.filters.result } : {}),
    since: over.since,
    until: over.until,
    limit: pageSize,
    ...(cursor ? { cursor } : {}),
  });

  const [first, reload, refreshFirst] = useLoad(async () => {
    generation.current++;
    setMore(null);
    setMoreBusy(false);
    setMoreRefusal(null);
    const over = { ...window.current };
    const page = await ask(api.GET("/api/v1/jobs", { params: { query: query("", over) } }));

    return { jobs: page.jobs ?? [], cursor: page.next_cursor, short: (page.jobs ?? []).length < pageSize, window: over };
  }, [asked]);

  // THE COUNTS OF THE LIST'S REPOSITORY, TIER AND WINDOW, read beside it and never in its way: a
  // count that cannot be read is said under the filters, and the list is shown whatever became of
  // it. Their window ends when the control plane read it, up to a minute before the list's. A
  // range of the person's own is counted by nothing: the counts are read over the presets alone.
  const custom = asked.filters.range === "custom";
  const [counts, recount, refreshCounts] = useLoad(
    (): Promise<Counts | null> =>
      custom
        ? Promise.resolve(null)
        : ask(
            api.GET("/api/v1/jobs/counts", {
              params: {
                query: {
                  window: asked.filters.range,
                  ...(asked.filters.repository ? { repository: asked.filters.repository } : {}),
                  ...(asked.filters.tier ? { tier: asked.filters.tier } : {}),
                },
              },
            }),
          ),
    // ONLY WHAT THE COUNTS ARE ASKED FOR: a status pressed narrows the list, not the counts.
    [custom, asked.filters.range, asked.filters.repository, asked.filters.tier],
  );

  // APPLIED AS IT IS GIVEN: a field when it is submitted or left, a window or a status as it is
  // pressed; filters the list already shows are not asked for again, and a custom range that is
  // none is said and asks nothing.
  const applyFilters = (next: Filters, keep?: Span) => {
    const filters = { ...next, repository: next.repository.trim(), workflow: next.workflow.trim(), tier: next.tier.trim() };
    if (keep) {
      if (!sameFilters(filters, asked.filters)) {
        setAsked({ filters, ...keep });
      }
      return;
    }
    const span = spanOf(filters, now());
    if (typeof span === "string") {
      setRangeWhy(filters.from === "" && filters.to === "" ? "" : span);
      return;
    }
    setRangeWhy("");
    if (sameFilters(filters, asked.filters)) {
      return;
    }
    setAsked({ filters, ...span });
  };
  const apply = () => applyFilters(draft);
  const choose = (change: Partial<Filters>) => {
    setDraft({ ...draft, ...change });
    applyFilters({ ...draft, ...change });
  };
  // narrow changes what the list shows by a chip or a count, from what it shows now, over the very
  // window it shows (never one moved on to now), whatever a range being typed says, which keeps
  // its own word.
  const narrow = (change: Partial<Filters>) => {
    setDraft({ ...draft, ...change });
    const shown = (more ?? (first.state === "ok" ? first.value : null))?.window ?? { since: asked.since, until: asked.until };
    applyFilters({ ...asked.filters, ...change }, shown);
  };
  const shownRange = asked.filters.range === "custom" ? `your range, ${asked.filters.from} to ${asked.filters.to}` : `the last ${asked.filters.range}`;
  const rangeTyped = draft.range !== asked.filters.range || (draft.range === "custom" && (draft.from !== asked.filters.from || draft.to !== asked.filters.to));
  const filtered = asked.filters.repository !== "" || asked.filters.workflow !== "" || asked.filters.tier !== "" || asked.filters.state !== "";

  const pages: Pages | null = more ?? (first.state === "ok" ? first.value : null);

  // LIVE WHILE IT SHOWS THE NEWEST PAGE ALONE: its first page read again every 30 s over the window
  // moved on to now, and the counts every minute, as the control plane shares them; never a new read
  // over one unanswered, never while the page is hidden, and not once More has read older pages,
  // whose window the newest would no longer meet.
  // NOR WHILE MORE IS READING, whose answer the newest page's read would drop.
  // A RANGE OF THE PERSON'S OWN IS NEVER LIVE: it ends where they said.
  const live = more === null && !moreBusy && first.state === "ok" && !custom;
  const refresh = useCallback(() => {
    window.current = presetSpan(asked.filters.range, clock.current()) ?? window.current;

    return refreshFirst();
  }, [asked, refreshFirst]);
  usePoll(live, refresh, livePeriod);
  usePoll(counts.state === "ok" && !custom, refreshCounts, countsPeriod);
  const stale = first.state === "ok" ? first.stale : undefined;

  const loadMore = () => {
    if (!pages || pages.cursor === "") {
      return;
    }
    const mine = generation.current;
    setMoreBusy(true);
    setMoreRefusal(null);
    ask(api.GET("/api/v1/jobs", { params: { query: query(pages.cursor, pages.window) } })).then(
      (page) => {
        if (mine !== generation.current) {
          return;
        }
        const jobs = page.jobs ?? [];
        setMore({ jobs: [...pages.jobs, ...jobs], cursor: page.next_cursor, short: jobs.length < pageSize, window: pages.window });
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
        <View style={styles.headRight}>
          {live && !stale ? (
            <View style={styles.live}>
              <View style={styles.liveDot} />
              <Text style={styles.liveText}>Live</Text>
              <Hint about="live" align="end">
                The newest jobs are read again every 30 seconds while this page is shown, and the counts every minute. More stops the list's reads, since older pages would no longer meet the newest; the counts go on.
              </Hint>
            </View>
          ) : null}
          {live && stale ? (
            <View style={styles.live}>
              <View style={[styles.liveDot, styles.staleDot]} />
              <Text style={[styles.liveText, styles.staleText]}>Not live</Text>
              <Hint about="why it is not live" align="end">
                {`The last read of the newest jobs failed, so what is shown is as it was; it is read again every 30 seconds. ${stale.message}`}
              </Hint>
            </View>
          ) : null}
          <Link href="/jobs/stats" style={styles.link}>
            Statistics
          </Link>
        </View>
      </View>
      <View style={styles.toolbar}>
        <ToolbarField label="Repository" value={draft.repository} onChange={(v) => setDraft({ ...draft, repository: v })} onApply={apply} placeholder="owner/name" />
        <ToolbarField label="Workflow" value={draft.workflow} onChange={(v) => setDraft({ ...draft, workflow: v })} onApply={apply} placeholder="workflow, @ref for one" width={240} />
        <ToolbarField label="Tier" value={draft.tier} onChange={(v) => setDraft({ ...draft, tier: v })} onApply={apply} placeholder="tier" width={110} />
        <Chips label="Assigned in the last" options={rangeChoices} chosen={draft.range} onChoose={(range) => choose({ range: range as RangeKey })} />
        {draft.range === "custom" ? (
          <>
            <ToolbarField label="From" value={draft.from} onChange={(v) => setDraft({ ...draft, from: v })} onApply={apply} placeholder="2026-12-10 09:00" width={150} />
            <ToolbarField label="To" value={draft.to} onChange={(v) => setDraft({ ...draft, to: v })} onApply={apply} placeholder="2026-12-11" width={150} />
          </>
        ) : null}
        {filtered ? (
          <Pressable
            role="button"
            onPress={() => {
              // THE WINDOW STAYS: Clear clears what narrows the window, not the window.
              const kept = { range: asked.filters.range, from: asked.filters.from, to: asked.filters.to };
              setDraft({ ...noFilters, ...kept });
              applyFilters({ ...noFilters, ...kept });
            }}
          >
            <Text style={styles.link}>Clear</Text>
          </Pressable>
        ) : null}
        <Hint about="the filters" align="end">
          A repository is owner/name, compared without case. A workflow is owner/name/.github/workflows/file.yml, with @ref for one ref. A field applies when you press Enter or leave it; a window at once. A custom range is a day or a day and a time at each end, in your own time zone, and is read once, never live.
        </Hint>
      </View>
      {rangeWhy !== "" ? <Text style={styles.why}>{rangeWhy}</Text> : null}
      {rangeTyped ? <Text style={styles.muted}>{`Showing ${shownRange} until the range is entered.`}</Text> : null}
      <FilterChips filters={asked.filters} onClear={(change) => narrow(change)} />

      {custom ? <Text style={styles.muted}>The counts are kept for the last hour, six hours, day, week and month, not for a range of your own.</Text> : null}
      {!custom && counts.state === "ok" && counts.value ? (
        <CountsStrip counts={counts.value} byWorkflow={asked.filters.workflow !== ""} chosen={{ state: asked.filters.state, result: asked.filters.result }} onChoose={(status) => narrow(status)} />
      ) : null}
      {!custom && counts.state === "loading" ? <Text style={styles.muted}>Counting…</Text> : null}
      {!custom && counts.state === "refused" ? <Refused refusal={counts.refusal} retry={recount} /> : null}
      {pages && pages.jobs.length > 0 ? <JobsChart jobs={pages.jobs} since={pages.window.since} until={pages.window.until} /> : null}
      {first.state === "loading" ? <Loading /> : null}
      {first.state === "refused" ? <Refused refusal={first.refusal} retry={reload} /> : null}
      {pages ? <JobListView pages={pages} view={view} onView={setView} now={now()} /> : null}
      {moreRefusal ? <Refused refusal={moreRefusal} retry={loadMore} /> : null}
      {pages && pages.cursor !== "" ? (
        <Button title={moreBusy ? "Reading…" : "More"} disabled={moreBusy} onPress={loadMore} />
      ) : null}
    </Screen>
  );
}

// livePeriod and countsPeriod are how often a live list reads its newest page and its counts.
export const livePeriod = 30_000;
export const countsPeriod = 60_000;

// rangeChoices are the windows a list is read over, as the chips say them, and a range of the
// person's own.
const rangeChoices = [...presets.map((p) => ({ value: p.value, title: p.title })), { value: "custom", title: "Custom" }];

// statusFilterOf is the state and result a count's kind narrows the list to, read from the groups
// it counts: none where they are more than one (a result not known may be several of GitHub's
// words), since the list takes one.
export function statusFilterOf(c: Counts, kind: StatusKind): { state: string; result: string } | null {
  const pairs = new Set((c.states ?? []).filter((s) => jobStatus(s.state, s.result) === kind).map((s) => JSON.stringify([s.state, s.state === "finished" ? s.result : ""])));
  if (pairs.size !== 1) {
    return null;
  }
  const [state, result] = JSON.parse([...pairs][0]!) as [string, string];

  // A RESULT THE LIST CANNOT BE ASKED FOR (GitHub's word as the ledger keeps it verbatim, padded or
  // cased) offers no filter rather than one refused.
  return state !== "finished" || /^[a-z_]{1,32}$/.test(result) ? { state, result } : null;
}

// filterChips are the active filters, each with the words its chip says and what clears it.
export function filterChips(f: Filters): { key: string; words: string; clear: Partial<Filters> }[] {
  const out: { key: string; words: string; clear: Partial<Filters> }[] = [];
  if (f.repository) out.push({ key: "repository", words: `repository ${f.repository}`, clear: { repository: "" } });
  if (f.workflow) out.push({ key: "workflow", words: `workflow ${workflowOf(f.workflow).file || f.workflow}`, clear: { workflow: "" } });
  if (f.tier) out.push({ key: "tier", words: `tier ${f.tier}`, clear: { tier: "" } });
  if (f.state) out.push({ key: "status", words: `status ${countWords[jobStatus(f.state, f.result)]}`, clear: { state: "", result: "" } });

  return out;
}

// FilterChips are the list's active filters, each one pressed to let it go.
function FilterChips({ filters, onClear }: { filters: Filters; onClear: (change: Partial<Filters>) => void }) {
  const chips = filterChips(filters);
  if (chips.length === 0) {
    return null;
  }

  return (
    <View style={styles.filterChips} role="group" aria-label="Filters">
      {chips.map((c) => (
        <Pressable key={c.key} role="button" aria-label={`Stop filtering by ${c.words}`} onPress={() => onClear(c.clear)} style={styles.filterChip}>
          <Text style={styles.filterChipText}>{`${c.words}  ×`}</Text>
        </Pressable>
      ))}
    </View>
  );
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

function CountsStrip({
  counts,
  byWorkflow,
  chosen,
  onChoose,
}: {
  counts: Counts;
  byWorkflow: boolean;
  chosen: { state: string; result: string };
  onChoose: (status: { state: string; result: string }) => void;
}) {
  const kinds = countsByKind(counts);

  return (
    <View style={styles.countsLine}>
      <Text style={styles.countsTotal}>{`${counts.partial ? "At least " : ""}${grouped(counts.jobs)} ${counts.jobs === 1 ? "job" : "jobs"}`}</Text>
      <Text style={styles.muted}>{windowWords(counts.window)}</Text>
      {kinds.map(([k, n]) => {
        const status = statusFilterOf(counts, k);
        const on = status !== null && status.state === chosen.state && status.result === chosen.result;
        const body = (
          <>
            <StatusMark kind={k} />
            <Text style={styles.countText}>{`${grouped(n)} ${countWords[k]}`}</Text>
          </>
        );

        // A KIND THAT NAMES ONE STATE AND RESULT FILTERS THE LIST TO THEM, and pressed again lets it go.
        return status ? (
          <Pressable
            key={k}
            role="button"
            aria-pressed={on}
            aria-label={`${on ? "Stop showing only" : "Show only"} the jobs ${countWords[k]}`}
            onPress={() => onChoose(on ? { state: "", result: "" } : status)}
            style={[styles.count, styles.countButton, on ? styles.countOn : null]}
          >
            {body}
          </Pressable>
        ) : (
          <View key={k} style={styles.count}>
            {body}
          </View>
        );
      })}
      {byWorkflow ? <Text style={styles.muted}>all workflows</Text> : null}
      <Hint about="the counts" align="end">
        {`The jobs you may see that were assigned in the window, counted as of ${when(counts.until)} and shared by everyone for a minute.${counts.partial ? " The jobs you may see in the window are more than one count reads, so each count is at least what it says." : ""}${byWorkflow ? " The counts are of every workflow; the list below is narrowed to one." : ""}`}
      </Hint>
    </View>
  );
}

// windowWords is a counts' window as a chip says it: 24h, 7d or 30d.
export function windowWords(window: string): string {
  return `in ${window}`;
}

// stackFrom is the narrowest list a row is laid out across rather than stacked in.
export const stackFrom = 760;

// countWords is how a run's count of each kind is said.
export const countWords: Record<StatusKind, string> = {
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

// runPath is a run's page in the app, by its repository and GitHub's number for it.
export function runPath(repository: string, run: number): string {
  return `/runs/${run}?repository=${encodeURIComponent(repository)}`;
}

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
    // A JOB THAT NEVER STARTED IS IN NO RUN, as a run's page counts it: its run is its lease's
    // assigned one, which a failed launch keeps.
    if (job.run_id <= 0 || job.started_at === "") {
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

const views = [
  { value: "Jobs", title: "Jobs" },
  { value: "By run", title: "By run" },
] as const;
type ListView = (typeof views)[number]["value"];

function JobListView({ pages, view, onView, now }: { pages: Pages; view: ListView; onView: (v: ListView) => void; now: Date }) {
  const { width } = useWindowDimensions();
  const stacked = width < stackFrom;
  // ONE SCALE FOR EVERY BAR LOADED, so a long wait stands out against its neighbours.
  const top = spanTop(pages.jobs.map((j) => ({ wait: j.wait_ms, run: j.run_ms })));

  return (
    <View style={styles.list}>
      {pages.jobs.length === 0 && pages.cursor === "" ? <Body muted>No jobs you may see in this window.</Body> : null}
      {pages.jobs.length > 0 ? (
        <View style={styles.listBar}>
          <Chips label="View" options={views} chosen={view} onChoose={(v) => onView(v as ListView)} />
          {view === "By run" ? (
            <Hint about="the runs">
              Grouped from the jobs loaded here, one group a run attempt, and those whose attempt GitHub's record has not given yet apart. More loads further jobs into their runs.
            </Hint>
          ) : null}
          <Legend top={top} />
        </View>
      ) : null}
      {view === "Jobs" ? (
        <View style={styles.table}>
          {stacked ? null : <HeaderRow />}
          {pages.jobs.map((job) => (
            <JobRow key={job.lease} job={job} top={top} stacked={stacked} now={now} />
          ))}
        </View>
      ) : (
        runsOf(pages.jobs).map((run) => <RunGroup key={run.key} run={run} top={top} stacked={stacked} now={now} />)
      )}
      {pages.short && pages.cursor !== "" ? <Body muted>More may exist: the control plane stopped before this page filled.</Body> : null}
    </View>
  );
}

function Legend({ top }: { top: number }) {
  return (
    <View style={styles.legend}>
      <View style={[styles.swatch, styles.swatchWait]} />
      <Text style={styles.muted}>wait</Text>
      <View style={[styles.swatch, styles.swatchRun]} />
      <Text style={styles.muted}>run</Text>
      {top > 0 ? <Text style={styles.mono}>{`scale ${shortDuration(top)}`}</Text> : null}
      <Hint about="the bars" align="end">
        {`Each bar is the job's wait, then its run in its state's colour, on one scale for every job loaded${top > 0 ? `: the longest loaded wait and run together, ${durationWords(top)}` : ""}. A wait or run not recorded draws no bar.`}
      </Hint>
    </View>
  );
}

// shortSha is a commit as people read it; none where none is recorded.
export function shortSha(sha: string | undefined): string {
  return (sha ?? "").slice(0, 7);
}

// commitWords is a commit and its branch as a row says them, the short commit first, so a long
// branch is what a narrow column cuts, never the commit.
export function commitWords(sha: string | undefined, branch: string | undefined): string {
  return [shortSha(sha), branch ?? ""].filter((w) => w !== "").join(" · ");
}

// stateShort is a job's state as its row says it: GitHub's result once there is one, else where it
// is, in one word.
export function stateShort(job: Job): string {
  if (job.result) {
    return job.result;
  }
  switch (job.state) {
    case "waiting":
      return "waiting";
    case "running":
      return "running";
    case "ended":
      return "no result";
    default:
      return job.state;
  }
}

// listEnergyWords is a listed job's energy, tersely: its host's measurement, an estimate marked
// with a tilde, and a dash for neither, which is not energy none.
export function listEnergyWords(job: Job): string {
  const e = job.energy;
  if (!e) {
    return "-";
  }

  return `${e.source === "estimate" ? "~" : ""}${joulesWords(e.active_uj)}`;
}

function HeaderRow() {
  return (
    <View style={[styles.row, styles.headerRow]}>
      <Text style={[styles.head, styles.cellName]}>Job</Text>
      <Text style={[styles.head, styles.cellRepo]}>Repository</Text>
      <Text style={[styles.head, styles.cellCommit]}>Commit</Text>
      <Text style={[styles.head, styles.cellBar]}>Wait · run</Text>
      <Text style={[styles.head, styles.cellNum]}>Wait</Text>
      <Text style={[styles.head, styles.cellNum]}>Run</Text>
      <Text style={[styles.head, styles.cellEnergy]}>Energy</Text>
      <Text style={[styles.head, styles.cellState]}>State</Text>
      <Text style={[styles.head, styles.cellAgo]}>Ago</Text>
    </View>
  );
}

export function JobRow({ job, top, stacked, now }: { job: Job; top: number; stacked: boolean; now: Date }) {
  const workflow = workflowOf(job.workflow_ref);
  const kind: StatusKind = jobStatus(job.state, job.result);
  const where = commitWords(job.head_sha, job.head_branch);
  const name = job.job_name || "(no name recorded)";
  const file = workflow.file ? `${workflow.file}${workflow.ref ? ` @ ${refWords(workflow.ref)}` : ""}` : "";
  const ago = agoWords(job.queued_at, now);
  const label = [
    name,
    stateShort(job),
    job.repository,
    where,
    `tier ${job.tier}`,
    `wait ${shortDuration(job.wait_ms)}`,
    `run ${shortDuration(job.run_ms)}`,
    ago === "" ? "" : ago === "now" ? "assigned now" : `assigned ${ago} ago`,
  ]
    .filter((w) => w !== "")
    .join(", ");

  return (
    <Link href={{ pathname: "/jobs/[lease]", params: { lease: job.lease } }} asChild>
      <Pressable role="link" aria-label={label} style={StyleSheet.flatten([styles.row, stacked ? styles.rowStacked : null])}>
        {stacked ? (
          <>
            <View style={styles.line}>
              <StatusMark kind={kind} />
              <Text numberOfLines={1} style={[styles.name, styles.grow]}>
                {name}
              </Text>
              <Text style={[styles.stateText, { color: toneOf(kind) }]}>{stateShort(job)}</Text>
            </View>
            <Text numberOfLines={1} style={styles.muted}>
              {[file, job.repository || "(no repository recorded)", where, `tier ${job.tier}`].filter((w) => w !== "").join(" · ")}
            </Text>
            <WaitRunBar wait={job.wait_ms} run={job.run_ms} top={top} tone={toneOf(kind)} />
            <Text style={styles.mono}>{`wait ${shortDuration(job.wait_ms)} · run ${shortDuration(job.run_ms)}${job.energy ? ` · ${listEnergyWords(job)}` : ""}${ago === "" ? "" : ago === "now" ? " · now" : ` · ${ago} ago`}`}</Text>
          </>
        ) : (
          <>
            <View style={[styles.cellName, styles.line]}>
              <StatusMark kind={kind} />
              <Text numberOfLines={1} style={[styles.name, styles.nameHeld]}>
                {name}
              </Text>
              <Text numberOfLines={1} style={[styles.muted, styles.shrink]}>
                {[file, `tier ${job.tier}`].filter((w) => w !== "").join(" · ")}
              </Text>
            </View>
            <Text numberOfLines={1} style={[styles.repo, styles.cellRepo]}>
              {job.repository || "(no repository recorded)"}
            </Text>
            <Text numberOfLines={1} style={[styles.mono, styles.cellCommit]}>
              {where}
            </Text>
            <View style={styles.cellBar}>
              <WaitRunBar wait={job.wait_ms} run={job.run_ms} top={top} tone={toneOf(kind)} />
            </View>
            <Text style={[styles.monoNum, styles.cellNum]}>{shortDuration(job.wait_ms)}</Text>
            <Text style={[styles.monoNum, styles.cellNum]}>{shortDuration(job.run_ms)}</Text>
            <Text numberOfLines={1} style={[styles.monoNum, styles.cellEnergy, job.energy?.source === "estimate" ? styles.estimate : null]}>
              {listEnergyWords(job)}
            </Text>
            <Text numberOfLines={1} style={[styles.stateText, styles.cellState, { color: toneOf(kind) }]}>
              {stateShort(job)}
            </Text>
            <Text style={[styles.monoNum, styles.cellAgo]}>{ago}</Text>
          </>
        )}
      </Pressable>
    </Link>
  );
}

function RunGroup({ run, top, stacked, now }: { run: Run; top: number; stacked: boolean; now: Date }) {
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
  const where = commitWords(sha, branch);

  return (
    <View style={styles.group}>
      <View style={styles.groupHead}>
        <Text style={styles.name}>{run.run > 0 ? workflow.file || "(no workflow recorded)" : "No run recorded"}</Text>
        <Text style={styles.muted}>{[run.repository || "(no repository recorded)", where].filter((w) => w !== "").join(" · ")}</Text>
        <View style={styles.counts}>
          {[...counts.entries()].map(([k, n]) => (
            <View key={k} style={styles.count}>
              <StatusMark kind={k} />
              <Text style={styles.countText}>{`${grouped(n)} ${countWords[k]}`}</Text>
            </View>
          ))}
        </View>
        {url ? <OutLink href={url}>{runWords(run.run, run.attempt)}</OutLink> : null}
        {run.run > 0 && run.repository !== "" && run.jobs.some((j) => j.started_at !== "") ? (
          <Link href={runPath(run.repository, run.run)} style={styles.link}>
            Its page
          </Link>
        ) : null}
      </View>
      <View style={styles.table}>
        {run.jobs.map((job) => (
          <JobRow key={job.lease} job={job} top={top} stacked={stacked} now={now} />
        ))}
      </View>
    </View>
  );
}

const styles = StyleSheet.create({
  // STACKED SO A HINT OPENS OVER WHAT FOLLOWS IT: each later row of the screen lower.
  header: { flexDirection: "row", flexWrap: "wrap", justifyContent: "space-between", alignItems: "center", gap: space.s, zIndex: 4 },
  why: { fontSize: type.small, color: colors.bad },
  filterChips: { flexDirection: "row", flexWrap: "wrap", gap: space.s },
  filterChip: { paddingHorizontal: space.s, paddingVertical: 2, borderRadius: radius, borderWidth: 1, borderColor: colors.lineStrong, backgroundColor: colors.accentSoft },
  filterChipText: { fontSize: type.small, color: colors.text },
  countButton: { paddingHorizontal: space.xs, borderRadius: radius, borderWidth: 1, borderColor: "transparent" },
  countOn: { borderColor: colors.accent, backgroundColor: colors.accentSoft },
  headRight: { flexDirection: "row", alignItems: "center", gap: space.l },
  live: { flexDirection: "row", alignItems: "center", gap: 6 },
  liveDot: { width: 7, height: 7, borderRadius: 4, backgroundColor: colors.ok },
  liveText: { fontSize: type.small, fontWeight: "600", color: colors.ok },
  staleDot: { backgroundColor: colors.warn },
  staleText: { color: colors.warn },
  link: { fontSize: 13, color: colors.accent },
  toolbar: { flexDirection: "row", flexWrap: "wrap", gap: space.s, alignItems: "center", zIndex: 3 },
  list: { gap: space.m },
  listBar: { flexDirection: "row", flexWrap: "wrap", gap: space.m, alignItems: "center", justifyContent: "space-between", zIndex: 1 },
  legend: { flexDirection: "row", flexWrap: "wrap", gap: 6, alignItems: "center" },
  swatch: { width: 10, height: 6, borderRadius: 1 },
  swatchWait: { backgroundColor: colors.warn },
  swatchRun: { backgroundColor: colors.text2 },
  table: { borderWidth: 1, borderColor: colors.line, borderRadius: radius, overflow: "hidden", backgroundColor: colors.raise },
  row: {
    flexDirection: "row",
    alignItems: "center",
    gap: space.m,
    minHeight: 34,
    paddingVertical: 5,
    paddingHorizontal: space.m,
    borderTopWidth: 1,
    borderTopColor: colors.line,
    marginTop: -1,
  },
  headerRow: { minHeight: 28, backgroundColor: colors.panel },
  head: { fontSize: 11, fontWeight: "600", color: colors.muted, letterSpacing: 0.4, textTransform: "uppercase" },
  rowStacked: { flexDirection: "column", alignItems: "stretch", gap: 4, paddingVertical: 8 },
  line: { flexDirection: "row", alignItems: "center", gap: space.s, minWidth: 0 },
  grow: { flexGrow: 1, flexShrink: 1 },
  shrink: { flexShrink: 1 },
  // A JOB'S NAME KEEPS ITS WIDTH, up to most of its cell: what beside it gives way first.
  nameHeld: { flexShrink: 0, maxWidth: "60%" },
  // LONGHANDS ONLY, never flex: a shorthand beside its longhands in one inline style is left behind
  // when a row's layout changes.
  cellName: { flexGrow: 4, flexShrink: 1, flexBasis: 0, minWidth: 0 },
  cellRepo: { flexGrow: 2, flexShrink: 1, flexBasis: 0, minWidth: 0 },
  cellCommit: { flexGrow: 2, flexShrink: 1, flexBasis: 0, minWidth: 0 },
  cellBar: { width: 96, flexShrink: 0 },
  cellNum: { width: 58, flexShrink: 0, textAlign: "right" },
  cellEnergy: { width: 72, flexShrink: 0, textAlign: "right" },
  estimate: { color: colors.muted },
  cellState: { width: 84, flexShrink: 0 },
  cellAgo: { width: 36, flexShrink: 0, textAlign: "right" },
  name: { fontSize: 13, fontWeight: "600", color: colors.text },
  repo: { fontSize: 13, color: colors.text2 },
  mono: { fontSize: type.small, color: colors.muted, fontFamily: type.mono },
  monoNum: { fontSize: type.small, color: colors.text2, fontFamily: type.mono },
  stateText: { fontSize: type.small, fontWeight: "600" },
  muted: { fontSize: type.small, color: colors.muted },
  group: { gap: space.s },
  groupHead: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: space.m },
  counts: { flexDirection: "row", flexWrap: "wrap", gap: space.m, alignItems: "center" },
  count: { flexDirection: "row", gap: 4, alignItems: "center" },
  countText: { fontSize: type.small, color: colors.text2 },
  countsLine: { flexDirection: "row", flexWrap: "wrap", gap: space.m, alignItems: "center", zIndex: 2 },
  countsTotal: { fontSize: type.body, fontWeight: "700", color: colors.text },
});
