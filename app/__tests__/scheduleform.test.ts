import {
  editOf,
  emptyForm,
  formOf,
  halfHours,
  permissionModes,
  requestOf,
  ruleOf,
  type Schedule,
  withUnit,
} from "../src/schedules/form";

function aSchedule(over: Partial<Schedule> = {}): Schedule {
  return {
    id: "s-1",
    name: "nightly",
    repository: "acme/web",
    prompt: "Fix the flaky test.",
    agent: "claude-code",
    permission_mode: "acceptEdits",
    time_limit: "1h",
    end: "destroy",
    rule: { interval: 1, unit: "day", days: ["monday", "friday"], at: "09:00" },
    description: "Every weekday at 9:00 AM",
    timezone: "UTC",
    paused: false,
    created_at: "2026-12-06T10:00:00Z",
    updated_at: "2026-12-06T10:00:00Z",
    made_by: { recorded: true, client: "billet-cli", own_hand: true, description: "through billet's command line, your own hand" },
    changed_by: { recorded: true, client: "session", own_hand: true, description: "through a browser session, your own hand" },
    ...over,
  };
}

describe("a schedule's form", () => {
  it("offers every half hour of a day, and nothing else", () => {
    expect(halfHours).toHaveLength(48);
    expect(halfHours[0]).toBe("00:00");
    expect(halfHours[19]).toBe("09:30");
    expect(halfHours[47]).toBe("23:30");
  });

  it("names days for a daily rule of one and a weekly rule, a day of the month for a monthly one", () => {
    const f = emptyForm();
    expect(ruleOf({ ...f, interval: "1", unit: "day", days: ["friday", "monday"] })).toEqual({
      interval: 1,
      unit: "day",
      at: "09:00",
      days: ["monday", "friday"],
    });
    expect(ruleOf({ ...f, interval: "3", unit: "day" })).toEqual({ interval: 3, unit: "day", at: "09:00" });
    expect(ruleOf({ ...f, unit: "month", position: "last", day: "weekday" })).toEqual({
      interval: 1,
      unit: "month",
      at: "09:00",
      position: "last",
      day: "weekday",
    });
  });

  it("asks for a new schedule in the API's words, a ref and keep hours only when given", () => {
    const req = requestOf({ ...emptyForm(), name: " nightly ", repository: "acme/web", prompt: "do it" });
    expect(req.ref).toBeUndefined();
    expect(req.keep_hours).toBeUndefined();
    expect(req.name).toBe("nightly");
    expect(req.permission_mode).toBe("auto");
    expect(permissionModes).toEqual(["auto", "acceptEdits", "bypassPermissions"]);
    expect(requestOf({ ...emptyForm(), end: "keep_hours", keepHours: "6" }).keep_hours).toBe(6);
  });

  it("edits only what changed, and nothing for a form left as it was", () => {
    const s = aSchedule();
    expect(editOf(s, formOf(s))).toEqual({});

    const f = formOf(s);
    expect(editOf(s, { ...f, prompt: "Fix it twice.", days: ["friday", "monday"] })).toEqual({
      prompt: "Fix it twice.",
    });
    expect(editOf(s, { ...f, at: "21:30" })).toEqual({
      rule: { interval: 1, unit: "day", at: "21:30", days: ["monday", "friday"] },
    });
    expect(editOf(s, { ...f, end: "keep_hours", keepHours: "4" })).toEqual({ end: "keep_hours", keep_hours: 4 });
  });

  it("never sends back a mode no schedule is saved in, nor a member left as it was", () => {
    const old = aSchedule({ permission_mode: "default" });
    expect(editOf(old, formOf(old))).toEqual({});
    expect(editOf(old, { ...formOf(old), permissionMode: "auto" })).toEqual({ permission_mode: "auto" });

    const monthly = aSchedule({ rule: { interval: 2, unit: "month", position: "last", day: "friday", at: "18:00" } });
    expect(editOf(monthly, formOf(monthly))).toEqual({});
    const every3 = aSchedule({ rule: { interval: 3, unit: "day", at: "07:30" } });
    expect(editOf(every3, formOf(every3))).toEqual({});
    const asAnswered = aSchedule({ time_limit: "1h0m0s" });
    expect(editOf(asAnswered, formOf(asAnswered))).toEqual({});
  });

  it("clears a ref, leaves keep hours behind, and asks an hour for a cleared time limit", () => {
    const s = aSchedule({ ref: "main", end: "keep_hours", keep_hours: 6, time_limit: "2h0m0s" });
    const f = formOf(s);
    expect(editOf(s, { ...f, ref: "" })).toEqual({ ref: "" });
    expect(editOf(s, { ...f, end: "destroy" })).toEqual({ end: "destroy" });
    expect(editOf(s, { ...f, timeLimit: "" })).toEqual({ time_limit: "1h" });
  });

  it("sends keep hours that are no whole number as 0, which the API refuses, never as null", () => {
    expect(requestOf({ ...emptyForm(), end: "keep_hours", keepHours: "6h" }).keep_hours).toBe(0);
    expect(JSON.stringify(requestOf({ ...emptyForm(), end: "keep_hours", keepHours: "abc" }))).toContain(
      '"keep_hours":0',
    );
  });

  it("reads an interval as the number it is, and gives a changed unit the editor's days", () => {
    expect(ruleOf({ ...emptyForm(), interval: "01" }).days).toEqual([
      "monday",
      "tuesday",
      "wednesday",
      "thursday",
      "friday",
    ]);

    const f = emptyForm();
    expect(withUnit(f, "week").days).toEqual(["monday"]);
    const month = withUnit({ ...f, days: ["sunday"] }, "month");
    expect(month.days).toEqual([]);
    expect([month.position, month.day]).toEqual(["first", "monday"]);
    expect(withUnit(month, "day").days).toEqual(["monday", "tuesday", "wednesday", "thursday", "friday"]);
    expect(withUnit(f, "day")).toBe(f);
  });
});
