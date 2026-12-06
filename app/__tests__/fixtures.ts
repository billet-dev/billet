// Answers as the API gives them, typed by the API's own document (src/api/schema.ts), so a
// fixture the document does not describe fails the type check.
import type { Workspace } from "../src/workspaces/words";

export function aWorkspace(over: Partial<Workspace> = {}): Workspace {
  return {
    id: "0123456789abcdef0123456789abcdef",
    name: "fix-login",
    repository: "acme/web",
    organisation: "acme",
    owner: "octocat",
    golden: "g-1",
    state: "running",
    storage: "",
    request: "",
    requested_at: "",
    requested_by: "",
    branch: "",
    checkout_branch: "",
    ref: "",
    clone: "cloned",
    clone_refusal: "",
    conversation: "11111111-2222-4333-8444-555555555555",
    conversation_in_home: true,
    conversation_resumed: false,
    forked_from: "",
    recovery: "",
    removal_guarded: false,
    removal_refusal: "",
    secrets_refusal: "",
    token_refusal: "",
    home_unsettled: "",
    home_persist_refusal: "",
    idle_warned_at: "",
    created_at: "2026-12-06T10:00:00Z",
    updated_at: "2026-12-06T10:00:00Z",
    destroyed_at: "",
    role: "owner",
    previews: [{ port: 3000, url: "https://p3000-0123456789abcdef0123456789abcdef.previews.example.net" }],
    ...over,
  };
}
