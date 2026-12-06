import { editOf, emptyForm, formOf, halfHours, permissionModes, requestOf, ruleOf, type Schedule } from "../src/schedules/form";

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
});
