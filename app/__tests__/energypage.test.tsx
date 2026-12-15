import { render, screen, within } from "@testing-library/react-native";

import { EnergyView, type JobEnergy, kwhWords } from "../src/screens/energy";
import { listEnergyWords } from "../src/screens/jobs";
import { aJob } from "./fixtures";

const source = (s: "rapl" | "rapl-unsplit" | "process" | "meter" | "estimate", jobs: number, active: number, idle = 0, p50 = 0, p90 = 0) => ({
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
    expect(within(screen.getByText("Measured").parent!).getByText("2 not measured")).toBeTruthy();
    // JOBS PER KWH by the CPU counter's jobs alone: 7 of them over 2 kWh, rounded.
    expect(within(screen.getByText("Jobs per kWh").parent!).getByText("4")).toBeTruthy();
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

it("never counts an estimated job as measured", async () => {
  await render(
    <EnergyView
      energy={anEnergy({ total: { name: "", jobs: 10, unmeasured: 0, sources: [source("rapl", 6, 7.2e12), source("estimate", 4, 1e9)] } })}
    />,
  );
  expect(screen.getByText("60%")).toBeTruthy();
  expect(screen.getByText("4 estimated")).toBeTruthy();
});

describe("a listed job's energy", () => {
  it("says its host's measurement, an estimate with a tilde, and a dash for neither", () => {
    expect(listEnergyWords(aJob({ energy: { source: "rapl", active_uj: 5_800_000_000, idle_uj: 1 } }))).toBe("5.8 kJ");
    expect(listEnergyWords(aJob({ energy: { source: "estimate", active_uj: 567_000_000, idle_uj: 0 } }))).toBe("~567.0 J");
    expect(listEnergyWords(aJob({ energy: null }))).toBe("-");
  });
});
