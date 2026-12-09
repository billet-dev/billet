import { energySourceWords, joulesWords, type JobRecord } from "../src/jobs/words";
import { energyWords } from "../src/screens/jobscreen";
import { aJobRecord } from "./fixtures";

const usage = (over: Record<string, unknown>) =>
  ({ energy_active_uj: 0, energy_idle_uj: 0, energy_source: "", measured: { energy: true }, ...over }) as unknown as JobRecord["usage"];

describe("a job's energy", () => {
  it("says joules, kilojoules and megajoules, with kWh past one", () => {
    expect(joulesWords(337_000_000)).toBe("337.0 J");
    expect(joulesWords(5_823_800_000)).toBe("5.8 kJ");
    expect(joulesWords(24_236_000_000)).toBe("24.2 kJ");
    expect(joulesWords(1_840_000_000_000)).toBe("1.8 MJ");
    expect(joulesWords(7_200_000_000_000)).toBe("7.2 MJ (2.0 kWh)");
  });

  it("says what its host measured and from where, the idle draw beside a source that splits one off", () => {
    expect(energyWords(aJobRecord({ usage: usage({ energy_active_uj: 5_800_000_000, energy_idle_uj: 1_200_000_000, energy_source: "rapl" }) }))).toBe(
      "5.8 kJ used by the job, and 1.2 kJ of the host's idle draw, from the CPU's energy counter (RAPL), split into the job's share and the host's idle draw",
    );
    expect(energyWords(aJobRecord({ usage: usage({ energy_active_uj: 16_500_000_000, energy_idle_uj: 4_000_000_000, energy_source: "meter" }) }))).toBe(
      "16.5 kJ used by the job, and 4.0 kJ of the host's idle draw, from a meter at the wall plug, for the whole machine",
    );
    expect(energyWords(aJobRecord({ usage: usage({ energy_active_uj: 900_000_000, energy_source: "process" }) }))).toBe(
      "900.0 J used by the job, from macOS's own estimate for the VM's process, without the machine's idle draw",
    );
  });

  it("says an estimate as one, and nothing measured as not measured, never as no energy", () => {
    const estimate = { joules: 4200, vcpu: 4, duration_seconds: 300, assumed_utilization: 0.5, method: "m", min_watts_per_vcpu: 0.74, max_watts_per_vcpu: 3.5 };
    expect(energyWords(aJobRecord({ usage: usage({ measured: { energy: false } }), energy_estimate: estimate }))).toBe(
      "about 4.2 kJ, estimated rather than measured: 4 vCPUs for 5m 0s at an assumed 50% CPU",
    );
    expect(energyWords(aJobRecord({ usage: usage({ measured: {} }) }))).toBe("not measured");
    expect(energyWords(aJobRecord({ usage: null }))).toBe("not measured");
    expect(energySourceWords("solar")).toBe("a source this app does not know (solar)");
  });
});
