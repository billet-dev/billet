import { fireEvent, render, screen } from "@testing-library/react-native";

import { barsOf, networkOf, shownRows, type DestinationRow } from "../src/jobs/network";
import { stripOf } from "../src/jobs/strip";
import type { JobRecord } from "../src/jobs/words";
import { factsOf, JobView } from "../src/screens/jobscreen";
import { axisOf, countFacts, cutOf, JobNetworkView } from "../src/screens/jobnetwork";
import { SeriesView } from "../src/screens/jobusage";
import { aJobRecord } from "./fixtures";

type Usage = NonNullable<JobRecord["usage"]>;
type Destinations = NonNullable<Usage["destinations"]>;

const at = (iso: string) => Date.parse(iso);
const start = at("2026-12-06T10:00:02Z");
const startS = start / 1000;

function aUsage(destinations: Destinations | null): Usage {
  return { destinations } as unknown as Usage;
}

function someDestinations(over: Partial<Destinations> = {}): Destinations {
  return {
    destinations: [
      { addr: "140.82.112.3", sent_bytes: 2_000, received_bytes: 9_000_000, connections: 3, unanswered: 0, timed_replies: 3, slow_replies: 1, slowest_reply_ms: 1500 },
      { addr: "151.101.1.6", sent_bytes: 50_000, received_bytes: 1_000, connections: 1, unanswered: 1, timed_replies: 0, slow_replies: 0, slowest_reply_ms: 0 },
    ],
    other: { addr: "", sent_bytes: 10, received_bytes: 2_000_000, connections: 2 },
    incomplete: false,
    unanswered_counted: true,
    replies_timed: true,
    opening_seconds: 10,
    openings: [
      { ordinal: 0, start: startS, sent_bytes: 1_000, received_bytes: 3_000_000, connections: 1 },
      { ordinal: 0, start: startS + 100, sent_bytes: 1_000, received_bytes: 6_000_000, connections: 2 },
      { ordinal: 1, start: startS + 290, sent_bytes: 50_000, received_bytes: 1_000, connections: 1 },
      { ordinal: 256, start: startS + 200, sent_bytes: 10, received_bytes: 2_000_000, connections: 2 },
    ],
    ...over,
  };
}

const names = { node: "epyc-1", recorded_at: "", listed: false, queries: 4, refused_queries: 0, denied_packets: 0, outside_resolver_packets: 0, ipv6_packets: 0, incomplete: false, names: [{ addr: "140.82.112.3", names: ["github.com"] }] } as unknown as JobRecord["egress"];

describe("a job's steps across its time", () => {
  it("lays each step from its mark to the next's, the last to the end, on shares of the axis", () => {
    const strip = stripOf(
      [
        { name: "checkout", at_s: startS },
        { name: "build", at_s: startS + 60 },
      ],
      start,
      start + 300_000,
    );
    expect(strip.unplaced).toBe(0);
    expect(strip.segments).toEqual([
      { name: "checkout", from: 0, to: 0.2, merged: 1 },
      { name: "build", from: 0.2, to: 1, merged: 1 },
    ]);
  });

  it("joins a run of steps each too narrow to name, and names a narrow step alone by its own name", () => {
    const strip = stripOf(
      [
        { name: "a", at_s: startS },
        { name: "b", at_s: startS + 1 },
        { name: "c", at_s: startS + 2 },
        { name: "long", at_s: startS + 3 },
        { name: "tail", at_s: startS + 299 },
      ],
      start,
      start + 300_000,
    );
    expect(strip.segments.map((s) => [s.name, s.merged])).toEqual([
      ["3 steps", 3],
      ["long", 1],
      ["tail", 1],
    ]);
  });

  it("says a step marked before the one ahead of it, or outside the axis, rather than drawing it", () => {
    const strip = stripOf(
      [
        { name: "before", at_s: startS - 100 },
        { name: "early", at_s: startS - 50 },
        { name: "back", at_s: startS + 50 },
        { name: "after", at_s: startS + 20 },
        { name: "late", at_s: startS + 400 },
      ],
      start,
      start + 300_000,
    );
    // "before" ends at "early", outside; "back" is followed by an earlier mark; "late" starts past the end.
    expect(strip.unplaced).toBe(3);
    expect(strip.segments.map((s) => s.name)).toEqual(["early", "after"]);
    // A STEP BEGUN BEFORE THE AXIS is drawn from its start.
    expect(strip.segments[0]!.from).toBe(0);
  });

  it("places nothing on an axis with no length", () => {
    expect(stripOf([{ name: "a", at_s: startS }], start, start)).toEqual({ segments: [], unplaced: 1, cut: { dropped: 0, partial: false } });
  });
});

describe("a job's network", () => {
  it("is none without a usage report, retired past the retention, and unmeasured where its host did not total it", () => {
    expect(networkOf(aJobRecord()).state).toBe("none");
    expect(networkOf(aJobRecord({ detail_retired_at: "2026-12-09T00:00:00Z" }))).toEqual({ state: "retired", at: "2026-12-09T00:00:00Z" });
    expect(networkOf(aJobRecord({ usage: aUsage(null) })).state).toBe("unmeasured");
  });

  it("joins each address to the names it answered for, its openings by ordinal, and the traffic beyond them", () => {
    const net = networkOf(aJobRecord({ usage: aUsage(someDestinations()), egress: names }));
    if (net.state !== "measured") {
      throw new Error(net.state);
    }
    expect(net.rows[0]!.names).toEqual(["github.com"]);
    expect(net.rows[1]!.names).toEqual([]);
    expect(net.rows[0]!.openings.map((o) => o.start)).toEqual([startS, startS + 100]);
    expect(net.rows[1]!.openings.map((o) => o.sent)).toEqual([50_000]);
    expect(net.other?.connections).toBe(2);
    expect(net.other?.openings.map((o) => o.start)).toEqual([startS + 200]);
    const quiet = networkOf(aJobRecord({ usage: aUsage(someDestinations({ other: { addr: "", sent_bytes: 0, received_bytes: 0, connections: 0 } })) }));
    expect(quiet.state === "measured" && quiet.other).toBeNull();
    // CONNECTIONS THAT MOVED NO BYTE, unanswered ones among them, are still traffic beyond the named.
    const unanswered = networkOf(aJobRecord({ usage: aUsage(someDestinations({ other: { addr: "", sent_bytes: 0, received_bytes: 0, connections: 2 } })) }));
    expect(unanswered.state === "measured" && unanswered.other?.connections).toBe(2);
    expect(net.rows[0]!.slowestMs).toBe(1500);
    // NO TIMED REPLY is no slowest reply, never a reply of none.
    expect(net.rows[1]!.slowestMs).toBeNull();
  });

  it("says nothing of unanswered or slow connections where its host did not count them", () => {
    const net = networkOf(aJobRecord({ usage: aUsage(someDestinations({ unanswered_counted: false, replies_timed: false })) }));
    if (net.state !== "measured") {
      throw new Error(net.state);
    }
    expect(net.rows.map((r) => [r.unanswered, r.timed, r.slow, r.slowestMs])).toEqual([
      [null, null, null, null],
      [null, null, null, null],
    ]);
  });

  it("finds a destination by its address or a name, ignoring case, and sorts by the bytes chosen", () => {
    const row = (addr: string, received: number, sent: number, n: string[] = []): DestinationRow => ({ addr, names: n, received, sent, connections: 1, unanswered: null, timed: null, slow: null, slowestMs: null, openings: [] });
    const rows = [row("10.0.0.1", 5, 1), row("10.0.0.2", 1, 9, ["Registry.npmjs.org"]), row("10.0.0.3", 5, 0)];
    expect(shownRows(rows, "", "received").map((r) => r.addr)).toEqual(["10.0.0.1", "10.0.0.3", "10.0.0.2"]);
    expect(shownRows(rows, "", "sent").map((r) => r.addr)).toEqual(["10.0.0.2", "10.0.0.1", "10.0.0.3"]);
    expect(shownRows(rows, "npmjs", "received").map((r) => r.addr)).toEqual(["10.0.0.2"]);
    expect(shownRows(rows, "0.0.3", "received").map((r) => r.addr)).toEqual(["10.0.0.3"]);
  });

  it("draws each bucket its width on the axis, against the row's tallest, leaving out what is outside it", () => {
    const openings = [
      { start: startS, received: 50, sent: 0 },
      { start: startS + 150, received: 100, sent: 0 },
      { start: startS + 400, received: 999, sent: 0 },
      { start: startS - 5, received: 100, sent: 0 },
    ];
    const bars = barsOf(openings, "received", 30, start, start + 300_000);
    expect(bars).toEqual([
      { from: 0, to: 0.1, height: 0.5 },
      { from: 0.5, to: 0.6, height: 1 },
      { from: 0, to: 25 / 300, height: 1 },
    ]);
    expect(barsOf(openings, "sent", 30, start, start + 300_000)).toEqual([]);
    expect(barsOf(openings, "received", 0, start, start + 300_000)).toEqual([]);
  });

  it("shows each destination with its names and counts, and narrows by a search", async () => {
    await render(<JobNetworkView rec={aJobRecord({ usage: aUsage(someDestinations()), egress: names })} />);
    expect(screen.getByLabelText("140.82.112.3")).toBeTruthy();
    expect(screen.getByText("github.com (as the guest's resolver answered for it)")).toBeTruthy();
    expect(screen.getByText("3 connections  ·  0 unanswered  ·  1 of 3 timed first replies slow, the slowest 1500 ms")).toBeTruthy();
    expect(screen.getByText("1 connection  ·  1 unanswered")).toBeTruthy();
    // THE OTHER ROW'S BYTES ARE IN THE TOTAL, and its count is named apart from the addresses.
    expect(screen.getByText("2 named destinations, and other traffic  ·  10.5 MiB received  ·  50.8 KiB sent")).toBeTruthy();
    expect(screen.getByLabelText("Every other destination")).toBeTruthy();

    const field = screen.getByLabelText("Search destinations");
    await fireEvent.changeText(field, "github");
    await fireEvent(field, "submitEditing");
    expect(screen.getByLabelText("140.82.112.3")).toBeTruthy();
    expect(screen.queryByLabelText("151.101.1.6")).toBeNull();
    expect(screen.queryByLabelText("Every other destination")).toBeNull();
  });

  it("says a host that did not total the traffic as one that did not, never as nothing sent", async () => {
    await render(<JobNetworkView rec={aJobRecord({ usage: aUsage(null) })} />);
    expect(screen.getByText(/did not total this job's traffic by destination/)).toBeTruthy();
  });

  it("says every figure is a lower bound where its host may have missed connections", async () => {
    await render(<JobNetworkView rec={aJobRecord({ usage: aUsage(someDestinations({ incomplete: true })) })} />);
    expect(screen.getByText(/the byte and connection totals are lower bounds/)).toBeTruthy();
    // ROUNDED DOWN, a lower bound never claims more than was recorded: 11,001,000 bytes are 10.49 MiB.
    expect(screen.getByText(/at least 10\.4 MiB received/)).toBeTruthy();
  });
});

describe("a job page's facts", () => {
  it("takes the wait and the run from the API, and says one not recorded", () => {
    const facts = Object.fromEntries(factsOf(aJobRecord({ memory_bytes: 4 * 2 ** 30 })).map((f) => [f.label, f.value]));
    expect(facts.Waited).toBe("4s");
    expect(facts.Ran).toBe("5m 0s");
    expect(facts.Commit).toBe("abc123");
    expect(facts.Runner).toBe("small, 2 vCPU, 4.0 GiB");
    const none = Object.fromEntries(factsOf(aJobRecord({ wait_ms: null, run_ms: null })).map((f) => [f.label, f.value]));
    expect(none.Waited).toBe("not recorded");
    expect(none.Ran).toBe("not recorded");
  });

  it("says a job with no result yet is still running, and leaves out what the ledger does not hold", () => {
    const facts = factsOf(aJobRecord({ run_ms: null, result: "", conclusion: "", head_branch: "", node: "" }));
    expect(facts.find((f) => f.label === "Ran")?.value).toBe("still running");
    expect(facts.map((f) => f.label)).not.toContain("Branch");
    expect(facts.map((f) => f.label)).not.toContain("Host");
  });

  it("offers a Network tab for a job that reached a host, and none for one that never did", async () => {
    const { rerender } = await render(<JobView rec={aJobRecord()} />);
    expect(screen.getByTestId("tab-network")).toBeTruthy();
    await rerender(<JobView rec={aJobRecord({ node: "" })} />);
    expect(screen.queryByTestId("tab-network")).toBeNull();
  });
});

describe("the usage tab's steps", () => {
  it("draws the VM's steps over the charts, on the series' own start", async () => {
    const point = (offset_ms: number, cpu_us: number) => ({ offset_ms, cpu_us, memory_bytes: 0, disk_read_bytes: 0, disk_write_bytes: 0, net_rx_bytes: 0, net_tx_bytes: 0, energy_uj: 0, gap: "" });
    const series = { unavailable: "", live: false, started_at: "2026-12-06T10:00:00Z", interval_ms: 1000, samples: 3, unmeasured: [], points: [point(0, 0), point(60_000, 1), point(120_000, 2)] };
    const s0 = Date.parse(series.started_at) / 1000;
    await render(
      <SeriesView
        series={series}
        vcpu={2}
        memoryBytes={1 << 30}
        steps={[
          { name: "checkout", at_s: s0 + 30 },
          { name: "test", at_s: s0 + 60 },
        ]}
      />,
    );
    expect(screen.getByLabelText("Its steps, by its VM\'s clock, laid on its host\'s time with no correction between the two")).toBeTruthy();
    // A QUARTER IN, the first mark is drawn where the series puts it, never at the strip's start.
    expect(screen.getByLabelText("checkout").props.style).toEqual(expect.arrayContaining([expect.objectContaining({ left: "25%", width: "25%" })]));
    expect(screen.getByLabelText("test").props.style).toEqual(expect.arrayContaining([expect.objectContaining({ left: "50%", width: "50%" })]));
  });

  it("leaves the last step undrawn, and says why, where the VM's report left later ones out", async () => {
    const point = (offset_ms: number, cpu_us: number) => ({ offset_ms, cpu_us, memory_bytes: 0, disk_read_bytes: 0, disk_write_bytes: 0, net_rx_bytes: 0, net_tx_bytes: 0, energy_uj: 0, gap: "" });
    const series = { unavailable: "", live: false, started_at: "2026-12-06T10:00:00Z", interval_ms: 1000, samples: 3, unmeasured: [], points: [point(0, 0), point(60_000, 1), point(120_000, 2)] };
    const s0 = Date.parse(series.started_at) / 1000;
    await render(
      <SeriesView
        series={series}
        vcpu={2}
        memoryBytes={1 << 30}
        steps={[
          { name: "checkout", at_s: s0 + 30 },
          { name: "test", at_s: s0 + 60 },
        ]}
        cut={{ dropped: 2, partial: false }}
      />,
    );
    expect(screen.getByLabelText("checkout")).toBeTruthy();
    expect(screen.queryByLabelText("test")).toBeNull();
    expect(screen.getByText(/left out 2 later steps/)).toBeTruthy();
  });
});

describe("the network tab's edges", () => {
  it("says a listed tier's refusals, IPv6 among them, whether or not its host totalled the traffic", async () => {
    const egress = { node: "epyc-1", recorded_at: "", listed: true, queries: 10, refused_queries: 2, denied_packets: 0, outside_resolver_packets: 0, ipv6_packets: 12, incomplete: true, refused_names: [{ name: "evil.example", count: 2 }] } as unknown as JobRecord["egress"];
    await render(<JobNetworkView rec={aJobRecord({ egress })} />);
    expect(
      screen.getByText("Its tier lists the hosts it may reach. Its resolver saw 10 lookups and refused 2; its firewall refused 0 IPv4 and 12 IPv6 packets. It did not see all of the job's traffic, so these are what it observed."),
    ).toBeTruthy();
    expect(screen.getByText(/with the times observed: evil\.example \(2\)/)).toBeTruthy();
    expect(screen.getByText(/No usage report was recorded for this job/)).toBeTruthy();
  });

  it("says a running job's traffic comes later, and a retired job's detail as retired", async () => {
    // GITHUB'S RESULT CAN COME BEFORE THE REPORT, which the host sends as the VM is torn down.
    const { rerender } = await render(<JobNetworkView rec={aJobRecord({ result: "succeeded", conclusion: "" })} />);
    expect(screen.getByText(/No traffic by destination yet/)).toBeTruthy();
    await rerender(<JobNetworkView rec={aJobRecord({ detail_retired_at: "2026-12-09T00:00:00Z" })} />);
    expect(screen.getByText(/detail was retired at .*any traffic by destination is no longer kept/)).toBeTruthy();
  });

  it("draws across the series' own time widened to every opening, the host's clock alone", () => {
    const series = { first: "2026-12-06T10:00:05Z", last: "2026-12-06T10:04:05Z" } as unknown as NonNullable<Usage["series"]>;
    const rec = (d: Destinations | null) => aJobRecord({ usage: { ...aUsage(d), series } });
    const axis = (r: JobRecord) => axisOf(r, networkOf(r));
    expect(axis(rec(null))).toEqual({ from: at("2026-12-06T10:00:05Z"), to: at("2026-12-06T10:04:05Z") });
    // A CONNECTION OPENED AS THE VM BOOTED, before the sampler's first read, widens the axis to it.
    expect(axis(rec(someDestinations()))).toEqual({ from: start, to: start + 300_000 });
    // NO SERIES: the openings' own stretch, never the lease's times on the controller's clock.
    expect(axis(aJobRecord({ usage: aUsage(someDestinations()) }))).toEqual({ from: start, to: start + 300_000 });
    expect(axis(aJobRecord({ usage: aUsage(someDestinations({ opening_seconds: 0, openings: [] })) }))).toBeNull();
  });

  it("says when the openings or the time measured are not recorded, rather than drawing empty boxes", async () => {
    await render(<JobNetworkView rec={aJobRecord({ usage: aUsage(someDestinations({ opening_seconds: 0, openings: [] })) })} />);
    expect(screen.getByText("When its connections opened was not recorded by its host.")).toBeTruthy();
    expect(screen.queryAllByTestId("openings")).toHaveLength(0);
  });

  it("counts a destination's replies only where they were counted, a zero among them", () => {
    const row: DestinationRow = { addr: "a", names: [], received: 0, sent: 0, connections: 2, unanswered: 0, timed: 0, slow: 0, slowestMs: null, openings: [] };
    expect(countFacts(row)).toEqual(["2 connections", "0 unanswered"]);
    expect(countFacts({ ...row, unanswered: null, timed: null, slow: null })).toEqual(["2 connections"]);
    expect(countFacts({ ...row, timed: 2, slow: 0, slowestMs: 250 })).toEqual(["2 connections", "0 unanswered", "0 of 2 timed first replies slow, the slowest 250 ms"]);
  });

  it("leaves the last step undrawn where the VM's report left later ones out", () => {
    const strip = stripOf(
      [
        { name: "a", at_s: startS },
        { name: "b", at_s: startS + 100 },
      ],
      start,
      start + 300_000,
      { dropped: 3, partial: false },
    );
    // THE STEP BEFORE ENDS WHERE THE UNDRAWN ONE BEGAN, never stretched to the end.
    expect(strip.segments).toEqual([{ name: "a", from: 0, to: 1 / 3, merged: 1 }]);
    expect(strip.cut.dropped).toBe(3);
    expect(strip.unplaced).toBe(0);
    const partial = stripOf(
      [
        { name: "a", at_s: startS },
        { name: "b", at_s: startS + 100 },
      ],
      start,
      start + 300_000,
      { dropped: 0, partial: true },
    );
    expect(partial.segments.map((s) => s.name)).toEqual(["a"]);
  });

  it("says a step that ended exactly where the axis begins as outside it", () => {
    const strip = stripOf(
      [
        { name: "before", at_s: startS - 10 },
        { name: "first", at_s: startS },
      ],
      start,
      start + 300_000,
    );
    expect(strip.unplaced).toBe(1);
    expect(strip.segments.map((s) => s.name)).toEqual(["first"]);
  });

  it("counts two steps begun in one second at the axis's start with their neighbours, never as outside", () => {
    const strip = stripOf(
      [
        { name: "setup", at_s: startS },
        { name: "checkout", at_s: startS },
        { name: "build", at_s: startS + 150 },
      ],
      start,
      start + 300_000,
    );
    expect(strip.unplaced).toBe(0);
    // ONE SEGMENT, COUNTED, where the two begun in one second would paint over each other.
    expect(strip.segments).toEqual([
      { name: "2 steps", from: 0, to: 0.5, merged: 2 },
      { name: "build", from: 0.5, to: 1, merged: 1 },
    ]);
  });

  it("says a shape and a start the ledger does not hold as not recorded", () => {
    const facts = Object.fromEntries(factsOf(aJobRecord({ started_at: "", vcpu: 0, memory_bytes: 0 })).map((f) => [f.label, f.value]));
    expect(facts.Started).toBe("not recorded");
    expect(facts.Runner).toBe("small");
  });
});

describe("the network tab's second review", () => {
  it("says a row's byte totals as lower bounds, rounded down, where its host may have missed connections", async () => {
    await render(<JobNetworkView rec={aJobRecord({ usage: aUsage(someDestinations({ incomplete: true })) })} />);
    // 9,000,000 BYTES ARE 8.58 MiB, so at least 8.5 and never 8.6.
    expect(screen.getByText("at least 8.5 MiB in  ·  at least 1.9 KiB out")).toBeTruthy();
  });

  it("draws the steps and the bars on one axis, and the steps where the host did not split the openings", async () => {
    const series = { first: "2026-12-06T10:00:02Z", last: "2026-12-06T10:05:02Z" } as unknown as NonNullable<Usage["series"]>;
    const guest = { notice: "", verdict: "complete", why: "", channel: null, report: { steps: [{ name: "build", at_s: startS + 150 }], dropped: { steps: 0 } } } as unknown as JobRecord["guest"];
    const { rerender } = await render(<JobNetworkView rec={aJobRecord({ usage: { ...aUsage(someDestinations()), series }, guest })} />);
    // THE BUCKET AT 290 S OF 300 IS DRAWN AT 96.7%, the step at 150 S AT 50%, on the same axis.
    expect(screen.getByLabelText("build").props.style).toEqual(expect.arrayContaining([expect.objectContaining({ left: "50%" })]));
    expect(screen.getAllByTestId("openings")).toHaveLength(3);
    await rerender(<JobNetworkView rec={aJobRecord({ usage: { ...aUsage(someDestinations({ opening_seconds: 0, openings: [] })), series }, guest })} />);
    expect(screen.getByLabelText("build")).toBeTruthy();
    expect(screen.queryAllByTestId("openings")).toHaveLength(0);
  });

  it("leaves a step begun at the axis's end outside it", () => {
    const strip = stripOf(
      [
        { name: "a", at_s: startS },
        { name: "late", at_s: startS + 300 },
        { name: "later", at_s: startS + 310 },
      ],
      start,
      start + 300_000,
    );
    expect(strip.segments.map((s) => s.name)).toEqual(["a"]);
    expect(strip.unplaced).toBe(2);
  });

  it("reads a report's end from its dropped steps and its verdict", () => {
    const guest = (verdict: string, dropped: number) => ({ notice: "", verdict, why: "", channel: null, report: { steps: [], dropped: { steps: dropped } } }) as unknown as JobRecord["guest"];
    expect(cutOf(aJobRecord({ guest: guest("complete", 0) }))).toEqual({ dropped: 0, partial: false });
    expect(cutOf(aJobRecord({ guest: guest("partial", 0) }))).toEqual({ dropped: 0, partial: true });
    expect(cutOf(aJobRecord({ guest: guest("complete", 4) }))).toEqual({ dropped: 4, partial: false });
  });
});
