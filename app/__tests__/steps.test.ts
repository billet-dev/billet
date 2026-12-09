import { stepRows } from "../src/screens/jobscreen";

describe("a job's steps as its VM marked them", () => {
  it("says each step from the first's start and how long until the next began", () => {
    expect(
      stepRows([
        { name: "Set up runner", at_s: 1_796_805_524 },
        { name: "Checkout", at_s: 1_796_805_532 },
        { name: "Run tests", at_s: 1_796_805_697 },
        { name: "Complete runner", at_s: 1_796_806_077 },
      ]),
    ).toEqual([
      { name: "Set up runner", offset: "+0s", took: "8s" },
      { name: "Checkout", offset: "+8s", took: "2m 45s" },
      { name: "Run tests", offset: "+2m 53s", took: "6m 20s" },
      { name: "Complete runner", offset: "+9m 13s", took: null },
    ]);
  });

  it("says no time for a step whose next began before it, and none for no steps", () => {
    expect(stepRows([{ name: "a", at_s: 100 }, { name: "b", at_s: 90 }])).toEqual([
      { name: "a", offset: "+0s", took: null },
      { name: "b", offset: "earlier", took: null },
    ]);
    expect(stepRows([])).toEqual([]);
  });
});
