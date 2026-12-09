import { render, screen, within } from "@testing-library/react-native";

import { EnergyView, type JobEnergy, kwhWords } from "../src/screens/energy";
import { listEnergyWords } from "../src/screens/jobs";
import { LiveStrip, techniques } from "../src/screens/savings";
import { aJob } from "./fixtures";
import type { JobStats } from "../src/screens/jobstats";

const source = (s: string, jobs: number, active: number, idle = 0, p50 = 0, p90 = 0) => ({
  source: s,
  jobs,
  active_uj: active,
  idle_uj: idle,
  p50_uj: p50,
  p90_uj: p90,
});

const anEnergy = (over: Partial<JobEnergy> = {}): JobEnergy => ({
  window: "7d",
  since: "2026-12-02T09:00:00Z",
  until: "2026-12-09T09:00:00Z",
  bucket_ms: 6 * 3_600_000,
  partial: false,
  total: { name: "", jobs: 10, unmeasured: 2, sources: [source("rapl", 7, 7.2e12, 3.6e12, 5e8, 9e8), source("meter", 1, 3.6e12)] },
  buckets: [{ name: "2026-12-02T09:00:00Z", jobs: 10, unmeasured: 2, sources: [source("rapl", 7, 7.2e12), source("meter", 1, 3.6e12)] }],
  tiers: [{ name: "big", jobs: 7, unmeasured: 0, sources: [source("rapl", 7, 7.2e12, 3.6e12, 5e8)] }],
  workflows: [],
  repositories: [{ name: "acme/api", jobs: 10, unmeasured: 2, sources: [source("rapl", 7, 7.2e12), source("meter", 1, 3.6e12)] }],
  nodes: [],
  ...over,
});

describe("the energy page", () => {
  it("says each source on a tile of its own, never summed, and the jobs not measured as not measured", async () => {
    await render(<EnergyView energy={anEnergy()} />);
    expect(screen.getByText("CPU energy counter")).toBeTruthy();
    expect(screen.getAllByText("2.0 kWh").length).toBeGreaterThan(0);
    expect(screen.getByText("Wall-plug meter")).toBeTruthy();
    expect(screen.getAllByText("1.0 kWh").length).toBeGreaterThan(0);
    expect(screen.queryByText("3.0 kWh")).toBeNull();
    expect(screen.getByText("80%")).toBeTruthy();
    expect(screen.getByText("2 jobs not measured")).toBeTruthy();
    expect(screen.getByText("4")).toBeTruthy(); // jobs per kWh by the CPU counter's jobs: 7 of them over 2 kWh, rounded
  });

  it("says a window with no job plainly", async () => {
    await render(<EnergyView energy={anEnergy({ total: { name: "", jobs: 0, unmeasured: 0, sources: [] } })} />);
    expect(screen.getByText("No job you may see started in this window.")).toBeTruthy();
  });

  it("says a fleet's energy in kWh, and under a tenth of one in joules", () => {
    expect(kwhWords(7.2e12)).toBe("2.0 kWh");
    expect(kwhWords(3.6e14)).toBe("100 kWh");
    expect(kwhWords(5e9)).toBe("5.0 kJ");
  });
});

describe("the savings page", () => {
  it("says every technique with an honest status, and none of the energy ones live", () => {
    expect(techniques.map((t) => t.name)).toHaveLength(8);
    for (const t of techniques.filter((t) => t.saves !== "time")) {
      expect([t.name, t.status === "live"]).toEqual([t.name, false]);
    }
  });

  it("says this deployment's CPU used of what it was charged, and its idle draw beside its jobs' energy", async () => {
    const stats = {
      tiers: [
        { tier: "a", cpu_used: 0.2, cpu_measured: 10, vcpu_hours: 100 },
        { tier: "b", cpu_used: 0.5, cpu_measured: 10, vcpu_hours: 50 },
        { tier: "c", cpu_used: null, cpu_measured: 0, vcpu_hours: null },
      ],
    } as unknown as JobStats;
    await render(<LiveStrip stats={stats} energy={anEnergy()} />);
    expect(screen.getByText("35%")).toBeTruthy();
    expect(screen.getByText("150")).toBeTruthy();
    expect(screen.getByText("50%")).toBeTruthy();
    expect(within(screen.getByText("35%").parent!.parent!).getByText(/over 20 measured jobs/)).toBeTruthy();
  });
});

describe("a listed job's energy", () => {
  it("says its host's measurement, an estimate with a tilde, and a dash for neither", () => {
    expect(listEnergyWords(aJob({ energy: { source: "rapl", active_uj: 5_800_000_000, idle_uj: 1 } }))).toBe("5.8 kJ");
    expect(listEnergyWords(aJob({ energy: { source: "estimate", active_uj: 567_000_000, idle_uj: 0 } }))).toBe("~567.0 J");
    expect(listEnergyWords(aJob({ energy: null }))).toBe("-");
  });
});
