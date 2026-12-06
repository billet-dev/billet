// A new workspace: a repository, a name, and the ref its checkout is cloned at. What may be
// created is the API's to decide, and its refusal is shown in its words.
import { useState } from "react";

import type { components } from "../api/schema";
import type { Refusal } from "../api/client";
import { Body, Button, Input, Refused, Screen, Title } from "../ui/kit";

export type CreateRequest = components["schemas"]["apiwire.CreateWorkspaceRequest"];

// createRequestOf is the API's request for a form's fields: each trimmed, and an empty
// optional field left out, so the API takes its default (the default branch, the newest
// golden) rather than an empty value.
export function createRequestOf(fields: { repository: string; name: string; ref: string; golden: string }): CreateRequest {
  const req: CreateRequest = { repository: fields.repository.trim(), name: fields.name.trim() };
  if (fields.ref.trim() !== "") {
    req.ref = fields.ref.trim();
  }
  if (fields.golden.trim() !== "") {
    req.golden = fields.golden.trim();
  }

  return req;
}

export function NewWorkspaceView({
  onCreate,
  busy,
  refusal,
}: {
  onCreate: (req: CreateRequest) => void;
  busy: boolean;
  refusal: Refusal | null;
}) {
  const [repository, setRepository] = useState("");
  const [name, setName] = useState("");
  const [ref, setRef] = useState("");
  const [golden, setGolden] = useState("");

  return (
    <Screen>
      <Title>New workspace</Title>
      <Body muted>
        A workspace is restored from its repository&apos;s newest golden, its checkout cloned at the ref you name (the
        default branch when you name none), and its coding agent started in it.
      </Body>
      <Input label="Repository" value={repository} onChange={setRepository} placeholder="owner/name" />
      <Input label="Name" value={name} onChange={setName} placeholder="fix-login" />
      <Input label="Ref (optional)" value={ref} onChange={setRef} placeholder="a branch, a tag or a commit" />
      <Input label="Golden (optional)" value={golden} onChange={setGolden} placeholder="the newest" />
      {refusal ? <Refused refusal={refusal} /> : null}
      <Button
        title={busy ? "Creating…" : "Create"}
        kind="primary"
        disabled={busy || repository.trim() === "" || name.trim() === ""}
        onPress={() => onCreate(createRequestOf({ repository, name, ref, golden }))}
      />
    </Screen>
  );
}
