// One workspace: what it is, where it is, its agent as its guest reports it, its previews and
// pull requests, and what its person may ask of it. Which asks are offered follows the role
// the API answered (an owner's, a collaborator's, a viewer's); whether one is allowed is still
// the API's to decide, and a refusal is shown in its words.
import { useState, type ReactNode } from "react";

import { View } from "react-native";

import { defaultMode, modesSaid, permissionModes } from "../agent/modes";
import type { Refusal } from "../api/client";
import {
  BackLink,
  Body,
  Button,
  Choice,
  ConfirmButton,
  Field,
  Heading,
  Input,
  OutLink,
  Refused,
  Row,
  Screen,
  Title,
} from "../ui/kit";
import {
  agentCrash,
  agentSummary,
  homeStorageNote,
  branchOf,
  branchSaidByGuest,
  moving,
  pullRequestsOf,
  stateWord,
  type Workspace,
} from "../workspaces/words";
import { SharingView, type ShareAsk, type UnshareAsk } from "./sharing";

export interface WorkspaceActions {
  onSuspend: () => void;
  onResume: () => void;
  onFork: (name: string, branch: string) => void;
  onRemove: (discard: boolean) => void;
  onStartAgent: (restart: boolean) => void;
  onGiveTask: (prompt: string, mode: string, interrupt: boolean) => void;
  onConfirmTask: (task: string, interrupt: boolean) => void;
  onDiscardTask: (task: string) => void;
  onShare: (ask: ShareAsk) => void;
  onUnshare: (ask: UnshareAsk) => void;
}

function when(rfc3339: string): string {
  const t = new Date(rfc3339);

  return rfc3339 === "" || Number.isNaN(t.getTime()) ? rfc3339 : t.toLocaleString();
}

// since says words the API gave with the time it says they began, where it gave one.
export function since(words: string | undefined, at: string | undefined): string | undefined {
  if (!words) {
    return words;
  }

  return at ? `${words} (since ${when(at)})` : words;
}

// Notes are what the API says holds a workspace back or went wrong for it, each in the API's own words,
// worded from its closed reason, with when it began where the API says: why its start waits (a create's
// start held, or what its resume waits for), that its node closed it for its network rules, and why its
// last suspend was not carried out (#519).
export function notes(ws: Workspace): [string, string][] {
  const all: [string, string | undefined][] = [
    ["Waiting to start", since(ws.start_waiting, ws.start_waiting_since)],
    ["Network", since(ws.egress_closed, ws.egress_closed_since)],
    ["Repository token", ws.token_refusal],
    ["Secrets", ws.secrets_refusal],
    ["Checkout", ws.clone_refusal],
    ["Last suspend", ws.suspend_refusal],
    ["Last removal", ws.removal_refusal],
    ["Needs recovery", ws.recovery],
    ["Home", ws.home_unsettled],
    ["Home directories", ws.home_persist_refusal],
  ];

  return all.filter((n): n is [string, string] => typeof n[1] === "string" && n[1] !== "");
}

export function WorkspaceView({
  ws,
  stale,
  busy,
  refusal,
  offerDiscard,
  startOutcome,
  actions,
  terminal,
}: {
  ws: Workspace;
  // stale is why it could not be read again, where its last read failed: what is shown is the read before.
  stale?: Refusal;
  busy: string;
  refusal: Refusal | null;
  offerDiscard: boolean;
  startOutcome: string;
  actions: WorkspaceActions;
  // terminal is the workspace's terminal, offered while it runs to its owner and a collaborator.
  terminal?: ReactNode;
}) {
  const [forking, setForking] = useState(false);
  const [forkName, setForkName] = useState("");
  const [forkBranch, setForkBranch] = useState("");
  const [tasking, setTasking] = useState(false);
  const [task, setTask] = useState("");
  const [taskMode, setTaskMode] = useState<string>(defaultMode);
  const [interrupt, setInterrupt] = useState(false);
  // THE TASK AN INTERRUPT WAS CHOSEN FOR, so a choice made for one task is never sent with the next.
  const [interruptFor, setInterruptFor] = useState("");

  const owner = ws.role === "owner";
  const waiting = owner ? ws.waiting_task : undefined;
  const drives = owner || ws.role === "collaborator";
  const running = ws.state === "running";
  const ended = ["destroying", "destroyed", "failed", "store_lost"].includes(ws.state);
  const previews = ws.previews ?? [];

  return (
    <Screen>
      <BackLink href="/workspaces">Workspaces</BackLink>
      <Title>{ws.name}</Title>
      <Field label="State">
        {stateWord(ws.state)}
        {ws.request ? ` (${ws.request} asked)` : ""}
        {moving(ws) ? "…" : ""}
      </Field>
      <Field label="Repository">{ws.repository}</Field>
      {branchOf(ws) ? (
        <Field label={branchSaidByGuest(ws) ? "Branch (as its guest said)" : "Branch"}>{branchOf(ws)}</Field>
      ) : null}
      {owner ? null : <Field label="Owner">{`${ws.owner} (you are a ${ws.role})`}</Field>}
      {ws.clone ? <Field label="Checkout">{ws.clone}</Field> : null}
      <Field label="Golden">{ws.golden}</Field>
      <Field label="Created">{when(ws.created_at)}</Field>
      {ws.agent ? <Field label="Agent (as its guest reports it)">{agentSummary(ws.agent)}</Field> : null}
      {homeStorageNote(ws.home_storage, when) !== "" ? (
        <Field label="Home storage (as its guest reports it)">{homeStorageNote(ws.home_storage, when)}</Field>
      ) : null}
      {startOutcome ? <Field label="Agent start">{startOutcome.replaceAll("_", " ")}</Field> : null}
      {agentCrash(ws.agent) !== "" ? (
        <Body muted>
          {agentCrash(ws.agent) === "restarted"
            ? "Its agent was started again after a crash, on its conversation."
            : "Its agent crashed and was not started again; start it again on its conversation."}
          {owner
            ? " A task you gave it since the workspace was created is not continued: give the task again, or tell " +
              "it to go on. A task it was given when it was created is continued, unless a task was given since, " +
              "or it finished."
            : ""}
        </Body>
      ) : null}
      {stale ? (
        <Body muted>{`It could not be read again just now (${stale.message}); what is shown may be out of date, and it is read again shortly.`}</Body>
      ) : null}
      {notes(ws).map(([label, words]) => (
        <Field key={label} label={label}>
          {words}
        </Field>
      ))}

      {waiting ? (
        <>
          <Heading>{waiting.state === "waiting" ? "A task waiting for you" : "A task an MCP client asked"}</Heading>
          <Body muted>
            {`Asked by an MCP client that calls itself "${waiting.asked_by}", ${when(waiting.asked_at)}, in ` +
              `${waiting.permission_mode}.` +
              (waiting.state === "waiting" ? " Nothing is asked of the agent until you confirm it here." : "")}
          </Body>
          <Field label="Its words, as the client wrote them">{waiting.prompt}</Field>
          {waiting.state === "delivering" ? (
            <Body muted>Being given to the agent now.</Body>
          ) : waiting.state !== "waiting" ? (
            <Body muted>{`The control plane says it is ${waiting.state}.`}</Body>
          ) : (
            <>
              <Body muted>
                {ws.state === "running"
                  ? "Confirmed, it is the agent's next turn; a crash while on it is not continued."
                  : "Confirmed before the workspace's first launch, its agent begins with it, and goes on with it " +
                    "after a crash."}
              </Body>
              {/* KEYED BY THE TASK, so nothing armed for one task carries over to the next a read shows. */}
              <Row key={waiting.id}>
                {ws.state === "running" ? (
                  <Button
                    title="Interrupt what it is doing"
                    pressed={interruptFor === waiting.id}
                    disabled={busy !== ""}
                    onPress={() => setInterruptFor(interruptFor === waiting.id ? "" : waiting.id)}
                  />
                ) : null}
                <Button
                  title="Confirm the task"
                  kind="primary"
                  disabled={busy !== ""}
                  onPress={() => {
                    actions.onConfirmTask(waiting.id, interruptFor === waiting.id);
                    setInterruptFor("");
                  }}
                />
                <ConfirmButton
                  title="Discard the task"
                  confirm="Press again to discard"
                  disabled={busy !== ""}
                  onPress={() => actions.onDiscardTask(waiting.id)}
                />
              </Row>
            </>
          )}
        </>
      ) : null}

      <Heading>Previews</Heading>
      {previews.length === 0 ? (
        <Body muted>This workspace serves no preview here.</Body>
      ) : running ? (
        previews.map((p) => (
          <Body key={p.port}>
            <OutLink href={p.url}>{`Port ${p.port}`}</OutLink>
          </Body>
        ))
      ) : (
        <Body muted>Its previews are served while it runs.</Body>
      )}

      <Heading>Pull requests</Heading>
      <Body>
        <OutLink href={pullRequestsOf(ws)}>
          {branchOf(ws) ? `Search GitHub for ${branchOf(ws)}'s pull requests` : "The repository's pull requests"}
        </OutLink>
      </Body>

      {/* KEYED, SO A TIMED READ OR AN ACTION'S READ NEVER REMOUNTS AN OPEN TERMINAL. */}
      {drives && running && terminal ? (
        <View key="terminal">
          <Heading>Terminal</Heading>
          {terminal}
        </View>
      ) : null}

      {owner && !ended ? (
        <SharingView
          shares={ws.shares ?? []}
          repository={ws.repository}
          busy={busy !== ""}
          onShare={actions.onShare}
          onUnshare={actions.onUnshare}
        />
      ) : null}

      {refusal ? <Refused refusal={refusal} /> : null}
      {offerDiscard && owner ? (
        <Body>
          Removing it anyway deletes what its checkout holds that is nowhere else; nothing can bring it back.
        </Body>
      ) : null}

      <Row>
        {drives && running ? (
          <>
            <Button title="Start the agent" disabled={busy !== ""} onPress={() => actions.onStartAgent(false)} />
            <Button title="Restart the agent" disabled={busy !== ""} onPress={() => actions.onStartAgent(true)} />
          </>
        ) : null}
        {owner && running ? (
          <>
            <Button title="Give the agent a task" disabled={busy !== ""} onPress={() => setTasking(!tasking)} />
            <Button title="Suspend" disabled={busy !== ""} onPress={actions.onSuspend} />
            <Button title="Fork" disabled={busy !== ""} onPress={() => setForking(!forking)} />
          </>
        ) : null}
        {owner && ws.state === "suspended" ? (
          <Button title="Resume" disabled={busy !== ""} onPress={actions.onResume} />
        ) : null}
        {owner && !ended ? (
          offerDiscard ? (
            <ConfirmButton
              key={offerDiscard ? "discard" : "remove"}
              title="Discard and remove"
              confirm="Press again to discard its work"
              disabled={busy !== ""}
              onPress={() => actions.onRemove(true)}
            />
          ) : (
            <ConfirmButton
              key={offerDiscard ? "discard" : "remove"}
              title="Remove"
              confirm="Press again to remove"
              disabled={busy !== ""}
              onPress={() => actions.onRemove(false)}
            />
          )
        ) : null}
      </Row>
      {busy ? <Body muted>{busy}</Body> : null}

      {tasking && owner && running ? (
        <>
          <Heading>A task for its agent</Heading>
          <Body muted>
            Its agent&apos;s session is ended and its conversation resumed with this task as its next turn. A task is
            refused while the agent is working on something, unless you interrupt it. If the agent crashes while on
            the task, it comes back on its conversation and is not told to go on.
          </Body>
          <Input label="Task" value={task} onChange={setTask} multiline />
          <Choice label="Permission mode" options={permissionModes} chosen={[taskMode]} onChoose={setTaskMode} />
          <Body muted>{modesSaid}</Body>
          <Row>
            <Button
              title="Interrupt what it is doing"
              pressed={interrupt}
              disabled={busy !== ""}
              onPress={() => setInterrupt(!interrupt)}
            />
          </Row>
          <Button
            title="Give it the task"
            kind="primary"
            disabled={busy !== "" || task.trim() === ""}
            onPress={() => {
              actions.onGiveTask(task, taskMode, interrupt);
              setTasking(false);
              setInterrupt(false);
            }}
          />
        </>
      ) : null}

      {forking && owner && running ? (
        <>
          <Heading>Fork</Heading>
          <Body muted>A new workspace of yours, with a copy of this one's checkout on a branch of its own.</Body>
          <Input label="Name" value={forkName} onChange={setForkName} />
          <Input label="Branch (optional)" value={forkBranch} onChange={setForkBranch} placeholder="billet/<name>" />
          <Button
            title="Fork it"
            kind="primary"
            disabled={busy !== "" || forkName.trim() === ""}
            onPress={() => actions.onFork(forkName.trim(), forkBranch.trim())}
          />
        </>
      ) : null}
    </Screen>
  );
}
