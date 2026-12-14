import { grouped } from "../src/jobs/words";
import { agentSummary, branchOf, moving, pullRequestsOf, startSettled, stateWord } from "../src/workspaces/words";
import { aWorkspace } from "./fixtures";

describe("a workspace's words", () => {
  it("says a state it knows in words, and one it does not as the API wrote it", () => {
    expect(stateWord("needs_recovery")).toBe("Needs recovery");
    expect(stateWord("something_new")).toBe("something_new");
  });

  it("follows a workspace that is moving, or that has a request not carried out", () => {
    expect(moving(aWorkspace({ state: "creating" }))).toBe(true);
    expect(moving(aWorkspace({ state: "running", request: "suspend" }))).toBe(true);
    expect(moving(aWorkspace({ state: "running" }))).toBe(false);
    expect(moving(aWorkspace({ state: "suspended" }))).toBe(false);
  });

  it("names the branch billet knows, a fork's first", () => {
    expect(branchOf(aWorkspace({ branch: "billet/f", checkout_branch: "c", ref: "r" }))).toBe("billet/f");
    expect(branchOf(aWorkspace({ checkout_branch: "c", ref: "r" }))).toBe("c");
    expect(branchOf(aWorkspace({ ref: "main" }))).toBe("main");
    expect(branchOf(aWorkspace())).toBe("");
  });

  it("searches GitHub for the pull requests of that branch, or the repository's", () => {
    expect(pullRequestsOf(aWorkspace({ ref: "fix/login" }))).toBe(
      "https://github.com/acme/web/pulls?q=is%3Apr%20head%3Afix%2Flogin",
    );
    expect(pullRequestsOf(aWorkspace())).toBe("https://github.com/acme/web/pulls");
  });

  it("says the agent as its guest reports it, and a read that failed as could-not-tell", () => {
    expect(agentSummary({ read: "read", reported_by: "guest", session: "up", state: "waiting" })).toBe(
      "running, waiting for you",
    );
    expect(agentSummary({ read: "unknown", reported_by: "guest", why: "node_too_old" })).toBe(
      "could not be read (node too old)",
    );
    expect(agentSummary(undefined)).toBe("");
  });

  it("settles an agent start only on its own request's outcome, never while it starts", () => {
    const agent = { read: "read", reported_by: "guest", start_request: "s-1", start_outcome: "started" } as const;
    expect(startSettled(agent, "s-1")).toBe("started");
    expect(startSettled(agent, "s-2", "s-1")).toBe("");
    expect(startSettled(agent, "s-2")).toBe("replaced by a later start");
    expect(startSettled({ read: "read", reported_by: "guest" }, "s-2")).toBe("");
    expect(startSettled({ ...agent, start_outcome: "starting" }, "s-1")).toBe("");
    expect(startSettled({ ...agent, read: "unknown" }, "s-1")).toBe("");
  });
});

describe("a count's words", () => {
  it("groups thousands with commas, whatever the browser's locale, and keeps a figure's decimals", () => {
    expect(grouped(0)).toBe("0");
    expect(grouped(999)).toBe("999");
    expect(grouped(1290)).toBe("1,290");
    expect(grouped(1_234_567)).toBe("1,234,567");
    expect(grouped(-12_345)).toBe("-12,345");
    expect(grouped(1234.56, 1)).toBe("1,234.6");
    expect(grouped(102.6, 1)).toBe("102.6");
    expect(grouped(-0.04, 1)).toBe("0.0");
    expect(grouped(Number.NaN)).toBe("NaN");
  });
});
