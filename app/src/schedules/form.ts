// A schedule as its form holds it, and the API's request and edit made of it. The rule is the
// API's editor's (every 1 to 12 days, weeks or months, at a half hour in the deployment's
// timezone), never cron, and every rule and bound is the API's to judge: what is here only
// shapes what a person typed into the API's words.
import { defaultMode } from "../agent/modes";
import type { components } from "../api/schema";

export type Schedule = components["schemas"]["apiwire.ScheduleResponse"];
export type ScheduleRequest = components["schemas"]["apiwire.ScheduleRequest"];
export type ScheduleEdit = components["schemas"]["apiwire.ScheduleEdit"];
export type ScheduleRule = components["schemas"]["apiwire.ScheduleRule"];
export type Run = components["schemas"]["apiwire.RunResponse"];

// The API's closed words a form's fields are sent as: what a person chose, which the API judges and refuses
// in its own words when it names none of them.
type Unit = ScheduleRule["unit"];
type Position = NonNullable<ScheduleRule["position"]>;
type MonthDay = NonNullable<ScheduleRule["day"]>;
type Mode = NonNullable<ScheduleRequest["permission_mode"]>;
type End = NonNullable<ScheduleRequest["end"]>;

export const units = ["day", "week", "month"] as const;
export const weekdays = ["monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"] as const;
export const positions = ["first", "second", "third", "fourth", "last"] as const;
export const monthDays = [...weekdays, "day", "weekday"] as const;
export { permissionModes } from "../agent/modes";
export const ends = ["destroy", "keep_hours", "keep"] as const;

// halfHours is every time a rule may name, HH:MM.
export const halfHours: string[] = Array.from({ length: 48 }, (_, i) =>
  `${String(Math.floor(i / 2)).padStart(2, "0")}:${i % 2 === 0 ? "00" : "30"}`,
);

export interface ScheduleForm {
  name: string;
  repository: string;
  ref: string;
  prompt: string;
  permissionMode: string;
  timeLimit: string;
  end: string;
  keepHours: string;
  interval: string;
  unit: string;
  days: string[];
  position: string;
  day: string;
  at: string;
}

export function emptyForm(): ScheduleForm {
  return {
    name: "",
    repository: "",
    ref: "",
    prompt: "",
    permissionMode: defaultMode,
    timeLimit: "1h",
    end: "destroy",
    keepHours: "",
    interval: "1",
    unit: "day",
    days: ["monday", "tuesday", "wednesday", "thursday", "friday"],
    position: "first",
    day: "monday",
    at: "09:00",
  };
}

export function formOf(s: Schedule): ScheduleForm {
  return {
    name: s.name,
    repository: s.repository,
    ref: s.ref ?? "",
    prompt: s.prompt,
    permissionMode: s.permission_mode,
    timeLimit: s.time_limit,
    end: s.end,
    keepHours: s.keep_hours ? String(s.keep_hours) : "",
    interval: String(s.rule.interval),
    unit: s.rule.unit,
    days: s.rule.days ?? [],
    position: s.rule.position || "first",
    day: s.rule.day || "monday",
    at: s.rule.at,
  };
}

// ruleOf is the rule a form names: days for a day rule of one or a week rule, a position and a
// day for a month rule, and nothing of the others, as the API's rule has them.
export function ruleOf(f: ScheduleForm): ScheduleRule {
  const rule: ScheduleRule = { interval: Number(f.interval), unit: f.unit as Unit, at: f.at };
  if (f.unit === "week" || (f.unit === "day" && Number(f.interval) === 1)) {
    rule.days = weekdays.filter((d) => f.days.includes(d));
  }
  if (f.unit === "month") {
    rule.position = f.position as Position;
    rule.day = f.day as MonthDay;
  }

  return rule;
}

export function requestOf(f: ScheduleForm): ScheduleRequest {
  const req: ScheduleRequest = {
    name: f.name.trim(),
    repository: f.repository.trim(),
    prompt: f.prompt,
    permission_mode: f.permissionMode as Mode,
    time_limit: f.timeLimit.trim(),
    end: f.end as End,
    rule: ruleOf(f),
  };
  if (f.ref.trim() !== "") {
    req.ref = f.ref.trim();
  }
  if (f.end === "keep_hours") {
    // A WHOLE NUMBER OR NONE the API takes: anything else is sent as 0, which it refuses in its
    // own words, never as JSON's null, which an edit would read as unchanged.
    const hours = Number(f.keepHours);
    req.keep_hours = Number.isInteger(hours) ? hours : 0;
  }

  return req;
}

function sameRule(a: ScheduleRule, b: ScheduleRule): boolean {
  const days = (r: ScheduleRule) => [...(r.days ?? [])].sort().join(",");

  return (
    a.interval === b.interval &&
    a.unit === b.unit &&
    a.at === b.at &&
    days(a) === days(b) &&
    (a.position ?? "") === (b.position ?? "") &&
    (a.day ?? "") === (b.day ?? "")
  );
}

// editOf is the API's edit of s to what f holds: each member that changed and none that did
// not, so an edit never writes back what someone else changed meanwhile.
export function editOf(s: Schedule, f: ScheduleForm): ScheduleEdit {
  const want = requestOf(f);
  const edit: ScheduleEdit = {};
  if ((want.ref ?? "") !== (s.ref ?? "")) {
    edit.ref = want.ref ?? "";
  }
  if (want.prompt !== s.prompt) {
    edit.prompt = want.prompt;
  }
  if (want.permission_mode !== s.permission_mode) {
    edit.permission_mode = want.permission_mode;
  }
  // A CLEARED TIME LIMIT is the API's default on a create, which an edit does not take: it asks
  // the default, an hour, by name.
  const limit = want.time_limit === "" ? "1h" : want.time_limit;
  if (limit !== s.time_limit) {
    edit.time_limit = limit;
  }
  if (want.end !== s.end) {
    edit.end = want.end;
  }
  if (want.end === "keep_hours" && want.keep_hours !== s.keep_hours) {
    edit.keep_hours = want.keep_hours;
  }
  if (!sameRule(ruleOf(f), s.rule)) {
    edit.rule = ruleOf(f);
  }

  return edit;
}

// withUnit is f counted in unit, with the days the API's editor gives a rule changed to it
// (schedule.Rule.WithUnit): a day rule weekdays, a week rule Monday, a month rule the first
// Monday. A unit chosen again changes nothing.
export function withUnit(f: ScheduleForm, unit: string): ScheduleForm {
  if (unit === f.unit) {
    return f;
  }
  switch (unit) {
    case "day":
      return { ...f, unit, days: ["monday", "tuesday", "wednesday", "thursday", "friday"] };
    case "week":
      return { ...f, unit, days: ["monday"] };
    case "month":
      return { ...f, unit, days: [], position: "first", day: "monday" };
  }

  return { ...f, unit };
}
