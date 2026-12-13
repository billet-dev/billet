import { fireEvent, render, screen } from "@testing-library/react-native";

import { Refusal } from "../src/api/client";
import type { Run, Schedule } from "../src/schedules/form";
import { runLine, ScheduleView } from "../src/screens/schedules";

const s: Schedule = {
  id: "s-1",
  name: "nightly",
  repository: "acme/web",
  prompt: "Fix the flaky test.",
  agent: "claude-code",
  permission_mode: "default",
  permission_note: "The default permission mode asks before most tools.",
  time_limit: "1h",
  end: "keep_hours",
  keep_hours: 6,
  rule: { interval: 1, unit: "day", days: ["monday"], at: "09:00" },
  description: "Every Monday at 9:00 AM",
  timezone: "UTC",
  paused: false,
  next_run_in: "in 14 hours",
  created_at: "2026-12-06T10:00:00Z",
  updated_at: "2026-12-06T10:00:00Z",
  made_by: { recorded: true, client: "billet-cli", own_hand: true, description: "through billet's command line, your own hand" },
  changed_by: { recorded: true, client: "session", own_hand: true, description: "through a browser session, your own hand" },
};

const run: Run = {
  id: "r-1",
  schedule_id: "s-1",
  slot: "2026-12-07T09:00:00Z",
  state: "ended",
  outcome: "finished",
  workspace_id: "0123456789abcdef0123456789abcdef",
  workspace_name: "nightly-20261207-0900",
  branch: "fix/flaky",
  pr_number: 42,
  pr_url: "https://github.com/acme/web/pull/42",
  pr_by: "billet",
  session_url: "https://claude.ai/code",
  session_title: "nightly-20261207-0900",
  created_at: "2026-12-07T09:00:00Z",
};

function actions() {
  return { onEdit: jest.fn(), onPause: jest.fn(), onRunNow: jest.fn(), onDelete: jest.fn() };
}

describe("a schedule's screen", () => {
  it("says its rule, its next run, and the note beside the default mode", async () => {
    await render(<ScheduleView schedule={s} runs={[]} busy="" refusal={null} actions={actions()} />);

    expect(screen.getByText("Every Monday at 9:00 AM (UTC)")).toBeTruthy();
    expect(screen.getByText(/in 14 hours/)).toBeTruthy();
    expect(screen.getByText("The default permission mode asks before most tools.")).toBeTruthy();
    expect(screen.getByText("keep 6 hours")).toBeTruthy();
    expect(screen.getByText("It has not run yet.")).toBeTruthy();
  });

  it("says which grant made it and last changed it, as billet's record (#1656)", async () => {
    const unrecorded: Schedule = {
      ...s,
      made_by: { recorded: false, description: "not recorded: the schedule was made before billet recorded it" },
    };

    await render(<ScheduleView schedule={unrecorded} runs={[]} busy="" refusal={null} actions={actions()} />);

    expect(screen.getByText("not recorded: the schedule was made before billet recorded it (billet's record)")).toBeTruthy();
    expect(screen.getByText("through a browser session, your own hand (billet's record)")).toBeTruthy();
  });

  it("says nothing of who made it where its control plane keeps no record", async () => {
    const older = { ...s, made_by: undefined, changed_by: undefined } as unknown as Schedule;

    await render(<ScheduleView schedule={older} runs={[]} busy="" refusal={null} actions={actions()} />);

    expect(screen.queryByText(/billet's record/)).toBeNull();
    expect(screen.getByText("Every Monday at 9:00 AM (UTC)")).toBeTruthy();
  });

  it("says why a paused schedule in auto waits for its owner", async () => {
    const waiting: Schedule = {
      ...s,
      permission_mode: "auto",
      permission_note: undefined,
      paused: true,
      confirmation: "It runs nothing until you resume it yourself.",
    };
    const a = actions();
    await render(<ScheduleView schedule={waiting} runs={[]} busy="" refusal={null} actions={a} />);

    expect(screen.getByText("It runs nothing until you resume it yourself.")).toBeTruthy();
    await fireEvent.press(screen.getByRole("button", { name: "Resume" }));
    expect(a.onPause).toHaveBeenCalledWith(false);
  });

  it("says which revoked credential paused a schedule", async () => {
    const revoked: Schedule = {
      ...s,
      paused: true,
      revocation_note: "billet paused this schedule when the token t1 that made or last changed it was revoked.",
    };
    await render(<ScheduleView schedule={revoked} runs={[]} busy="" refusal={null} actions={actions()} />);

    expect(
      screen.getByText("billet paused this schedule when the token t1 that made or last changed it was revoked."),
    ).toBeTruthy();
  });

  it("says its runs are being read while they are, never that it has none", async () => {
    await render(<ScheduleView schedule={s} runs={null} busy="" refusal={null} actions={actions()} />);

    expect(screen.queryByText("It has not run yet.")).toBeNull();
    expect(screen.getByLabelText("Loading")).toBeTruthy();
  });

  it("offers to read runs again that could not be read", async () => {
    const retry = jest.fn();
    await render(
      <ScheduleView
        schedule={s}
        runs={new Refusal(503, "unavailable", "the ledger did not answer")}
        retryRuns={retry}
        busy=""
        refusal={null}
        actions={actions()}
      />,
    );

    await fireEvent.press(screen.getByRole("button", { name: "Try again" }));
    expect(retry).toHaveBeenCalledTimes(1);
  });

  it("says a deleted schedule is deleted, and offers nothing it would refuse", async () => {
    await render(
      <ScheduleView schedule={{ ...s, deleted: true }} runs={[run]} busy="" refusal={null} actions={actions()} />,
    );

    expect(screen.getByText(/^Deleted/)).toBeTruthy();
    for (const name of ["Edit", "Pause", "Run now", "Delete"]) {
      expect(screen.queryByRole("button", { name })).toBeNull();
    }
    expect(screen.getByText("nightly-20261207-0900")).toBeTruthy();
  });

  it("lists a run's pull request, saying billet opened it, and its workspace", async () => {
    await render(<ScheduleView schedule={s} runs={[run]} busy="" refusal={null} actions={actions()} />);

    expect(screen.getByRole("link", { name: "Pull request #42, opened by billet" }).props.href).toBe(
      "https://github.com/acme/web/pull/42",
    );
    expect(screen.getByText("nightly-20261207-0900")).toBeTruthy();
    expect(screen.getByRole("link", { name: "Its agent's session on claude.ai" }).props.href).toBe(
      "https://claude.ai/code",
    );
    expect(screen.getByText("Branch fix/flaky (as its guest said)")).toBeTruthy();
  });

  it("says a pull request GitHub already had open was found, not opened by billet", async () => {
    await render(
      <ScheduleView schedule={s} runs={[{ ...run, pr_by: "found" }]} busy="" refusal={null} actions={actions()} />,
    );

    expect(screen.getByRole("link", { name: "Pull request #42, found open on GitHub" })).toBeTruthy();
    expect(screen.queryByText(/opened by billet/)).toBeNull();
  });

  it("says runs it could not read as could-not-tell, never as none", async () => {
    await render(
      <ScheduleView
        schedule={s}
        runs={new Refusal(503, "unavailable", "the ledger did not answer")}
        busy=""
        refusal={null}
        actions={actions()}
      />,
    );

    expect(screen.getByText("Could not tell")).toBeTruthy();
    expect(screen.queryByText("It has not run yet.")).toBeNull();
  });

  it("pauses, runs now, and deletes only on a second press", async () => {
    const a = actions();
    await render(<ScheduleView schedule={s} runs={[]} busy="" refusal={null} actions={a} />);

    await fireEvent.press(screen.getByRole("button", { name: "Pause" }));
    expect(a.onPause).toHaveBeenCalledWith(true);
    await fireEvent.press(screen.getByRole("button", { name: "Run now" }));
    expect(a.onRunNow).toHaveBeenCalledTimes(1);

    await fireEvent.press(screen.getByRole("button", { name: "Delete" }));
    expect(a.onDelete).not.toHaveBeenCalled();
    await fireEvent.press(screen.getByRole("button", { name: "Press again to delete" }));
    expect(a.onDelete).toHaveBeenCalledTimes(1);
  });

  it("words a run's slot, state and how it ended", async () => {
    expect(runLine({ ...run, outcome: "refused", reason: "quota_runs_per_day" })).toContain(
      "ended · refused (quota runs per day)",
    );
    expect(runLine({ ...run, manual: true, state: "running", outcome: undefined })).toBe("run now · running");
  });
});
