// One of GitHub's workflow runs as the API answers it (#519): its jobs the person may see in its
// repository, attempt by attempt, newest first. An attempt says when its first job started and how
// long it ran by the API's own count, and its jobs, the ones that need a look first, a matrix's
// legs under the job they are legs of. A run the person may not see is answered as one that does
// not exist, and said in its words.
import { useState } from "react";
import { StyleSheet, Text, useWindowDimensions, View } from "react-native";

import type { components } from "../api/schema";
import type { Api } from "../api/client";
import { durationWords, grouped, type Job, runUrl, when, workflowOf } from "../jobs/words";
import { BackLink, Body, Chips, colors, Heading, Loading, OutLink, Refused, Screen, Title } from "../ui/kit";
import { useLoad } from "../ui/load";
import { jobStatus, StatusMark, type StatusKind } from "../ui/status";
import { Facts } from "../ui/strip";
import { spanTop } from "../ui/charts";
import { space, type } from "../ui/theme";
import { commitWords, countWords, JobRow, stackFrom } from "./jobs";

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

export type RunJobs = components["schemas"]["api.RunJobs"];
export type RunAttempt = components["schemas"]["api.RunAttempt"];

export function RunScreen({ run, repository, api, ask }: { run: string; repository: string; api: Api; ask: Ask }) {
  const [answer, reload] = useLoad(() => ask(api.GET("/api/v1/runs/{run}", { params: { path: { run }, query: { repository } } })), [run, repository]);

  switch (answer.state) {
    case "loading":
      return <Loading />;
    case "refused":
      return (
        <Screen>
          <BackLink href="/jobs">Jobs</BackLink>
          <Refused refusal={answer.refusal} retry={reload} />
        </Screen>
      );
    case "ok":
      // AN ANSWER OF NO ATTEMPT is no run the person may see, said so rather than read past.
      return (answer.value.attempts ?? []).length > 0 ? (
        <RunView run={answer.value} />
      ) : (
        <Screen>
          <BackLink href="/jobs">Jobs</BackLink>
          <Body muted>No job of this run that you may see is held.</Body>
        </Screen>
      );
  }
}

// needsLook is the order a run's jobs are shown in, by their mark: what needs a look first.
const needsLook: StatusKind[] = ["failed", "cancelled", "ended", "unknown", "running", "waiting", "ok"];

// Leg is a job of a run, or a matrix's legs gathered under the name they share.
export interface Leg {
  name: string;
  jobs: Job[];
  matrix: boolean;
}

// legsOf gathers an attempt's jobs: legs named with values ("build (ubuntu, 20)") under the name
// before them where two or more share it, which GitHub names a matrix's legs by; a job named
// without values, or with no name, alone, never gathered with one named like it; each gathering in
// the order of the job in it that needs a look first, and within one, the jobs that need a look
// first. A name alone says nothing more of a matrix, so a gathering is said as one by its names.
export function legsOf(jobs: Job[]): Leg[] {
  const rank = (j: Job) => {
    const i = needsLook.indexOf(jobStatus(j.state, j.result));

    return i < 0 ? needsLook.length : i;
  };
  const by = new Map<string, Job[]>();
  for (const j of jobs) {
    const base = /^(.+?) \(.+\)$/.exec(j.job_name)?.[1];
    const key = base !== undefined ? `matrix:${base}` : `job:${j.lease}`;
    by.set(key, [...(by.get(key) ?? []), j]);
  }
  const legs: Leg[] = [];
  for (const [key, members] of by) {
    // A NAME OF ONE JOB is that job's own, its values and all.
    if (members.length === 1) {
      legs.push({ name: members[0]!.job_name, jobs: members, matrix: false });
    } else {
      legs.push({ name: key.slice("matrix:".length), jobs: [...members].sort((a, b) => rank(a) - rank(b)), matrix: true });
    }
  }

  return legs.sort((a, b) => Math.min(...a.jobs.map(rank)) - Math.min(...b.jobs.map(rank)));
}

// attemptWords names an attempt, the jobs GitHub has not given one for said as such.
export function attemptWords(attempt: number): string {
  return attempt > 0 ? `Attempt ${attempt}` : "Attempt not recorded yet";
}

function RunView({ run }: { run: RunJobs }) {
  const attempts = run.attempts ?? [];
  const [chosen, setChosen] = useState(String(attempts[0]?.attempt ?? 0));
  const attempt = attempts.find((a) => String(a.attempt) === chosen) ?? attempts[0]!;
  const { width } = useWindowDimensions();
  const stacked = width < stackFrom;
  const jobs = attempt.jobs ?? [];
  const first = jobs[0];
  const workflow = workflowOf(first?.workflow_ref ?? "");
  const counts = new Map<StatusKind, number>();
  for (const j of jobs) {
    const k = jobStatus(j.state, j.result);
    counts.set(k, (counts.get(k) ?? 0) + 1);
  }
  const branch = jobs.find((j) => j.head_branch)?.head_branch ?? "";
  const sha = jobs.find((j) => j.head_sha)?.head_sha ?? "";
  // THE STATE THE LIST WORDS EACH JOB BY, never a missing time read as one: running while a job
  // runs, waiting while one waits, and a time not recorded said as that.
  const running = jobs.some((j) => j.state === "running");
  const waiting = jobs.some((j) => j.state === "waiting");
  const atLeast = run.partial ? "at least " : "";
  const url = runUrl(run.repository, run.run, attempt.attempt);
  const top = spanTop(jobs.map((j) => ({ wait: j.wait_ms, run: j.run_ms })));
  const facts = [
    { label: "Repository", value: run.repository },
    { label: "Commit", value: commitWords(sha, branch) },
    { label: "Started", value: attempt.started_at !== "" ? when(attempt.started_at) : waiting && !running ? "not yet" : "not recorded" },
    {
      label: "Ran",
      value: attempt.run_ms !== null ? durationWords(attempt.run_ms) : running ? "still running" : waiting ? "waiting" : run.partial ? "not counted: not every job is shown" : "not recorded",
    },
    { label: "Jobs", value: [`${atLeast}${grouped(jobs.length)}`, ...needsLook.filter((k) => counts.has(k)).map((k) => `${atLeast}${grouped(counts.get(k)!)} ${countWords[k]}`)].join(", ") },
  ].filter((f) => f.value !== "");

  return (
    <Screen>
      <BackLink href="/jobs">Jobs</BackLink>
      <Title>{workflow.file || `Run ${run.run}`}</Title>
      <Facts items={facts} />
      {url ? <OutLink href={url}>{`Run ${run.run}, ${attemptWords(attempt.attempt).toLowerCase()}, on GitHub`}</OutLink> : null}
      {attempts.length > 1 ? (
        <Chips label="Attempt" options={attempts.map((a) => ({ value: String(a.attempt), title: a.attempt > 0 ? `#${a.attempt}` : "not recorded" }))} chosen={String(attempt.attempt)} onChoose={setChosen} />
      ) : null}
      {run.partial ? <Body muted>More of this run's jobs may exist than one read answers, so its newest may not be shown, and every count is at least what it says.</Body> : null}
      <Heading>{attemptWords(attempt.attempt)}</Heading>
      {legsOf(jobs).map((leg) =>
        !leg.matrix ? (
          <JobRow key={leg.jobs[0]!.lease} job={leg.jobs[0]!} top={top} stacked={stacked} now={new Date()} />
        ) : (
          <View key={`matrix:${leg.name}`} style={styles.matrix} role="group" aria-label={`${leg.name}, ${run.partial ? `${leg.jobs.length} legs shown` : `a matrix of ${leg.jobs.length}`}`}>
            <View style={styles.matrixHead}>
              <StatusMark kind={jobStatus(leg.jobs[0]!.state, leg.jobs[0]!.result)} />
              <Text style={styles.matrixName}>{leg.name}</Text>
              <Text style={styles.matrixCount}>{run.partial ? `${leg.jobs.length} legs shown` : `matrix of ${leg.jobs.length}`}</Text>
            </View>
            {leg.jobs.map((j) => (
              <JobRow key={j.lease} job={j} top={top} stacked={stacked} now={new Date()} />
            ))}
          </View>
        ),
      )}
    </Screen>
  );
}

const styles = StyleSheet.create({
  matrix: { gap: space.xs, paddingLeft: space.m, borderLeftWidth: 2, borderLeftColor: colors.line },
  matrixHead: { flexDirection: "row", alignItems: "center", gap: space.s },
  matrixName: { fontSize: type.body, fontWeight: "600", color: colors.text },
  matrixCount: { fontSize: type.small, color: colors.muted },
});
