import { fireEvent, render, screen } from "@testing-library/react-native";

import { AccountView, type Session } from "../src/screens/account";

function session(over: Partial<Session> = {}): Session {
  return {
    display_name: "Octo Cat",
    expires_at: "2026-12-06T18:00:00Z",
    issuer: "github",
    kind: "github",
    linked: false,
    fleet: false,
    scope: { owners: ["acme"], repositories: ["globex/api"], unresolved: [] },
    session_id: "s-1",
    subject: "octocat",
    github_login: "octocat",
    github_id: 1,
    ...over,
  };
}

describe("the account screen", () => {
  it("names who the session is for and what it sees", async () => {
    await render(<AccountView session={session()} onSignOut={() => {}} />);

    expect(screen.getByText("Octo Cat")).toBeTruthy();
    expect(screen.getByText("octocat")).toBeTruthy();
    expect(screen.getByText("acme (every repository)")).toBeTruthy();
    expect(screen.getByText("globex/api")).toBeTruthy();
    expect(screen.queryByText(/act for a GitHub person/)).toBeNull();
  });

  it("says an issuer's person without a GitHub link cannot act on workspaces, and where to link", async () => {
    await render(
      <AccountView
        session={session({ kind: "oidc", issuer: "https://idp.example.com", subject: "u-1", github_login: undefined })}
        onSignOut={() => {}}
      />,
    );

    expect(screen.getByText("not linked")).toBeTruthy();
    expect(screen.getByText(/act for a GitHub person/)).toBeTruthy();
    expect(screen.getByRole("link", { name: "link it" }).props.href).toBe("/auth/link/github");
  });

  it("says a session that sees nothing, never an empty list", async () => {
    await render(<AccountView session={session({ scope: { owners: null, repositories: null, unresolved: null } })} onSignOut={() => {}} />);

    expect(screen.getByText("No repository this control plane serves.")).toBeTruthy();
  });

  it("signs out when asked", async () => {
    const signOut = jest.fn();
    await render(<AccountView session={session()} onSignOut={signOut} />);

    await fireEvent.press(screen.getByRole("button", { name: "Sign out" }));

    expect(signOut).toHaveBeenCalledTimes(1);
  });

  it("says why it could not sign out, where it was told", async () => {
    await render(<AccountView session={session()} onSignOut={() => {}} notice="clear this site's cookies" />);

    expect(screen.getByText("clear this site's cookies")).toBeTruthy();
  });
});
