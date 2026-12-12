import { render, screen } from "@testing-library/react-native";

import { CachesView, outcomeWords, warmWords, type CacheOutcomes, type JobCaches } from "../src/screens/caches";

const kind = (over: Partial<CacheOutcomes>): CacheOutcomes => ({ cache: "image", observed: 0, warm: 0, cold: 0, outcomes: [], ...over });

const aRead = (): JobCaches => ({
  window: "7d",
  since: "2026-12-04T21:00:00Z",
  until: "2026-12-11T21:00:00Z",
  partial: false,
  jobs: 412,
  caches: [
    kind({ cache: "image", observed: 400, warm: 360, cold: 40, outcomes: [{ outcome: "warm", jobs: 360 }, { outcome: "cold", jobs: 40 }] }),
    kind({ cache: "actions", observed: 300, outcomes: [{ outcome: "served", jobs: 290 }, { outcome: "unavailable", jobs: 10 }] }),
    kind({ cache: "npm" }),
  ],
  repositories: [{ repository: "acme/api", jobs: 300, caches: [{ cache: "image", warm: 280, cold: 20 }] }],
});

describe("the caches", () => {
  it("says a share of warm restores only where there were restores, never a share of none", () => {
    expect(warmWords(360, 40)).toBe("90% warm of 400 jobs");
    expect(warmWords(0, 0)).toBe("no warm or cold recorded");
    expect(outcomeWords(kind({}))).toBe("nothing observed");
    expect(outcomeWords(aRead().caches![1]!)).toBe("served 290 · unavailable 10");
  });

  it("draws each cache and each repository, and says where the sizes are", async () => {
    await render(<CachesView caches={aRead()} />);
    expect(screen.getByText("412 jobs")).toBeTruthy();
    expect(screen.getByText("90% warm of 400 jobs")).toBeTruthy();
    expect(screen.getByText("300 jobs observed")).toBeTruthy();
    expect(screen.getByText("Docker images 93% warm of 300 jobs")).toBeTruthy();
    expect(screen.getByText(/`billet cache status` on a site host says what the store reports/)).toBeTruthy();
  });

  it("says a window with no job in it, never a page of zeros, and a partial one as only partly read", async () => {
    const { rerender } = await render(<CachesView caches={{ ...aRead(), jobs: 0, caches: [], repositories: [] }} />);
    expect(screen.getByText("No job you may see started in this window.")).toBeTruthy();
    await rerender(<CachesView caches={{ ...aRead(), partial: true, jobs: 0, caches: [], repositories: [] }} />);
    expect(screen.getByText(/^No job you may see is in the part of this window read/)).toBeTruthy();
  });
});
