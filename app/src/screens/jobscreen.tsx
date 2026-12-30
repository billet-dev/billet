// One job's record as the API answers it (what `billet jobs show --json` prints, without what a
// repository reader is not shown): who ran it, where and when, what billet's own infrastructure
// did to it, what its host measured, and what its own VM reported, which is shown under the
// guest's own label and decides nothing. A lease the person may not see is answered by the API
// as one that does not exist, and said in its words.
import { Link } from "expo-router";
import { useId, useState, type ReactNode } from "react";
import { StyleSheet, Text, View } from "react-native";

import type { Api } from "../api/client";
import { bytesWords, durationWords, energySourceWords, grouped, joulesWords, type JobRecord, refWords, runUrl, when, workflowOf } from "../jobs/words";
import { BackLink, Body, colors, Field, Heading, Loading, OutLink, Refused, Screen, Title } from "../ui/kit";
import { useLoad } from "../ui/load";
import { usePoll } from "../ui/poll";
import { jobStatus, StatusMark, toneOf } from "../ui/status";
import { Facts } from "../ui/strip";
import { tabIds, Tabs, type Tab } from "../ui/tabs";
import { space, type } from "../ui/theme";
import { JobLogView } from "./joblog";
import { runPath } from "./jobs";
import { cutOf, JobNetworkView } from "./jobnetwork";
import { JobTerminalView } from "./jobterminal";
import { JobUsageView } from "./jobusage";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

// awaited says the ledger holds no result from GitHub for the job yet, or a job that ran on a node
// has no usage report yet, so the page reads it again while it is shown: often while it runs, and
// seldom once it has a conclusion, since a result can still reach billet after that (a controller
// that restarted reads it then), and a node reports a job's usage as it tears it down, after its
// result (#1765).
function awaited(rec: JobRecord): boolean {
  return rec.result === "" || (rec.node !== "" && !rec.usage);
}

export function JobScreen({ lease, api, ask, initial }: { lease: string; api: Api; ask: Ask; initial?: Part }) {
  const [rec, reload] = useLoad(() => ask(api.GET("/api/v1/jobs/{lease}", { params: { path: { lease } } })), [lease]);

  usePoll(rec.state === "ok" && awaited(rec.value), reload, rec.state === "ok" && rec.value.conclusion !== "" ? 60_000 : 10_000);

  switch (rec.state) {
    case "loading":
      return <Loading />;
    case "refused":
      return (
        <Screen>
          <Refused refusal={rec.refusal} retry={reload} />
        </Screen>
      );
    case "ok":
      return (
        <JobView
          rec={rec.value}
          log={<JobLogView lease={lease} api={api} ask={ask} />}
          usage={
            <JobUsageView
              lease={lease}
              api={api}
              ask={ask}
              vcpu={rec.value.vcpu}
              memoryBytes={rec.value.memory_bytes}
              reportedAt={rec.value.usage?.recorded_at ?? ""}
              ended={rec.value.result !== "" || rec.value.conclusion !== ""}
              steps={rec.value.guest?.report?.steps ?? []}
              cut={cutOf(rec.value)}
            />
          }
          terminal={<JobTerminalView lease={lease} api={api} ask={ask} />}
          initial={initial}
        />
      );
  }
}

// recorded is a value the ledger holds, or nothing to show where it holds none.
function recorded(label: string, value: string | number | null | undefined) {
  if (value === "" || value === 0 || value === null || value === undefined) {
    return null;
  }

  return <Field label={label}>{String(value)}</Field>;
}

// mayHoldVM says the job has started and its lease has not ended, so its VM may still be there
// to open a terminal in; whether it is, and whose it is, is the API's to say.
function mayHoldVM(rec: JobRecord): boolean {
  return rec.started_at !== "" && rec.conclusion === "";
}

// Part is one tab of a job's page.
export type Part = "overview" | "log" | "usage" | "network" | "tests" | "terminal";

const parts: readonly Part[] = ["overview", "log", "usage", "network", "tests", "terminal"];

// partOf is the tab a link names (?tab=terminal), or none for a word that names no tab.
export function partOf(tab: string | string[] | undefined): Part | undefined {
  return typeof tab === "string" && (parts as readonly string[]).includes(tab) ? (tab as Part) : undefined;
}

// testsCount is how many of the job's test cases failed or errored by its VM's report, the count
// its tab is marked with, and whether that is at least the true count: where its bounds left
// suites out, one left out may have failed too. None where none listed did, or where it reported
// no results: "none failed" with suites left out would be could-not-tell said as no.
export function testsCount(tests: JobRecord["tests"]): { n: number; atLeast: boolean } | null {
  const suites = tests.results?.suites;
  if (!tests.results || !suites) {
    return null;
  }
  const failing = suites.reduce((n, s) => n + s.failures + s.errors, 0);

  return failing > 0 ? { n: failing, atLeast: tests.results.dropped.suites > 0 } : null;
}

export function JobView({
  rec,
  log,
  usage,
  terminal,
  initial = "overview",
}: {
  rec: JobRecord;
  log?: ReactNode;
  usage?: ReactNode;
  terminal?: ReactNode;
  initial?: Part;
}) {
  const [part, setPart] = useState<Part>(initial);
  // KEPT ONCE SHOWN: a tab's panel stays mounted while another is shown, so leaving the terminal
  // does not close its session, and leaving the log does not let go of what was read.
  const [seen, setSeen] = useState<ReadonlySet<Part>>(() => new Set([initial]));
  const choose = (k: Part) => {
    setPart(k);
    setSeen((was) => (was.has(k) ? was : new Set([...was, k])));
  };
  const run = runUrl(rec.repository, rec.github_run_id, rec.run_attempt);
  // THE MARK IS GITHUB'S RESULT'S, and none while there is none: the record says no state of its
  // own, and the page words none from its times.
  const kind = rec.result !== "" ? jobStatus("finished", rec.result) : null;
  const tests = testsCount(rec.tests);

  const tabs: Tab<Part>[] = [{ key: "overview", title: "Overview" }];
  if (log) {
    tabs.push({ key: "log", title: "Log" });
  }
  if (usage) {
    tabs.push({ key: "usage", title: "Usage" });
  }
  // THE NETWORK IS THE HOST'S REPORT'S, so a job that never reached a host has none to show.
  if (rec.node !== "" || rec.usage || rec.egress) {
    tabs.push({ key: "network", title: "Network" });
  }
  tabs.push({
    key: "tests",
    title: "Tests",
    ...(tests !== null
      ? {
          count: {
            n: tests.n,
            shown: tests.atLeast ? `${grouped(tests.n)}+` : grouped(tests.n),
            tone: colors.bad,
            label: `${tests.atLeast ? "at least " : ""}${grouped(tests.n)} failed or errored, by its VM's report`,
          },
        }
      : {}),
  });
  // THE TERMINAL'S TAB STAYS WHILE IT IS SHOWN, once the lease ended too, so what the shell last
  // showed is not taken from under the person reading it; it goes once they leave it.
  if (terminal && (mayHoldVM(rec) || part === "terminal")) {
    tabs.push({ key: "terminal", title: "Terminal" });
  }
  // A TAB THE PAGE NO LONGER OFFERS shows the overview.
  const shown: Part = tabs.some((t) => t.key === part) ? part : "overview";
  const mounted = new Set(tabs.filter((t) => t.key === shown || seen.has(t.key)).map((t) => t.key));
  const prefix = useId();

  const facts = factsOf(rec);

  return (
    <Screen>
      <BackLink href="/jobs">Jobs</BackLink>
      <View style={styles.titleLine}>
        {kind ? <StatusMark kind={kind} size={18} /> : null}
        <Title>{rec.job_name || "(no name recorded)"}</Title>
      </View>
      <View style={styles.facts}>
        <Text style={[styles.result, kind ? { color: toneOf(kind) } : null]}>
          {rec.result ? `GitHub's result: ${rec.result}` : rec.conclusion ? "Its lease ended with no result from GitHub recorded" : "No result from GitHub yet"}
        </Text>
        <Facts items={facts} />
        {/* A RUN IS THE JOBS THAT STARTED IN IT, so a job that never started links none. */}
        {rec.github_run_id > 0 && rec.repository !== "" && rec.started_at !== "" ? (
          <Link href={runPath(rec.repository, rec.github_run_id)} style={styles.runLink}>
            Every job of its run
          </Link>
        ) : null}
        {run ? <OutLink href={run}>{`Run ${rec.github_run_id}${rec.run_attempt > 0 ? `, attempt ${rec.run_attempt}` : ""} on GitHub`}</OutLink> : null}
      </View>

      <Tabs label="This job" tabs={tabs} current={shown} onChoose={choose} prefix={prefix} panels={mounted} />

      {tabs.map((t) =>
        mounted.has(t.key) ? (
          <TabPanel key={t.key} name={t.key} ids={tabIds(prefix, t.key)} shown={t.key === shown}>
            {t.key === "overview" ? <OverviewView rec={rec} /> : null}
            {t.key === "log" ? log : null}
            {t.key === "usage" ? usage : null}
            {t.key === "network" ? <JobNetworkView rec={rec} /> : null}
            {t.key === "tests" ? <TestsView tests={rec.tests} /> : null}
            {t.key === "terminal" ? terminal : null}
          </TabPanel>
        ) : null,
      )}
    </Screen>
  );
}

// factsOf is the header's facts: when the job started, how long it waited and ran by the API's
// own rules (none worked out here), where it came from and where it ran. A value the ledger does
// not hold is left out, except the wait and the run, which say so.
export function factsOf(rec: JobRecord): { label: string; value: string }[] {
  const workflow = workflowOf(rec.workflow_ref);
  // THE LIST'S RULE (jobStateOf): running is started, with no result and no lease ended.
  const ended = rec.result !== "" || rec.conclusion !== "";
  const running = rec.started_at !== "" && !ended;
  const shape = [rec.vcpu > 0 ? `${rec.vcpu} vCPU` : "", rec.memory_bytes > 0 ? bytesWords(rec.memory_bytes) : ""].filter((w) => w !== "");
  const all = [
    { label: "Started", value: rec.started_at !== "" ? when(rec.started_at) : ended ? "not recorded" : "not yet" },
    { label: "Waited", value: rec.wait_ms !== null ? durationWords(rec.wait_ms) : "not recorded" },
    { label: "Ran", value: rec.run_ms !== null ? durationWords(rec.run_ms) : running ? "still running" : "not recorded" },
    { label: "Repository", value: rec.repository },
    { label: "Branch", value: rec.head_branch },
    { label: "Commit", value: rec.head_sha.slice(0, 7) },
    { label: "Workflow", value: workflow.file ? `${workflow.file}${workflow.ref ? ` @ ${refWords(workflow.ref)}` : ""}` : "" },
    { label: "Runner", value: [rec.tier, ...shape].filter((w) => w !== "").join(", ") },
    { label: "Host", value: rec.node },
  ];

  return all.filter((f) => f.value !== "");
}

// TabPanel is one tab's content, labelled by its tab, hidden rather than unmounted while another
// is shown.
function TabPanel({ name, ids, shown, children }: { name: Part; ids: { tab: string; panel: string }; shown: boolean; children: ReactNode }) {
  return (
    <View role="tabpanel" id={ids.panel} aria-labelledby={ids.tab} testID={`panel-${name}`} style={shown ? styles.panel : styles.hidden}>
      {children}
    </View>
  );
}

function OverviewView({ rec }: { rec: JobRecord }) {
  return (
    <>
      <Heading>Its result</Heading>
      <Field label="GitHub's result">{rec.result || "none recorded yet"}</Field>
      {recorded("Its lease ended", rec.conclusion === "withdrawn" ? "GitHub took the job back before a machine was started for it" : rec.conclusion)}
      {recorded("Disrupted by billet", rec.disruption && `${rec.disruption}${rec.disrupted_at ? ` at ${when(rec.disrupted_at)}` : ""}`)}
      {recorded("Why billet failed its lease", rec.conclusion === "withdrawn" ? "" : rec.failure_reason)}
      {recorded("Re-run", rec.rerun_decision)}
      {recorded("Branch", rec.head_branch)}
      {recorded("Commit", rec.head_sha)}
      {recorded("Event", rec.event)}
      <Field label="Lease">{rec.lease}</Field>

      <Heading>Where it ran</Heading>
      <Field label="Tier">{rec.tier}</Field>
      {recorded("Node", rec.node)}
      {recorded("Provider", rec.provider)}
      <Field label="Charged">{`${rec.vcpu} vCPU, ${bytesWords(rec.memory_bytes)}`}</Field>

      <Heading>When</Heading>
      {recorded("Queued at GitHub", when(rec.github_queued_at))}
      {recorded("Assigned to billet", when(rec.queued_at))}
      {recorded("Launched", when(rec.launched_at))}
      {recorded("Started", when(rec.started_at))}
      {recorded("Finished", when(rec.finished_at))}
      {recorded("Torn down", when(rec.teardown_at))}

      <Heading>Measured by its host</Heading>
      <UsageView rec={rec} />

      <Heading>Its own VM's report</Heading>
      <GuestView guest={rec.guest} retiredAt={rec.detail_retired_at} />
    </>
  );
}

function UsageView({ rec }: { rec: JobRecord }) {
  const u = rec.usage;
  if (!u) {
    return <Body muted>Its host recorded no usage for this job.</Body>;
  }
  const measured = u.measured ?? {};

  return (
    <>
      <Field label="CPU">
        {measured.cpu ? `${durationWords(Math.round((u.cpu_user_us + u.cpu_system_us) / 1000))} of CPU time` : "not measured"}
      </Field>
      <Field label="Peak memory">{measured.memory ? bytesWords(u.memory_peak_bytes) : "not measured"}</Field>
      <Field label="Energy">{energyWords(rec)}</Field>
      {recorded("Recorded", when(u.recorded_at))}
    </>
  );
}

// energyWords is a job's energy as its host measured it and from where, the idle draw beside it
// where the source splits one off; or, for a bought shape no host measured, the API's estimate,
// said as one.
export function energyWords(rec: JobRecord): string {
  const u = rec.usage;
  if (u && u.measured?.energy) {
    const idle = u.energy_source === "rapl" || u.energy_source === "meter" ? `, and ${joulesWords(u.energy_idle_uj)} of the host's idle draw` : "";
    return `${joulesWords(u.energy_active_uj)} used by the job${idle}, from ${energySourceWords(u.energy_source)}`;
  }
  const e = rec.energy_estimate;
  if (e) {
    return `about ${joulesWords(e.joules * 1e6)}, estimated rather than measured: ${e.vcpu} vCPUs for ${durationWords(e.duration_seconds * 1000)} at an assumed ${Math.round(e.assumed_utilization * 100)}% CPU`;
  }

  return "not measured";
}

function TestsView({ tests }: { tests: JobRecord["tests"] }) {
  // THE FAILING SUITES FIRST, each in the order its VM reported it.
  const suites = [...(tests.results?.suites ?? [])].sort((a, b) => Number(b.failures + b.errors > 0) - Number(a.failures + a.errors > 0));
  const sum = (k: "tests" | "failures" | "errors" | "skipped") => suites.reduce((n, s) => n + s[k], 0);
  const dropped = (tests.results?.dropped.suites ?? 0) > 0;

  return (
    <>
      <Body muted>{tests.notice}</Body>
      {suites.length > 0 ? (
        <Text style={styles.result}>
          {`${sum("tests")} tests in ${suites.length} ${suites.length === 1 ? "suite" : "suites"}${dropped ? " listed" : ""}: ${sum("failures")} failed, ${sum("errors")} errored, ${sum("skipped")} skipped`}
        </Text>
      ) : null}
      {tests.results === null ? <Body>{tests.why || "No test results were recorded."}</Body> : null}
      {tests.results !== null && suites.length === 0 ? <Body>Its VM reported no test suite.</Body> : null}
      {suites.map((s, i) => (
        <SuiteView key={`${i}-${s.name}`} suite={s} />
      ))}
      {tests.results && (tests.results.dropped.suites > 0 || tests.results.dropped.cases > 0) ? (
        <Body muted>{`Left out past the bounds: ${tests.results.dropped.suites} suites and ${tests.results.dropped.cases} cases.`}</Body>
      ) : null}
    </>
  );
}

function SuiteView({ suite }: { suite: NonNullable<NonNullable<JobRecord["tests"]["results"]>["suites"]>[number] }) {
  const failing = (suite.cases ?? []).filter((c) => c.status === "failed" || c.status === "errored");

  return (
    <>
      <View style={styles.suite}>
        <Text style={styles.suiteName}>{suite.name || "(unnamed suite)"}</Text>
        <Text style={styles.suiteCounts}>
          {`${grouped(suite.tests)} tests, ${grouped(suite.failures)} failed, ${grouped(suite.errors)} errored, ${grouped(suite.skipped)} skipped${suite.complete ? "" : " (its cases not all listed)"}`}
        </Text>
      </View>
      {failing.map((c, i) => (
        <Body key={`${i}-${c.name}`}>
          {`${c.status}: ${c.name}${c.duration_ms !== null && c.duration_ms !== undefined ? ` (${caseTime(c.duration_ms)})` : ""}`}
        </Body>
      ))}
    </>
  );
}

// caseTime is a test case's time as its VM reported it: under a second in milliseconds, which
// durationWords would round to none.
export function caseTime(ms: number): string {
  return ms >= 0 && ms < 1000 ? `${Math.round(ms)} ms` : durationWords(ms);
}

// stepRows is each step's start counted from the first step's, and how long until the next step
// began, both by the guest's clock alone (its marks are Unix seconds there, never billet's). A
// step whose next began before it, which a clock that moved back could record, says no time.
export function stepRows(steps: { name: string; at_s: number }[]): { name: string; offset: string; took: string | null }[] {
  const first = steps[0]?.at_s ?? 0;

  return steps.map((s, i) => {
    const next = steps[i + 1];
    const span = next !== undefined ? next.at_s - s.at_s : null;

    return {
      name: s.name,
      offset: s.at_s >= first ? `+${durationWords((s.at_s - first) * 1000)}` : "earlier",
      took: span !== null && span >= 0 ? durationWords(span * 1000) : null,
    };
  });
}

const verdictWords: Record<string, string> = {
  complete: "complete",
  partial: "partial",
  never_contacted: "its VM never reported",
  nothing_accepted: "nothing it sent was accepted",
  not_kept: "not kept",
  undecodable: "could not be decoded",
  unreadable: "could not be read",
  node_restarted: "its node restarted while it ran",
};

function GuestView({ guest, retiredAt }: { guest: JobRecord["guest"]; retiredAt: string }) {
  if (!guest) {
    return retiredAt !== "" ? (
      <Body muted>{`Anything its VM reported was deleted at ${when(retiredAt)}, past the deployment's retention, so billet cannot say now whether it reported.`}</Body>
    ) : (
      <Body muted>No report from its VM was recorded.</Body>
    );
  }
  const steps = guest.report?.steps ?? [];

  return (
    <>
      <Body muted>{guest.notice}</Body>
      <Field label="Report">{verdictWords[guest.verdict] ?? guest.verdict}</Field>
      {recorded("Why", guest.why)}
      {recorded("Agent", guest.report?.agent_version)}
      {steps.length > 0 ? <Body muted>Each step from when the first began, by its VM's clock, and how long until the next began.</Body> : null}
      {stepRows(steps).map((r, i) => (
        <Field key={`${i}-${r.name}`} label={r.offset}>
          {r.took !== null ? `${r.name} (${r.took})` : r.name}
        </Field>
      ))}
    </>
  );
}

const styles = StyleSheet.create({
  titleLine: { flexDirection: "row", alignItems: "center", gap: space.s },
  facts: { gap: space.xs },
  result: { fontSize: type.body, fontWeight: "600", color: colors.text },
  runLink: { fontSize: type.body, color: colors.accent },
  panel: { gap: space.m },
  hidden: { display: "none" },
  // A suite's name is a path a 168px label would wrap, so it takes the row's spare width.
  suite: { flexDirection: "row", flexWrap: "wrap", columnGap: space.m, paddingVertical: space.xs },
  suiteName: { flexGrow: 1, flexBasis: 280, fontSize: 13, color: colors.text, fontFamily: "monospace" },
  suiteCounts: { fontSize: 13, color: colors.text2 },
});
