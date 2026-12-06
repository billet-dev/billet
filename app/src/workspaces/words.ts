// How the app says what the API answers of a workspace: its state, whether it is moving, the
// pull requests of its branch, and its agent as its guest reports it. Words only: nothing here
// decides what may be asked, which is the API's.
import type { components } from "../api/schema";

export type Workspace = components["schemas"]["apiwire.WorkspaceResponse"];
export type AgentState = components["schemas"]["apiwire.AgentState"];

const stateWords: Record<string, string> = {
  creating: "Creating",
  running: "Running",
  suspending: "Suspending",
  suspended: "Suspended",
  resuming: "Resuming",
  destroying: "Removing",
  destroyed: "Removed",
  failed: "Failed",
  needs_recovery: "Needs recovery",
  store_lost: "Storage lost",
};

// stateWord is a workspace's state in a person's words, or the API's own word for one this app
// does not know, never a guess.
export function stateWord(state: string): string {
  return stateWords[state] ?? state;
}

// moving says a workspace is on its way from one state to another, which a screen shows by
// reading it again.
export function moving(ws: Pick<Workspace, "state" | "request">): boolean {
  return ["creating", "suspending", "resuming", "destroying"].includes(ws.state) || ws.request !== "";
}

// branchOf is the branch billet knows a workspace's checkout is on, and how it knows: a fork's
// own branch, the branch its guest last said, or the ref it was created at; empty for none.
export function branchOf(ws: Pick<Workspace, "branch" | "checkout_branch" | "ref">): string {
  return ws.branch || ws.checkout_branch || ws.ref || "";
}

// pullRequestsOf is GitHub's search for a workspace's pull requests: those whose head is the
// branch billet knows, or the repository's open ones where it knows none. A search, never a
// record: billet does not record a workspace's pull request.
export function pullRequestsOf(ws: Pick<Workspace, "repository" | "branch" | "checkout_branch" | "ref">): string {
  const base = `https://github.com/${ws.repository.split("/").map(encodeURIComponent).join("/")}/pulls`;
  const branch = branchOf(ws);

  return branch === "" ? base : `${base}?q=${encodeURIComponent(`is:pr head:${branch}`)}`;
}

const sessionWords: Record<string, string> = {
  up: "running",
  down: "not running",
  restarting: "starting again after it ended",
  exited: "exited",
  unknown: "unknown",
};

const hookWords: Record<string, string> = {
  none: "",
  working: "working",
  waiting: "waiting for you",
  finished: "finished",
  unknown: "",
};

// agentSummary is a workspace's agent as its guest reports it, in one line: never billet's
// judgement, and could-not-tell as such.
export function agentSummary(agent: AgentState | null | undefined): string {
  if (!agent) {
    return "";
  }
  if (agent.read !== "read") {
    return `could not be read${agent.why ? ` (${agent.why.replaceAll("_", " ")})` : ""}`;
  }

  const session = sessionWords[agent.session ?? ""] ?? agent.session ?? "unknown";
  const hook = hookWords[agent.state ?? ""] ?? agent.state ?? "";

  return hook === "" ? session : `${session}, ${hook}`;
}

// startSettled says what became of an agent start its owner asked, once it is no longer under
// way: the outcome, or empty while it is starting or its guest has not said.
export function startSettled(agent: AgentState | null | undefined, request: string): string {
  if (!agent || agent.read !== "read" || agent.start_request !== request) {
    return "";
  }

  return agent.start_outcome && agent.start_outcome !== "starting" ? agent.start_outcome : "";
}
