// A workspace's sharing, its owner's alone (ADR-051, #1322): who it is shared with and as what, a share
// made or changed with a person by their GitHub login or with everyone who may write its repository, and
// a share revoked. Whether one is allowed is the API's to decide; what a collaborator reaches is said
// before the owner asks for one, and asked for only once the owner says they understand it.
import { useState } from "react";

import type { components } from "../api/schema";
import { Body, Button, Choice, ConfirmButton, Heading, Input, Row } from "../ui/kit";
import { shareNotice } from "../workspaces/sharenotice";

type Share = components["schemas"]["apiwire.WorkspaceShare"];

// A role a share gives, as the API's document names its values (#1334).
export type ShareRole = components["schemas"]["apiwire.ShareRequest"]["role"];

// The roles a share gives, in the API's words, each one the document names.
export const shareRoles = ["viewer", "collaborator"] as const satisfies readonly ShareRole[];

// What a share asks: a person by login, or everyone who may write the repository, never both and never
// neither, as a role.
export type ShareAsk = { role: ShareRole; acknowledge: boolean } & (
  | { login: string; writers?: false }
  | { writers: true; login?: never }
);

// What a revocation names: a person by GitHub's id (which a login renamed and taken cannot confuse), or
// the writers' share.
export type UnshareAsk = { githubID: number } | { writers: true };

// idOf is a person's share's GitHub id where it can be asked exactly: positive and within what a
// JavaScript number holds without rounding, never one rounded to another account's.
function idOf(s: Share): number | undefined {
  const id = s.github_id;

  return typeof id === "number" && Number.isSafeInteger(id) && id > 0 ? id : undefined;
}

// whoOf names a share as its revocation will: the writers, or a person by the login it was made for and
// the GitHub id that decides, since a login can be renamed and taken by someone else.
function whoOf(s: Share, repository: string): string {
  if (s.grantee === "writers") {
    return `Everyone who may write ${repository}`;
  }

  // AN ID IT CANNOT HOLD EXACTLY IS NEVER SHOWN, rounded to another account's.
  const id = idOf(s);

  return `${s.login ?? "a person"} (GitHub id ${id ?? "not shown here"})`;
}

export function SharingView({
  shares,
  repository,
  busy,
  onShare,
  onUnshare,
}: {
  shares: Share[];
  repository: string;
  busy: boolean;
  onShare: (ask: ShareAsk) => void;
  onUnshare: (ask: UnshareAsk) => void;
}) {
  const [login, setLogin] = useState("");
  const [writers, setWriters] = useState(false);
  const [role, setRole] = useState<ShareRole>("viewer");
  const [understood, setUnderstood] = useState(false);
  const collaborator = role === "collaborator";

  return (
    <>
      <Heading>Sharing</Heading>
      {shares.length === 0 ? (
        <Body muted>Shared with nobody.</Body>
      ) : (
        shares.map((s) => {
          const id = idOf(s);
          const writersShare = s.grantee === "writers";

          return (
            <Row key={writersShare ? "writers" : `p${s.github_id}`}>
              <Body>{`${whoOf(s, repository)}, as ${s.role}`}</Body>
              {writersShare || id !== undefined ? (
                <ConfirmButton
                  title="Stop sharing"
                  confirm={`Press again to stop sharing with ${whoOf(s, repository)}`}
                  disabled={busy}
                  onPress={() => onUnshare(writersShare ? { writers: true } : { githubID: id! })}
                />
              ) : (
                <Body muted>
                  Its GitHub id cannot be shown exactly here: read it with `billet ws show`, and stop sharing it with
                  `billet ws unshare --github-id`.
                </Body>
              )}
            </Row>
          );
        })
      )}

      <Choice
        label="Share with"
        options={["a person", "everyone who may write it"]}
        chosen={[writers ? "everyone who may write it" : "a person"]}
        onChoose={(o) => {
          setWriters(o !== "a person");
          // AN ACKNOWLEDGEMENT IS FOR THE SHARE IT WAS GIVEN FOR: a new recipient asks it again.
          setUnderstood(false);
        }}
      />
      {writers ? null : (
        <Input
          label="GitHub login"
          value={login}
          onChange={(v) => {
            setLogin(v);
            setUnderstood(false);
          }}
        />
      )}
      <Choice
        label="As"
        options={shareRoles}
        chosen={[role]}
        onChoose={(r) => {
          const chosen = shareRoles.find((known) => known === r);
          if (chosen) {
            setRole(chosen);
            setUnderstood(false);
          }
        }}
      />
      {collaborator ? (
        <>
          <Body>{shareNotice}</Body>
          <Button
            title="I understand"
            pressed={understood}
            disabled={busy || (!writers && login.trim() === "")}
            onPress={() => setUnderstood(!understood)}
          />
        </>
      ) : (
        <Body muted>A viewer sees the workspace and its previews, and nothing more.</Body>
      )}
      <Button
        title="Share"
        kind="primary"
        disabled={busy || (!writers && login.trim() === "") || (collaborator && !understood)}
        onPress={() => {
          onShare(
            writers
              ? { writers: true, role, acknowledge: collaborator && understood }
              : { login: login.trim(), role, acknowledge: collaborator && understood },
          );
          setUnderstood(false);
        }}
      />
    </>
  );
}
