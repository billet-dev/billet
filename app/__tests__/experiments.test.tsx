import { render, screen } from "@testing-library/react-native";

import { ExperimentsBody, glance } from "../src/screens/experiments";

describe("what the data showed", () => {
  it("says slide 21's nine questions in its order and its outcome words, the Mac's memory a fail", () => {
    expect(glance.map((g) => g.outcome)).toEqual([
      "Fail: Mac memory",
      "Close match",
      "Measured",
      "Yes",
      "Measured",
      "Can't tell",
      "Pass (simulated)",
      "Mixed",
      "Pass, before the fix",
    ]);
  });

  it("draws every experiment with its caveats: a simulation said as one, snapshots before the fix, pinning inconclusive", async () => {
    await render(<ExperimentsBody />);
    for (const title of [
      "Jobs use a third of what they get",
      "Packing jobs onto shared cores slows them",
      "Slowing the CPU down wasted energy",
      "On real traffic, the effect was too noisy",
      "Turning off idle rented servers saves energy",
      "A smarter queue: mixed results",
      "Starting from a snapshot: 8x faster, with a catch",
    ]) {
      expect(screen.getByText(title)).toBeTruthy();
    }
    expect(screen.getByText(/A simulation, not a measurement, and rented servers only/)).toBeTruthy();
    expect(screen.getByText(/0\.76 s is not today's restore time/)).toBeTruthy();
    expect(screen.getByText(/^Inconclusive:/)).toBeTruthy();
    expect(screen.getByText("Over the 371 MiB margin on all 5 runs: a fail.")).toBeTruthy();
  });
});
