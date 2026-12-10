// How the app says what the API answers of a job: its state, how long it waited and ran, its
// workflow and its run on GitHub. Words only: the state, the durations and who may see a job are
// the API's, and nothing here decides any of them.
import type { components } from "../api/schema";

export type Job = components["schemas"]["api.JobSummary"];
export type JobList = components["schemas"]["api.JobList"];
export type JobRecord = components["schemas"]["jobrecord.RecordForReader"];

const stateWords: Record<string, string> = {
  waiting: "Waiting",
  running: "Running",
  finished: "Finished",
  ended: "Lease ended, no result recorded",
};

// stateWord is a job's state in a person's words, or the API's own word for one this app does not
// know, never a guess.
export function stateWord(state: string): string {
  return stateWords[state] ?? state;
}

// durationWords is a duration the API measured in milliseconds, in hours, minutes and seconds, or
// "not recorded" for one it did not. A wait is GitHub's clock against billet's, so it can be a
// little below zero, which is said with its sign rather than hidden.
export function durationWords(ms: number | null | undefined): string {
  if (ms === null || ms === undefined) {
    return "not recorded";
  }
  let s = Math.floor(Math.abs(ms) / 1000);
  const sign = ms < 0 && s > 0 ? "-" : "";
  const h = Math.floor(s / 3600);
  s -= h * 3600;
  const m = Math.floor(s / 60);
  s -= m * 60;
  if (h > 0) {
    return `${sign}${h}h ${m}m`;
  }
  if (m > 0) {
    return `${sign}${m}m ${s}s`;
  }

  return `${sign}${s}s`;
}

// agoWords is how long before now a time of the ledger's was, tersely ("12s", "5m", "3h", "2d");
// empty for none recorded or one that does not read, and "now" for one ahead of the clock.
export function agoWords(rfc3339: string, now: Date): string {
  if (rfc3339 === "") {
    return "";
  }
  const t = new Date(rfc3339).getTime();
  if (Number.isNaN(t)) {
    return "";
  }
  const s = Math.floor((now.getTime() - t) / 1000);
  if (s < 1) {
    return "now";
  }
  if (s < 60) {
    return `${s}s`;
  }
  if (s < 3600) {
    return `${Math.floor(s / 60)}m`;
  }
  if (s < 86_400) {
    return `${Math.floor(s / 3600)}h`;
  }

  return `${Math.floor(s / 86_400)}d`;
}

// grouped is a count with its thousands grouped by commas ("1,290"), or a figure with its decimals
// kept ("1,234.5" for 1234.5 at one place); never the browser's locale, so every screen and test
// says it alike.
export function grouped(n: number, decimals = 0): string {
  if (!Number.isFinite(n)) {
    return String(n);
  }
  const fixed = Math.abs(n).toFixed(decimals);
  const [whole, frac] = fixed.split(".");
  const sign = n < 0 && Number(fixed) !== 0 ? "-" : "";

  return `${sign}${whole!.replace(/\B(?=(\d{3})+(?!\d))/g, ",")}${frac !== undefined ? `.${frac}` : ""}`;
}

// shortDuration is a duration as a list's column says it, in its two largest units without
// spaces ("4m14s", "1h05m", "38s"); a dash for none recorded.
export function shortDuration(ms: number | null | undefined): string {
  if (ms === null || ms === undefined) {
    return "–";
  }
  let s = Math.floor(Math.abs(ms) / 1000);
  const sign = ms < 0 && s > 0 ? "-" : "";
  const h = Math.floor(s / 3600);
  s -= h * 3600;
  const m = Math.floor(s / 60);
  s -= m * 60;
  if (h > 0) {
    return `${sign}${h}h${String(m).padStart(2, "0")}m`;
  }
  if (m > 0) {
    return `${sign}${m}m${String(s).padStart(2, "0")}s`;
  }

  return `${sign}${s}s`;
}

// workflowOf is a workflow ref, owner/name/path@ref, as its file and its ref; the ref empty where
// the ref names none.
export function workflowOf(ref: string): { file: string; ref: string } {
  const at = ref.indexOf("@");
  const workflow = at < 0 ? ref : ref.slice(0, at);
  const parts = workflow.split("/");

  return { file: parts.length > 2 ? parts.slice(2).join("/") : workflow, ref: at < 0 ? "" : ref.slice(at + 1) };
}

// refWords is a git ref without the prefix every branch carries.
export function refWords(ref: string): string {
  return ref.startsWith("refs/heads/") ? ref.slice("refs/heads/".length) : ref;
}

// runUrl is the job's run on GitHub, at the attempt it ran in where that is recorded, or empty
// where no run is known.
export function runUrl(repository: string, run: number, attempt: number): string {
  if (repository === "" || run <= 0) {
    return "";
  }
  const repo = repository.split("/").map(encodeURIComponent).join("/");

  return `https://github.com/${repo}/actions/runs/${run}${attempt > 0 ? `/attempts/${attempt}` : ""}`;
}

// joulesWords is an energy in microjoules as people read it: joules, kilojoules or megajoules, a
// tenth of each; a kilowatt-hour is 3.6 MJ, and kWh is said beside the megajoules past one.
export function joulesWords(microjoules: number): string {
  const j = microjoules / 1e6;
  if (j >= 1e6) {
    const kwh = j / 3.6e6;
    return `${grouped(j / 1e6, 1)} MJ${kwh >= 1 ? ` (${grouped(kwh, 1)} kWh)` : ""}`;
  }
  if (j >= 1000) {
    return `${grouped(j / 1000, 1)} kJ`;
  }

  return `${grouped(j, 1)} J`;
}

// kwhWords is a fleet's energy in kilowatt-hours, the unit a bill uses, with joules under a
// tenth of one.
export function kwhWords(microjoules: number): string {
  const kwh = microjoules / 3.6e12;

  return kwh >= 0.1 ? `${grouped(kwh, kwh >= 100 ? 0 : 1)} kWh` : joulesWords(microjoules);
}

// energySourceShort is a source in a word or two, for a tile or a table.
export function energySourceShort(source: string): string {
  return (
    { rapl: "CPU counter", "rapl-unsplit": "CPU counter, idle inside", meter: "wall-plug meter", process: "macOS estimate", estimate: "estimated" }[
      source
    ] ?? (source || "source not recorded")
  );
}

// energySourceWords is where a job's energy figure came from, as the host recorded it.
export function energySourceWords(source: string | undefined): string {
  switch (source) {
    case "rapl":
      return "the CPU's energy counter (RAPL), split into the job's share and the host's idle draw";
    case "rapl-unsplit":
      return "the CPU's energy counter (RAPL), with the host's idle draw inside it";
    case "meter":
      return "a meter at the wall plug, for the whole machine";
    case "process":
      return "macOS's own estimate for the VM's process, without the machine's idle draw";
    case undefined:
    case "":
      return "a source not recorded";
    default:
      return `a source this app does not know (${source})`;
  }
}

// bytesWords is a count of bytes as people read it, in powers of 1024.
export function bytesWords(n: number): string {
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }

  return `${i === 0 ? v : v.toFixed(1)} ${units[i]}`;
}

// when is one of the ledger's times in the browser's own words, empty for one not recorded, and
// as written for one it cannot read.
export function when(rfc3339: string): string {
  if (rfc3339 === "") {
    return "";
  }
  const t = new Date(rfc3339);

  return Number.isNaN(t.getTime()) ? rfc3339 : t.toLocaleString();
}

// plainText is a line a job wrote without the terminal's escape sequences (its colours, its
// cursor moves, a window title it set) and without any other control character but a tab, so
// what shows is the text alone. It decides nothing: the line is shown as text either way.
export function plainText(line: string): string {
  return line
    .replace(/\u001b\[[0-?]*[ -/]*[@-~]/g, "")
    .replace(/\u001b\][^\u0007\u001b]*(?:\u0007|\u001b\\)/g, "")
    .replace(/\u001b[@-_]?/g, "")
    .replace(/[\u0000-\u0008\u000a-\u001f\u007f]/g, "");
}

// The windows a list may be asked for, in days: the API's own default is seven.
export const windows = ["1", "7", "30"] as const;

// windowOf is the window of the last days days ending at now, as the API's since and until take
// it, fixed once so every page of one list is read over the same window.
export function windowOf(days: number, now: Date): { since: string; until: string } {
  const until = new Date(Math.floor(now.getTime() / 1000) * 1000);

  return {
    since: new Date(until.getTime() - days * 86_400_000).toISOString().replace(".000Z", "Z"),
    until: until.toISOString().replace(".000Z", "Z"),
  };
}
