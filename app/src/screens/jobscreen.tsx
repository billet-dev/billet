// One job's record as the API answers it (what `billet jobs show --json` prints, without what a
// repository reader is not shown): who ran it, where and when, what billet's own infrastructure
// did to it, what its host measured, and what its own VM reported, which is shown under the
// guest's own label and decides nothing. A lease the person may not see is answered by the API
// as one that does not exist, and said in its words.
import type { ReactNode } from "react";

import type { Api } from "../api/client";
import { durationWords, refWords, runUrl, when, workflowOf, type JobRecord } from "../jobs/words";
import { BackLink, Body, Field, Heading, Loading, OutLink, Refused, Screen, Title } from "../ui/kit";
import { useLoad } from "../ui/load";
import { usePoll } from "../ui/poll";
import { JobLogView } from "./joblog";
import { JobTerminalView } from "./jobterminal";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

// awaited says the ledger holds no result from GitHub for the job yet, so the page reads it again
// while it is shown: often while it runs, and seldom once its lease has ended, since a result can
// still reach billet after that (a controller that restarted reads it then).
function awaited(rec: JobRecord): boolean {
  return rec.result === "";
}

export function JobScreen({ lease, api, ask }: { lease: string; api: Api; ask: Ask }) {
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
          terminal={<JobTerminalView lease={lease} api={api} ask={ask} />}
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

function bytesWords(n: number): string {
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }

  return `${i === 0 ? v : v.toFixed(1)} ${units[i]}`;
}

// mayHoldVM says the job has started and its lease has not ended, so its VM may still be there
// to open a terminal in; whether it is, and whose it is, is the API's to say.
function mayHoldVM(rec: JobRecord): boolean {
  return rec.started_at !== "" && rec.conclusion === "";
}

export function JobView({ rec, log, terminal }: { rec: JobRecord; log?: ReactNode; terminal?: ReactNode }) {
  const workflow = workflowOf(rec.workflow_ref);
  const run = runUrl(rec.repository, rec.github_run_id, rec.run_attempt);

  return (
    <Screen>
      <BackLink href="/jobs">Jobs</BackLink>
      <Title>{rec.job_name || "(no name recorded)"}</Title>
      <Field label="GitHub's result">{rec.result || "none recorded yet"}</Field>
      {recorded("Its lease ended", rec.conclusion)}
      {recorded("Disrupted by billet", rec.disruption && `${rec.disruption}${rec.disrupted_at ? ` at ${when(rec.disrupted_at)}` : ""}`)}
      {recorded("Why billet failed its lease", rec.failure_reason)}
      {recorded("Re-run", rec.rerun_decision)}
      <Field label="Repository">{rec.repository || "(not recorded)"}</Field>
      {recorded("Workflow", workflow.file)}
      {recorded("Ref", refWords(workflow.ref))}
      {recorded("Branch", rec.head_branch)}
      {recorded("Commit", rec.head_sha)}
      {recorded("Event", rec.event)}
      {run ? (
        <Field label="Run">
          <OutLink href={run}>{`Run ${rec.github_run_id}${rec.run_attempt > 0 ? `, attempt ${rec.run_attempt}` : ""} on GitHub`}</OutLink>
        </Field>
      ) : null}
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

      {terminal && mayHoldVM(rec) ? (
        <>
          <Heading>A terminal in its VM</Heading>
          {terminal}
        </>
      ) : null}

      {log ? (
        <>
          <Heading>Its log</Heading>
          {log}
        </>
      ) : null}

      <Heading>Tests</Heading>
      <TestsView tests={rec.tests} />

      <Heading>Its own VM's report</Heading>
      <GuestView guest={rec.guest} retiredAt={rec.detail_retired_at} />
    </Screen>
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
      {recorded("Recorded", when(u.recorded_at))}
    </>
  );
}

function TestsView({ tests }: { tests: JobRecord["tests"] }) {
  const suites = tests.results?.suites ?? [];

  return (
    <>
      <Body muted>{tests.notice}</Body>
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
      <Field label={suite.name || "(unnamed suite)"}>
        {`${suite.tests} tests, ${suite.failures} failed, ${suite.errors} errored, ${suite.skipped} skipped${suite.complete ? "" : " (its cases not all listed)"}`}
      </Field>
      {failing.map((c, i) => (
        <Body key={`${i}-${c.name}`}>
          {`${c.status}: ${c.name}${c.duration_ms !== null && c.duration_ms !== undefined ? ` (${durationWords(c.duration_ms)})` : ""}`}
        </Body>
      ))}
    </>
  );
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
      {steps.map((s, i) => (
        <Field key={`${i}-${s.name}`} label={`Step at ${s.at_s}s`}>
          {s.name}
        </Field>
      ))}
    </>
  );
}
