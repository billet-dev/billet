import { render, screen } from "@testing-library/react-native";

import { figuresWords, recommendationWords, share, SizingView, type RightsizeJob, type RightsizeReport } from "../src/screens/sizing";

const job = (over: Partial<RightsizeJob>): RightsizeJob => ({
  repository: "acme/api",
  workflow: "acme/api/.github/workflows/ci.yml",
  job: "test",
  tier: "large",
  vcpu: 8,
  memory_bytes: 16 * 2 ** 30,
  guest_runs: 40,
  host_runs: 40,
  oom_measured: 40,
  samples: 40,
  other_tiers: 0,
  other_shapes: 0,
  not_measured: 2,
  busy_p90: 0.2,
  demand_p90: 1.6,
  guest_p95: 0.3,
  host_p95: 0.9,
  oom_kills: 0,
  pressure_p90: 0.01,
  recommendation: "smaller",
  reason: "idle: CPU and memory well under the tier",
  confidence: "medium",
  recommended_tier: "medium",
  memory_source: "guest",
  ...over,
});

const aReport = (): RightsizeReport => ({
  window: "7d",
  since: "2026-12-04T21:00:00Z",
  until: "2026-12-11T21:00:00Z",
  partial: false,
  thresholds: "No recommendation under 10 measured runs.",
  covers: "Covers the jobs GitHub started.",
  jobs: [
    job({}),
    job({ job: "lint", recommendation: "none", confidence: "", recommended_tier: "", samples: 3, reason: "3 measured runs, under 10" }),
    // A SMALLER WITH NO TIER NAMED is not a move.
    job({ job: "build", recommended_tier: "", reason: "the architecture cannot be told" }),
  ],
});

describe("sizing", () => {
  it("says a recommendation, and a figure with nothing behind it as not measured, never zero", () => {
    expect(recommendationWords(job({}))).toMatchObject({ words: "smaller: medium" });
    expect(recommendationWords(job({ recommendation: "larger", recommended_tier: "" })).words).toBe("larger; no tier named");
    expect(recommendationWords(job({ recommendation: "none" })).words).toBe("no recommendation");
    expect(share(null)).toBe("not measured");
    expect(share(0)).toBe("0%");
    expect(figuresWords(job({}))).toBe("CPU 20% · memory 30% (the VM's word, 40 runs) · 40 measured runs, 2 not measured");
    // THE SOURCE THE RECOMMENDATION RESTS ON, even where the VM's word exists.
    expect(figuresWords(job({ memory_source: "host", not_measured: 0 }))).toBe("CPU 20% · memory 90% (host peak, 40 runs) · 40 measured runs");
    expect(figuresWords(job({ memory_source: "", guest_p95: null, busy_p90: null, oom_kills: 1, not_measured: 0 }))).toBe(
      "CPU not measured · memory 90% (host peak, 40 runs) · 1 OOM killed · 40 measured runs",
    );
    expect(figuresWords(job({ memory_source: "", guest_p95: null, host_p95: null, oom_kills: null, not_measured: 0 }))).toBe(
      "CPU 20% · memory not measured · 40 measured runs",
    );
  });

  it("draws every job with what it rests on, and counts the moves", async () => {
    await render(<SizingView report={aReport()} />);
    expect(screen.getByText("3 jobs · 1 to move")).toBeTruthy();
    expect(screen.getByText("smaller: medium")).toBeTruthy();
    expect(screen.getByText("no recommendation")).toBeTruthy();
    expect(screen.getByText("3 measured runs, under 10")).toBeTruthy();
  });
});
