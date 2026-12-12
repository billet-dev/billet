import { act, render, screen } from "@testing-library/react-native";

import { answer, newApi } from "../src/api/client";
import { FleetScreen, FleetView, readWords, share, totals, waitingTotal, waitingWords, type Fleet, type Host, type Tier } from "../src/screens/fleet";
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
  stores: [
    { node: "host-01", store: "ceph", state: "closed", since: "2026-12-11T19:00:00Z", reported_at: "2026-12-11T21:00:00Z", failures: 0, reason: "", live: true },
    { node: "host-02", store: "ceph", state: "open", since: "2026-12-11T20:59:00Z", reported_at: "2026-12-11T21:00:00Z", failures: 4, reason: "timeout", live: true },
  ],
});

describe("the fleet", () => {
  it("totals what the hosts in contact contribute and what every host is charged, and counts each state", () => {
    expect(totals(aFleet().hosts ?? [])).toEqual({
      vcpu: 168,
      chargedVcpu: 56,
      memory: 960 * 2 ** 30,
      chargedMemory: 444 * 2 ** 30,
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
    expect(waitingWords(large!, now)).toBe("2 waiting for a host with room, the first for 3m; reported 5s ago");
    expect(waitingWords(small!, now)).toBe("nothing waiting in line; reported 5s ago");
    expect(waitingWords(mac!, now)).toBe("could not tell: its last report could not be read");
    expect(waitingWords(tier({ observed_at: "" }), now)).toBe("could not tell: its listener has reported nothing");
    expect(waitingWords(tier({ waiting: 1, refusal: "the tier is at its cap" }), now)).toBe("1 waiting (the tier is at its cap); reported 5s ago");
    // A SHORTAGE WITH NOTHING IN LINE IS SAID, never as nothing at all.
    expect(waitingWords(tier({ host_shortage: true }), now)).toBe("nothing waiting in line, short of a host with room; reported 5s ago");
    expect(readWords("2026-12-11T21:00:10Z", now)).toBe("Read just now");
  });

  it("totals the jobs waiting as unknown, or at least the known part, never a partial sum as the whole", () => {
    expect(waitingTotal([tier({ waiting: 2 }), tier({ waiting: 3 })])).toEqual({ value: "5", note: "for room, across every tier" });
    expect(waitingTotal([tier({ waiting: 2 }), tier({ unread: true })])).toEqual({ value: "at least 2", note: "1 of 2 tiers' queues could not be told" });
    expect(waitingTotal([tier({ unread: true }), tier({ observed_at: "" })])).toEqual({ value: "unknown", note: "no tier's queue could be told" });
  });

  it("draws every host with its state and what is charged of what it has", async () => {
    await render(<FleetView fleet={aFleet()} now={now} />);
    expect(screen.getByText("56 / 168")).toBeTruthy();
    expect(screen.getByText("1 serving · 1 draining · 1 offline")).toBeTruthy();
    expect(screen.getByText("at least 2")).toBeTruthy();
    expect(screen.getByText("1 of 3 tiers' queues could not be told")).toBeTruthy();
    expect(screen.getByText("38 / 120")).toBeTruthy();
    expect(screen.getByText("● draining")).toBeTruthy();
    expect(screen.getByText(/1 job · 0 workspace computes · as last charged; the host is not in contact/)).toBeTruthy();
    expect(screen.getByText("6 jobs · 2 workspace computes")).toBeTruthy();
    // A STORE IN A BREAKER'S TERMS, said as a person reads it: closed is in use.
    expect(screen.getByText("ceph: in use · since 2h ago")).toBeTruthy();
    expect(screen.getByText("ceph: not answering; jobs start cold · opened after 4 failures (timeout) · since 1m ago")).toBeTruthy();
  });
});

describe("the fleet's screen", () => {
  it("ends what it showed when the reader is no longer a viewer, and says a failed read is old", async () => {
    jest.useFakeTimers();
    try {
      let status = 200;
      let code = "unavailable";
      const fetchImpl = (async () => {
        if (status === 200) {
          return new Response(JSON.stringify(aFleet()), { status: 200, headers: { "Content-Type": "application/json" } });
        }
        const message = status === 403 ? "the fleet is shown only to the people this deployment names as its fleet viewers" : "the fleet could not be read; try again";

        return new Response(JSON.stringify({ error: { code: status === 403 ? "forbidden" : code, message } }), {
          status,
          headers: { "Content-Type": "application/json" },
        });
      }) as unknown as typeof fetch;
      const api = newApi("https://billet.example.com", fetchImpl);
      await render(<FleetScreen api={api} ask={(c) => answer(c)} now={() => now} />);
      await screen.findByText("● draining");

      status = 503;
      await act(async () => {
        jest.advanceTimersByTime(5_000);
      });
      expect(screen.getByText(/^The last read failed \(the fleet could not be read; try again\)/)).toBeTruthy();
      expect(screen.getByText("● draining")).toBeTruthy();

      status = 403;
      await act(async () => {
        jest.advanceTimersByTime(5_000);
      });
      expect(screen.queryByText("● draining")).toBeNull();
      expect(screen.getByText("the fleet is shown only to the people this deployment names as its fleet viewers")).toBeTruthy();
    } finally {
      jest.useRealTimers();
    }
  });

  it("ends what it showed when GitHub could not say the reader still owns an organisation", async () => {
    jest.useFakeTimers();
    try {
      let status = 200;
      const fetchImpl = (async () => {
        if (status === 200) {
          return new Response(JSON.stringify(aFleet()), { status: 200, headers: { "Content-Type": "application/json" } });
        }

        return new Response(JSON.stringify({ error: { code: "access_untold", message: "whether you own it could not be read" } }), {
          status,
          headers: { "Content-Type": "application/json" },
        });
      }) as unknown as typeof fetch;
      const api = newApi("https://billet.example.com", fetchImpl);
      await render(<FleetScreen api={api} ask={(c) => answer(c)} now={() => now} />);
      await screen.findByText("● draining");

      status = 503;
      await act(async () => {
        jest.advanceTimersByTime(5_000);
      });
      expect(screen.queryByText("● draining")).toBeNull();
      expect(screen.getByText("whether you own it could not be read")).toBeTruthy();
    } finally {
      jest.useRealTimers();
    }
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
