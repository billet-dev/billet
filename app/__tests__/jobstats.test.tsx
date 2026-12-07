import { act, fireEvent, render, screen } from "@testing-library/react-native";

import { answer, newApi } from "../src/api/client";
import { coverWords, cpuWords, JobStatsScreen, vcpuWords, type JobStats } from "../src/screens/jobstats";

const lease = (n: number) => n.toString(16).padStart(32, "0");

function someStats(over: Partial<JobStats> = {}): JobStats {
  return {
    window: "7d",
    since: "2026-11-30T12:00:00Z",
    until: "2026-12-07T12:00:00Z",
    partial: false,
    tiers: [
      {
        tier: "small",
        jobs: 11,
        wait: { count: 10, p50_ms: 5000, p50_lease: lease(5), p90_ms: 9000, p90_lease: lease(9), p99_ms: 10_000, p99_lease: lease(10) },
        run: { count: 10, p50_ms: 300_000, p50_lease: lease(5), p90_ms: 540_000, p90_lease: lease(9), p99_ms: 600_000, p99_lease: lease(10) },
        vcpu_hours: 1.8333,
        vcpu_jobs: 10,
        cpu_used: 0.375,
        cpu_measured: 2,
      },
      {
        tier: "large",
        jobs: 1,
        wait: { count: 0, p50_ms: null, p50_lease: "", p90_ms: null, p90_lease: "", p99_ms: null, p99_lease: "" },
        run: { count: 0, p50_ms: null, p50_lease: "", p90_ms: null, p90_lease: "", p99_ms: null, p99_lease: "" },
        vcpu_hours: null,
        vcpu_jobs: 0,
        cpu_used: null,
        cpu_measured: 0,
      },
    ],
    slowest_workflows: [
      {
        workflow: "acme/web/.github/workflows/ci.yml",
        jobs: 10,
        run: { count: 10, p50_ms: 300_000, p50_lease: lease(5), p90_ms: 540_000, p90_lease: lease(9), p99_ms: 600_000, p99_lease: lease(10) },
      },
    ],
    ...over,
  };
}

function aControlPlane(status: number, body: unknown) {
  const asked: URL[] = [];
  let answerWith = { status, body };
  const fetchImpl = (async (req: Request) => {
    asked.push(new URL(req.url));

    return new Response(JSON.stringify(answerWith.body), {
      status: answerWith.status,
      headers: { "Content-Type": "application/json" },
    });
  }) as unknown as typeof fetch;

  return {
    asked,
    answer: (s: number, b: unknown) => {
      answerWith = { status: s, body: b };
    },
    api: newApi("https://billet.example.com", fetchImpl),
  };
}

describe("the jobs' statistics", () => {
  it("asks for the last seven days and shows each tier's figures as the API counted them", async () => {
    const cp = aControlPlane(200, someStats());
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("small");

    expect(cp.asked[0]!.pathname).toBe("/api/v1/jobs/stats");
    expect([...cp.asked[0]!.searchParams.entries()]).toEqual([["window", "7d"]]);
    expect(screen.getByText("11 jobs · 1.8 vCPU-hours charged, over 10 jobs")).toBeTruthy();
    expect(screen.getByText("1 jobs · vCPU-hours charged: not recorded")).toBeTruthy();
    expect(screen.getByText(/^Over the jobs you may see that started from /)).toBeTruthy();
    expect(screen.getByText("CPU used: 38% of what was charged, over 2 measured jobs")).toBeTruthy();
    expect(screen.getByText("CPU used: not measured")).toBeTruthy();
    expect(screen.getAllByText("Waited: not recorded for any of them")).toHaveLength(1);
    expect(screen.getAllByText("p90 9m 0s")).toHaveLength(2);
    expect(screen.getByText("p50 5s")).toBeTruthy();
    expect(screen.getByText("acme/web/.github/workflows/ci.yml")).toBeTruthy();
    expect(screen.queryByText(/left out of every figure/)).toBeNull();
  });

  it("links each percentile to the job that holds it", async () => {
    const cp = aControlPlane(200, someStats());
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("small");

    const p99 = screen.getAllByRole("link", { name: "p99 10m 0s" });
    expect(p99).toHaveLength(2);
    for (const link of p99) {
      expect(link.props.href).toBe(`/jobs/${lease(10)}`);
    }
  });

  it("narrows to what was chosen once Show is pressed, and says a partial read", async () => {
    const cp = aControlPlane(200, someStats());
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("small");

    cp.answer(200, someStats({ window: "30d", partial: true, tiers: [], slowest_workflows: [] }));
    await fireEvent.press(screen.getByRole("button", { name: "30d" }));
    await fireEvent.changeText(screen.getByLabelText("Repository"), " acme/web ");
    expect(cp.asked).toHaveLength(1);
    await fireEvent.press(screen.getByRole("button", { name: "Show" }));
    await screen.findByText("No job you may see started in this window.");

    expect(Object.fromEntries(cp.asked[1]!.searchParams)).toEqual({ window: "30d", repository: "acme/web" });
    expect(screen.getByText(/^Over the jobs you may see in acme\/web that started from /)).toBeTruthy();
    expect(screen.getByText("The window held more jobs than one read takes, so its oldest are left out of every figure.")).toBeTruthy();
    expect(screen.getByText("No run of a job you may see is recorded in this window.")).toBeTruthy();
  });

  it("says statistics it could not read as could-not-tell, and asks again", async () => {
    const cp = aControlPlane(503, { error: { code: "unavailable", message: "the jobs could not be read; try again" } });
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("Could not tell");
    expect(screen.queryByText("No job you may see started in this window.")).toBeNull();

    cp.answer(200, someStats());
    await fireEvent.press(screen.getByRole("button", { name: "Try again" }));
    await screen.findByText("small");
  });

  it("says too many asks in the API's words", async () => {
    const cp = aControlPlane(429, {
      error: { code: "too_many_requests", message: "too many requests for statistics just now; try again in a minute" },
    });
    await render(<JobStatsScreen api={cp.api} ask={(c) => answer(c)} />);
    await screen.findByText("too many requests for statistics just now; try again in a minute");
    await act(async () => {});
    expect(screen.getByText("Refused")).toBeTruthy();
  });

  it("says what the figures are over, as they were asked for", () => {
    expect(coverWords({ window: "7d", repository: "", tier: "" })).toBe("the jobs you may see");
    expect(coverWords({ window: "7d", repository: "acme/web", tier: "small" })).toBe(
      "the jobs you may see in acme/web on tier small",
    );
    expect(vcpuWords({ vcpu_hours: 0, vcpu_jobs: 2 })).toBe("0.0 vCPU-hours charged, over 2 jobs");
  });

  it("says a tier's CPU as not measured where the API measured none, never as none used", () => {
    expect(cpuWords({ cpu_used: null, cpu_measured: 0 })).toBe("CPU used: not measured");
    expect(cpuWords({ cpu_used: 0, cpu_measured: 3 })).toBe("CPU used: 0% of what was charged, over 3 measured jobs");
  });
});
