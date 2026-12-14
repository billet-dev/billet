// What a collaborator share means for its owner (ADR-051), which the owner acknowledges with each one:
// internal/workspace's ShareNotice, word for word, held to it by a test there
// (TestTheAppSaysTheShareNoticeWordForWord), so the app never words it differently from the API.
export const shareNotice =
  "A collaborator drives your agent on your sign-in, can read and write your home, and can " +
  "read every secret this workspace receives; what they run or leave there keeps running after you revoke " +
  "them. Their terminal runs as this workspace's user, beside your home, your secrets and your repository " +
  "token. After revoking a collaborator, remove the workspace, or suspend and resume it, and review your " +
  "home's agent settings and shell startup files. Share as viewer to let someone see the workspace and its " +
  "previews and nothing more.";
