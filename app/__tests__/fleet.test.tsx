import { render, screen } from "@testing-library/react-native";

import { FleetView, readWords, share, totals, waitingWords, type Fleet, type Host, type Tier } from "../src/screens/fleet";
import { Nav } from "../src/ui/shell";

const now = new Date("2026-12-11T21:00:10Z");

const host = (over: Partial<Host>): Host => ({
  name: "host-01",
  provider: "firecracker",
  site: "",
  state: "serving",
  cordoned_at: "",
  vcpu: 120,
  memory_bytes: 480 * 2 ** 30,
  charged_vcpu: 38,
  charged_memory_bytes: 148 * 2 ** 30,
  job_leases: 6,
  computes: 2,
  ...over,
});

const tier = (over: Partial<Tier>): Tier => ({
  tier: "large",
  waiting: 0,
  waiting_since: "",
  host_shortage: false,
  refusal: "",
  observed_at: "2026-12-11T21:00:05Z",
  unread: false,
  ...over,
});

const aFleet = (): Fleet => ({
  max_vcpu: 180,
  max_memory_bytes: 512 * 2 ** 30,
  read_at: "2026-12-11T21:00:00Z",
  hosts: [
    host({}),
    host({ name: "host-02", state: "draining", cordoned_at: "2026-12-11T20:00:00Z", vcpu: 48, charged_vcpu: 12, job_leases: 2, computes: 0 }),
    host({ name: "mac-01", provider: "tart", state: "offline", vcpu: 12, charged_vcpu: 6, job_leases: 1, computes: 0 }),
  ],
  tiers: [
    tier({ tier: "large", waiting: 2, waiting_since: "2026-12-11T20:57:00Z", host_shortage: true }),
    tier({ tier: "small" }),
    tier({ tier: "mac", unread: true, waiting: 0 }),
  ],
});

describe("the fleet", () => {
  it("totals what the hosts in contact contribute and are charged, and counts each state", () => {
    expect(totals(aFleet().hosts ?? [])).toEqual({
      vcpu: 168,
      chargedVcpu: 50,
      memory: 960 * 2 ** 30,
      chargedMemory: 296 * 2 ** 30,
      serving: 1,
      draining: 1,
      offline: 1,
    });
    expect(share(38, 120)).toBe(32);
    expect(share(5, 0)).toBe(0);
    expect(share(200, 100)).toBe(100);
  });

  it("says each queue, and one it could not read as could-not-tell, never as nothing waiting", () => {
    const [large, small, mac] = aFleet().tiers ?? [];
    expect(waitingWords(large!, now)).toBe("2 waiting for a host with room, the first for 3m");
    expect(waitingWords(small!, now)).toBe("nothing waiting");
    expect(waitingWords(mac!, now)).toBe("could not tell: its last report could not be read");
    expect(waitingWords(tier({ observed_at: "" }), now)).toBe("could not tell: its listener has reported nothing");
    expect(waitingWords(tier({ waiting: 1, refusal: "the tier is at its cap" }), now)).toBe("1 waiting (the tier is at its cap)");
    expect(readWords("2026-12-11T21:00:10Z", now)).toBe("Read just now");
  });

  it("draws every host with its state and what is charged of what it has", async () => {
    await render(<FleetView fleet={aFleet()} now={now} />);
    expect(screen.getByText("50 / 168")).toBeTruthy();
    expect(screen.getByText("1 serving · 1 draining · 1 offline")).toBeTruthy();
    expect(screen.getByText("a tier's queue could not be told")).toBeTruthy();
    expect(screen.getByText("38 / 120")).toBeTruthy();
    expect(screen.getByText("● draining")).toBeTruthy();
    expect(screen.getByText(/1 job · 0 workspace computes · as last charged; the host is not in contact/)).toBeTruthy();
    expect(screen.getByText("6 jobs · 2 workspace computes")).toBeTruthy();
  });
});

describe("the sidebar's fleet", () => {
  it("is shown only to a person whose session says they see it", async () => {
    const { rerender } = await render(<Nav path="/" />);
    expect(screen.queryByText("Capacity")).toBeNull();

    await rerender(<Nav path="/fleet" fleet />);
    expect(screen.getByText("Capacity")).toBeTruthy();
    expect(screen.getByRole("link", { name: "Capacity" }).props["aria-current"]).toBe("page");
  });
});
