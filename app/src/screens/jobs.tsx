// The jobs a person may see, newest first, narrowed by what the API's list takes and paged by its
// cursor. Who may see which job is the API's: a job of a repository the person may not see is
// never in a page, and a page the API could not read is said as could-not-tell, never as none.
import { Link } from "expo-router";
import { useRef, useState } from "react";
import { Pressable, StyleSheet, Text, View } from "react-native";

import type { Api } from "../api/client";
import { Refusal } from "../api/client";
import { durationWords, stateWord, windowOf, windows, workflowOf, refWords, type Job } from "../jobs/words";
import { Body, Button, Choice, colors, Input, Loading, Refused, Row, Screen, Title } from "../ui/kit";
import { jobStatus, StatusMark } from "../ui/status";
import { useLoad } from "../ui/load";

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
      <Title>Jobs</Title>
      <Link href="/jobs/stats" style={styles.link}>
        How long jobs waited and ran, by tier
      </Link>
      <Input label="Repository" value={draft.repository} onChange={(v) => setDraft({ ...draft, repository: v })} placeholder="owner/name" />
      <Input
        label="Workflow"
        value={draft.workflow}
        onChange={(v) => setDraft({ ...draft, workflow: v })}
        placeholder="owner/name/.github/workflows/ci.yml, @ref for one ref"
      />
      <Input label="Tier" value={draft.tier} onChange={(v) => setDraft({ ...draft, tier: v })} />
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

      {first.state === "loading" ? <Loading /> : null}
      {first.state === "refused" ? <Refused refusal={first.refusal} retry={reload} /> : null}
      {pages ? <JobListView pages={pages} /> : null}
      {moreRefusal ? <Refused refusal={moreRefusal} retry={loadMore} /> : null}
      {pages && pages.cursor !== "" ? (
        <Button title={moreBusy ? "Reading…" : "More"} disabled={moreBusy} onPress={loadMore} />
      ) : null}
    </Screen>
  );
}

function JobListView({ pages }: { pages: Pages }) {
  return (
    <View style={styles.list}>
      {pages.jobs.length === 0 && pages.cursor === "" ? (
        <Body muted>No job you may see was assigned in this window.</Body>
      ) : null}
      {pages.jobs.map((job) => (
        <JobItem key={job.lease} job={job} />
      ))}
      {pages.short && pages.cursor !== "" ? (
        <Body muted>The control plane stopped looking before this page was full, so there may be more.</Body>
      ) : null}
    </View>
  );
}

function JobItem({ job }: { job: Job }) {
  const workflow = workflowOf(job.workflow_ref);

  return (
    <Link href={{ pathname: "/jobs/[lease]", params: { lease: job.lease } }} asChild>
      <Pressable role="link" style={styles.item}>
        <View style={styles.head}>
          <Text style={styles.name}>{job.job_name || "(no name recorded)"}</Text>
          <View style={styles.status}>
            <StatusMark kind={jobStatus(job.state, job.result)} label={stateWord(job.state)} />
            <Text style={styles.state}>
              {stateWord(job.state)}
              {job.result ? ` · ${job.result}` : ""}
            </Text>
          </View>
        </View>
        <Text style={styles.detail}>
          {job.repository || "(no repository recorded)"}
          {workflow.file ? ` · ${workflow.file}` : ""}
          {workflow.ref ? ` @ ${refWords(workflow.ref)}` : ""}
        </Text>
        <Text style={styles.detail}>
          {`tier ${job.tier} · waited ${durationWords(job.wait_ms)} · ran ${durationWords(job.run_ms)}`}
        </Text>
      </Pressable>
    </Link>
  );
}

const styles = StyleSheet.create({
  link: { fontSize: 15, color: colors.accent, textDecorationLine: "underline" },
  list: { gap: 8 },
  item: { padding: 12, borderWidth: 1, borderColor: colors.line, borderRadius: 6, gap: 4, backgroundColor: colors.raise },
  head: { flexDirection: "row", justifyContent: "space-between", gap: 8 },
  status: { flexDirection: "row", alignItems: "center", gap: 6 },
  name: { fontSize: 16, fontWeight: "600", color: colors.text },
  state: { fontSize: 14, color: colors.muted },
  detail: { fontSize: 13, color: colors.muted },
});
