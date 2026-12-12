import { fireEvent, render, screen, within } from "@testing-library/react-native";

import { answer, newApi } from "../src/api/client";
import { runPath, runsOf } from "../src/screens/jobs";
import { JobView } from "../src/screens/jobscreen";
import { attemptWords, legsOf, RunScreen, type RunJobs } from "../src/screens/runscreen";
import { aJob, aJobRecord } from "./fixtures";

const lease = (n: number) => String(n).padStart(32, "0");

// aControlPlane answers a run's page with body at status, keeping each request it was asked.
function aControlPlane(status: number, body: unknown) {
  const asked: URL[] = [];
  const fetchImpl = (async (req: Request) => {
    asked.push(new URL(req.url));

    return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
  }) as unknown as typeof fetch;

  return { api: newApi("https://billet.example.com", fetchImpl), asked };
}

const aRun = (over: Partial<RunJobs> = {}): RunJobs => ({
  repository: "acme/web",
  run: 4242,
  partial: false,
  attempts: [
    {
      attempt: 2,
      started_at: "2026-12-06T10:00:02Z",
      run_ms: null,
      jobs: [
        aJob({ lease: lease(1), job_name: "lint", result: "succeeded" }),
        aJob({ lease: lease(2), job_name: "test (ubuntu, 20)", result: "succeeded" }),
        aJob({ lease: lease(3), job_name: "test (ubuntu, 22)", state: "finished", result: "failed" }),
        aJob({ lease: lease(4), job_name: "deploy", state: "running", result: "", conclusion: "" }),
      ],
    },
    { attempt: 1, started_at: "2026-12-06T09:00:00Z", run_ms: 120_000, jobs: [aJob({ lease: lease(5), job_name: "lint", result: "failed" })] },
  ],
  ...over,
});

describe("a run's jobs", () => {
  it("gathers a matrix's legs under the name they share, what needs a look first", () => {
    const legs = legsOf(aRun().attempts![0]!.jobs!);
    expect(legs.map((l) => [l.name, l.jobs.map((j) => j.lease.slice(-1))])).toEqual([
      ["test", ["3", "2"]],
      ["deploy", ["4"]],
      ["lint", ["1"]],
    ]);
  });

  it("keeps a single job's own name, values and all", () => {
    expect(legsOf([aJob({ job_name: "build (linux)" })]).map((l) => [l.name, l.matrix])).toEqual([["build (linux)", false]]);
  });

  it("never gathers a job named without values, or with no name, with another", () => {
    const legs = legsOf([
      aJob({ lease: lease(1), job_name: "build" }),
      aJob({ lease: lease(2), job_name: "build (manual)" }),
      aJob({ lease: lease(3), job_name: "" }),
      aJob({ lease: lease(4), job_name: "" }),
    ]);
    expect(legs.map((l) => [l.name, l.jobs.length, l.matrix])).toEqual([
      ["build", 1, false],
      ["build (manual)", 1, false],
      ["", 1, false],
      ["", 1, false],
    ]);
  });

  it("names an attempt, and one not recorded", () => {
    expect(attemptWords(3)).toBe("Attempt 3");
    expect(attemptWords(0)).toBe("Attempt not recorded yet");
  });

  it("is reached by its repository and number", () => {
    expect(runPath("acme/web", 4242)).toBe("/runs/4242?repository=acme%2Fweb");
  });
});

describe("a run's page", () => {
  it("asks for its run in its repository, and shows its newest attempt's facts and jobs", async () => {
    const cp = aControlPlane(200, aRun());
    await render(<RunScreen run="4242" repository="acme/web" api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("Attempt 2");
    expect(cp.asked[0]!.pathname).toBe("/api/v1/runs/4242");
    expect(cp.asked[0]!.searchParams.get("repository")).toBe("acme/web");
    // STILL RUNNING: the API gives the attempt no length while a job has no result.
    expect(screen.getByText("still running")).toBeTruthy();
    expect(screen.getByText("4, 1 failed, 1 running, 2 succeeded")).toBeTruthy();
    expect(screen.getByLabelText("test, a matrix of 2")).toBeTruthy();
  });

  it("shows another attempt as it is chosen, with the length the API counted", async () => {
    const cp = aControlPlane(200, aRun());
    await render(<RunScreen run="4242" repository="acme/web" api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("Attempt 2");
    await fireEvent.press(screen.getByRole("button", { name: "#1" }));
    expect(screen.getByText("Attempt 1")).toBeTruthy();
    expect(screen.getByText("2m 0s")).toBeTruthy();
    expect(screen.queryByLabelText("test, a matrix of 2")).toBeNull();
  });

  it("says a run held past one read as partial, its counts as lower bounds and its length not counted", async () => {
    const run = aRun({ partial: true });
    run.attempts = [{ ...run.attempts![1]!, run_ms: null }];
    const cp = aControlPlane(200, run);
    await render(<RunScreen run="4242" repository="acme/web" api={cp.api} ask={(c) => answer(c)} />);
    expect(await screen.findByText(/may exist than one read answers/)).toBeTruthy();
    expect(screen.getByText("at least 1, at least 1 failed")).toBeTruthy();
    expect(screen.getByText("not counted: not every job is shown")).toBeTruthy();
  });

  it("says an attempt whose jobs all wait as waiting, never as running or ended", async () => {
    const run = aRun();
    run.attempts = [{ attempt: 1, started_at: "", run_ms: null, jobs: [aJob({ lease: lease(9), job_name: "build", state: "waiting", result: "", conclusion: "", started_at: "" })] }];
    const cp = aControlPlane(200, run);
    await render(<RunScreen run="4242" repository="acme/web" api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("Attempt 1");
    const facts = within(screen.getByLabelText("Facts"));
    expect(facts.getByText("waiting")).toBeTruthy();
    expect(facts.getByText("not yet")).toBeTruthy();
  });

  it("says a run the person may not see in the API's words", async () => {
    const cp = aControlPlane(404, { error: { code: "not_found", message: "no run you may see has that number" } });
    await render(<RunScreen run="4242" repository="acme/web" api={cp.api} ask={(c) => answer(c)} />);
    expect(await screen.findByText("no run you may see has that number")).toBeTruthy();
  });

  it("says an ended attempt's start the ledger does not hold as not recorded, never as not yet", async () => {
    const run = aRun();
    run.attempts = [{ attempt: 1, started_at: "", run_ms: null, jobs: [aJob({ lease: lease(9), job_name: "build", state: "finished", result: "failed", started_at: "" })] }];
    const cp = aControlPlane(200, run);
    await render(<RunScreen run="4242" repository="acme/web" api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("Attempt 1");
    const facts = within(screen.getByLabelText("Facts"));
    expect(facts.getAllByText("not recorded")).toHaveLength(2);
    expect(facts.queryByText("not yet")).toBeNull();
  });

  it("says an answer of no attempt as no job of the run held, never failing to show", async () => {
    const cp = aControlPlane(200, aRun({ partial: true, attempts: [] }));
    await render(<RunScreen run="4242" repository="acme/web" api={cp.api} ask={(c) => answer(c)} />);
    expect(await screen.findByText("No job of this run that you may see is held.")).toBeTruthy();
  });

  it("says a partial run's matrix as the legs shown, never as the whole matrix", async () => {
    const cp = aControlPlane(200, aRun({ partial: true }));
    await render(<RunScreen run="4242" repository="acme/web" api={cp.api} ask={(c) => answer(c)} />);
    expect(await screen.findByLabelText("test, 2 legs shown")).toBeTruthy();
    expect(screen.getByText("2 legs shown")).toBeTruthy();
  });

  it("is linked from a job that started in it, and from no job that never started", async () => {
    const { rerender } = await render(<JobView rec={aJobRecord()} />);
    expect(screen.getByText("Every job of its run").props.href).toBe(runPath("acme/web", 4242));
    await rerender(<JobView rec={aJobRecord({ started_at: "" })} />);
    expect(screen.queryByText("Every job of its run")).toBeNull();
  });

  it("groups no job that never started under a run in the list, as its page counts none", () => {
    const runs = runsOf([aJob({ lease: lease(1), run_id: 7, run_attempt: 1 }), aJob({ lease: lease(2), run_id: 7, run_attempt: 1, started_at: "" })]);
    expect(runs.map((r) => [r.run, r.jobs.length])).toEqual([
      [7, 1],
      [0, 1],
    ]);
  });
});
