// The permission modes a coding agent's task may run in, the API's own words
// (schedule.PermissionMode.Settable), the first its default. A schedule and a workspace's task
// take the same ones; `default`, which asks before most tools and so waits for an approval
// nobody gives, is never offered.
export const permissionModes = ["auto", "acceptEdits", "bypassPermissions"] as const;

export const defaultMode = permissionModes[0];

// modesSaid is what each mode does, said beside the choice.
export const modesSaid =
  "auto runs what Claude Code judges safe and asks nobody; acceptEdits edits without asking and asks for the rest; " +
  "bypassPermissions asks nothing at all.";
