import { act, fireEvent, render, screen } from "@testing-library/react-native";

import { answer, newApi } from "../src/api/client";
import { JobsScreen, runsOf, shortSha } from "../src/screens/jobs";
import { figure, spanTop } from "../src/ui/charts";
import { aJob } from "./fixtures";

const now = new Date("2026-12-07T12:00:00Z");

function aControlPlane(body: unknown) {
  const fetchImpl = (async () =>
    new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } })) as unknown as typeof fetch;

  return newApi("https://billet.example.com", fetchImpl);
}

const lease = (n: number) => String(n).padStart(32, "0");

describe("the jobs list's runs", () => {
  it("groups the loaded jobs by the run attempt they ran in, where each run's newest job is", () => {
    const jobs = [
      aJob({ lease: lease(1), run_id: 7, run_attempt: 1, job_name: "a" }),
      aJob({ lease: lease(2), run_id: 8, run_attempt: 1, job_name: "b" }),
      aJob({ lease: lease(3), run_id: 7, run_attempt: 1, job_name: "c" }),
      aJob({ lease: lease(4), run_id: 7, run_attempt: 2, job_name: "d" }),
      aJob({ lease: lease(5), run_id: 7, run_attempt: 1, job_name: "e", repository: "ACME/Web" }),
      aJob({ lease: lease(6), run_id: 7, run_attempt: 1, job_name: "f", repository: "acme/api" }),
    ];
    const runs = runsOf(jobs);
    expect(runs.map((r) => r.jobs.map((j) => j.job_name).join(""))).toEqual(["ace", "b", "d", "f"]);
  });

  it("never groups two jobs no run is known for: a run of 0 says nothing they share", () => {
    const runs = runsOf([aJob({ lease: lease(1), run_id: 0 }), aJob({ lease: lease(2), run_id: 0 })]);
    expect(runs.map((r) => r.jobs.length)).toEqual([1, 1]);
    expect(runs.every((r) => r.run === 0)).toBe(true);
  });
});

describe("a job's wait and run, drawn", () => {
  it("draws a figure the API gave, and a null or a negative one as nothing", () => {
    expect(figure(5000)).toBe(5000);
    expect(figure(null)).toBe(0);
    expect(figure(undefined)).toBe(0);
    expect(figure(-1000)).toBe(0);
    expect(spanTop([{ wait: 1000, run: 4000 }, { wait: -5000, run: null }, { wait: 2000, run: 1000 }])).toBe(5000);
    expect(shortSha("4f2a91c0d1e2")).toBe("4f2a91c");
    expect(shortSha(undefined)).toBe("");
  });

  it("shows each job's branch and commit, and offers the list by run", async () => {
    const api = aControlPlane({
      jobs: [
        aJob({ lease: lease(1), job_name: "test", run_id: 42, run_attempt: 1, head_branch: "fix/cart", head_sha: "9c01d7e55" }),
        aJob({ lease: lease(2), job_name: "lint", run_id: 42, run_attempt: 1, head_branch: "fix/cart", head_sha: "9c01d7e55" }),
      ],
      next_cursor: "",
    });
    await render(<JobsScreen api={api} ask={(c) => answer(c)} now={() => now} />);
    await screen.findByText("test");
    expect(screen.getAllByText("fix/cart · 9c01d7e")).toHaveLength(2);
    expect(screen.queryByText("Run 42, attempt 1")).toBeNull();
    await fireEvent.press(screen.getByText("By run"));
    await act(async () => {});
    expect(screen.getByText("Run 42, attempt 1")).toBeTruthy();
    expect(screen.getByText(/Grouped from the jobs loaded here/)).toBeTruthy();
  });
});
