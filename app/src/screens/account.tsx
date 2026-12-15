// Who the session is for, what it sees and when it ends, and its sign-out: what the edge's
// origin showed a signed-in browser before the app (#1580), now the app's account screen.
import type { ReactNode } from "react";

import type { components } from "../api/schema";
import { Body, Button, Field, Heading, PageLink, Screen, Title } from "../ui/kit";

export type Session = components["schemas"]["api.SessionResponse"];

function when(rfc3339: string): string {
  const t = new Date(rfc3339);

  return Number.isNaN(t.getTime()) ? rfc3339 : t.toLocaleString();
}

export function AccountView({
  session,
  onSignOut,
  notice = "",
  notifications,
}: {
  session: Session;
  onSignOut: () => void;
  notice?: string;
  notifications?: ReactNode;
}) {
  const owners = session.scope.owners ?? [];
  const repositories = session.scope.repositories ?? [];
  const github = session.github_login;

  return (
    <Screen>
      <Title>{session.display_name || session.subject}</Title>
      {session.kind === "github" ? (
        <Field label="GitHub">{session.subject}</Field>
      ) : (
        <>
          <Field label="Signed in by">{session.issuer}</Field>
          <Field label="As">{session.subject}</Field>
          <Field label="GitHub">{github ? `${github} (linked)` : "not linked"}</Field>
        </>
      )}
      <Field label="Session ends">{when(session.expires_at)}</Field>
      {github ? null : (
        <Body muted>
          Workspaces and schedules act for a GitHub person. Sign in with GitHub, or link your GitHub account (
          <PageLink href="/auth/link/github">link it</PageLink>) where this control plane offers it.
        </Body>
      )}
      <Heading>What you see</Heading>
      {owners.length === 0 && repositories.length === 0 ? (
        <Body muted>No repository this control plane serves.</Body>
      ) : null}
      {owners.map((o) => (
        <Field key={`o:${o}`} label="Organisation">
          {o} (every repository)
        </Field>
      ))}
      {repositories.map((r) => (
        <Field key={`r:${r}`} label="Repository">
          {r}
        </Field>
      ))}
      {notifications}
      <Heading>The API</Heading>
      <Body>
        <PageLink href="/api/v1/openapi.json">Its OpenAPI document</PageLink>
      </Body>
      <Button title="Sign out" onPress={onSignOut} />
      {notice ? <Body>{notice}</Body> : null}
    </Screen>
  );
}
