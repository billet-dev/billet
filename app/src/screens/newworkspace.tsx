// A new workspace: a repository, a name, the ref its checkout is cloned at, and the task its
// agent is asked. What may be created is the API's to decide, and its refusal is shown in its
// words.
import { useState } from "react";

import type { components } from "../api/schema";
import type { Refusal } from "../api/client";
import { Body, Button, Choice, Input, Refused, Screen, Title } from "../ui/kit";

export type CreateRequest = components["schemas"]["apiwire.CreateWorkspaceRequest"];

// The modes a task may run in, the API's own words (schedule.PermissionMode.Settable), auto its
// default.
export const taskModes = ["auto", "acceptEdits", "bypassPermissions"] as const;

export interface CreateFields {
  repository: string;
  name: string;
  ref: string;
  golden: string;
  prompt: string;
  mode: string;
}

// createRequestOf is the API's request for a form's fields: each trimmed but the task, which is
// the person's own words, and an empty optional field left out, so the API takes its default
// (the default branch, the newest golden, no task) rather than an empty value; a mode goes only
// beside a task.
export function createRequestOf(fields: CreateFields): CreateRequest {
  const req: CreateRequest = { repository: fields.repository.trim(), name: fields.name.trim() };
  if (fields.ref.trim() !== "") {
    req.ref = fields.ref.trim();
  }
  if (fields.golden.trim() !== "") {
    req.golden = fields.golden.trim();
  }
  if (fields.prompt.trim() !== "") {
    req.prompt = fields.prompt;
    req.permission_mode = fields.mode;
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
  const [prompt, setPrompt] = useState("");
  const [mode, setMode] = useState<string>("auto");

  return (
    <Screen>
      <Title>New workspace</Title>
      <Body muted>
        A workspace is restored from its repository&apos;s newest golden, its checkout cloned at the ref you name (the
        default branch when you name none), and its coding agent started in it, asked your task when you give one.
      </Body>
      <Input label="Repository" value={repository} onChange={setRepository} placeholder="owner/name" />
      <Input label="Name" value={name} onChange={setName} placeholder="fix-login" />
      <Input label="Ref (optional)" value={ref} onChange={setRef} placeholder="a branch, a tag or a commit" />
      <Input label="Golden (optional)" value={golden} onChange={setGolden} placeholder="the newest" />
      <Input label="Task (optional)" value={prompt} onChange={setPrompt} multiline />
      {prompt.trim() !== "" ? (
        <>
          <Choice label="Permission mode" options={taskModes} chosen={[mode]} onChoose={setMode} />
          <Body muted>
            auto runs what Claude Code judges safe and asks nobody; acceptEdits edits without asking;
            bypassPermissions asks nothing at all. An agent that crashes is started again to go on with the task.
          </Body>
        </>
      ) : null}
      {refusal ? <Refused refusal={refusal} /> : null}
      <Button
        title={busy ? "Creating…" : "Create"}
        kind="primary"
        disabled={busy || repository.trim() === "" || name.trim() === ""}
        onPress={() => onCreate(createRequestOf({ repository, name, ref, golden, prompt, mode }))}
      />
    </Screen>
  );
}
