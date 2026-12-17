// A new workspace: a repository, a name, the ref its checkout is cloned at, the task its agent is
// asked, the size of its repository's golden it starts from where the repository declares sizes, and
// the host it runs on, chosen among those the API says a create of that size may name. What may be
// created is the API's to decide, and its refusal is shown in its words.
import { useRef, useState } from "react";

import { defaultMode, modesSaid, permissionModes } from "../agent/modes";
import type { components } from "../api/schema";
import { Refusal } from "../api/client";
import { bytesWords } from "../jobs/words";
import { Body, Button, Choice, Input, Refused, Screen, Title } from "../ui/kit";

export type CreateRequest = components["schemas"]["apiwire.CreateWorkspaceRequest"];
export type HostChoices = components["schemas"]["apiwire.HostChoicesResponse"];
export type HostChoice = components["schemas"]["apiwire.HostChoice"];
export type SizeChoice = components["schemas"]["apiwire.GoldenSizeChoice"];

export interface CreateFields {
  repository: string;
  name: string;
  ref: string;
  golden: string;
  prompt: string;
  mode: string;
  host: string;
  size: string;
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
    // THE API'S WORD for what a person chose, which it judges.
    req.permission_mode = fields.mode as NonNullable<CreateRequest["permission_mode"]>;
  }
  if (fields.host !== "") {
    req.host = fields.host;
  }
  if (fields.size !== "" && req.golden === undefined) {
    req.size = fields.size;
  }

  return req;
}

// repositoryShaped says a repository is owner/name, which the host choices are asked for.
export function repositoryShaped(repository: string): boolean {
  return /^[^/\s]+\/[^/\s]+$/.test(repository.trim());
}

// hostWords is what a host the form cannot choose says: its name and why, in the API's states.
export function hostWords(h: HostChoice): string {
  switch (h.state) {
    case "full":
      return `${h.name}: no room now`;
    case "no_golden":
      return `${h.name}: cannot restore this repository's golden`;
    default:
      return h.name;
  }
}

// sizeWords is one size a repository declares, by its name and shape.
export function sizeWords(z: SizeChoice): string {
  return `${z.name}: ${z.vcpu} vCPU and ${bytesWords(z.memory_bytes)}`;
}

// freeWords is a host's free figures, shown only where the API answered them (to the people who see
// the deployment's fleet): nothing when absent, never zero.
export function freeWords(h: HostChoice): string {
  if (h.free_vcpu === undefined || h.free_vcpu === null || h.free_memory_bytes === undefined || h.free_memory_bytes === null) {
    return "";
  }

  return `${h.name}: ${h.free_vcpu} vCPU and ${bytesWords(h.free_memory_bytes)} free`;
}

type Hosts =
  | { state: "idle" }
  | { state: "loading" }
  | { state: "ok"; choices: HostChoices }
  | { state: "refused"; refusal: Refusal };

export function NewWorkspaceView({
  onCreate,
  busy,
  refusal,
  hostsFor,
}: {
  onCreate: (req: CreateRequest) => void;
  busy: boolean;
  refusal: Refusal | null;
  // hostsFor asks the API which hosts a create of repository naming golden or asking for size, with a
  // task or not, may name.
  hostsFor: (repository: string, golden: string, size: string, task: boolean) => Promise<HostChoices>;
}) {
  const [repository, setRepository] = useState("");
  const [name, setName] = useState("");
  const [ref, setRef] = useState("");
  const [golden, setGolden] = useState("");
  const [prompt, setPrompt] = useState("");
  const [mode, setMode] = useState<string>(defaultMode);
  const [hosts, setHosts] = useState<Hosts>({ state: "idle" });
  const [host, setHost] = useState("");
  // asked is the size the person asked the hosts of, empty for the one a create would take: what
  // finding the hosts again asks, unless the answer was that no golden of it is published (409, a
  // size no longer declared, say), when the hosts are asked again of the size a create would take,
  // and the sizes there are now with them; an answer that could not be had asks the same again.
  const [asked, setAsked] = useState("");

  // WHAT THE CHOICES WERE ASKED FOR: a change to any of it is another question, which forgets the
  // choices and the host chosen from them in the same change, even if it is later changed back; and
  // only the answer to the newest asking is taken, whichever comes back first.
  const generation = useRef(0);
  const forget = () => {
    generation.current++;
    setHosts({ state: "idle" });
    setHost("");
    setAsked("");
  };
  const onRepository = (v: string) => {
    if (v.trim() !== repository.trim()) {
      forget();
    }
    setRepository(v);
  };
  const onGolden = (v: string) => {
    if (v.trim() !== golden.trim()) {
      forget();
    }
    setGolden(v);
  };
  const onPrompt = (v: string) => {
    if ((v.trim() !== "") !== (prompt.trim() !== "")) {
      forget();
    }
    setPrompt(v);
  };

  // A SIZE IS ASKED FOR BY ASKING ITS HOSTS: the hosts shown are always those of the size the create
  // asks for, which is the size the API judged them for. A golden named is its own size, so a size is
  // never asked beside it.
  const findHosts = (size: string) => {
    const mine = ++generation.current;
    const sized = golden.trim() === "" ? size : "";
    setHost("");
    setAsked(sized);
    setHosts({ state: "loading" });
    hostsFor(repository.trim(), golden.trim(), sized, prompt.trim() !== "").then(
      (choices) => {
        if (generation.current === mine) {
          setHosts({ state: "ok", choices });
        }
      },
      (err: unknown) => {
        if (generation.current === mine) {
          setHosts({
            state: "refused",
            refusal: err instanceof Refusal ? err : new Refusal(0, "failed", "The hosts could not be asked for."),
          });
        }
      },
    );
  };

  const current = hosts.state !== "idle";
  const choices = hosts.state === "ok" ? (hosts.choices.hosts ?? []) : [];
  const withRoom = choices.filter((h) => h.state === "room").map((h) => h.name);
  const without = choices.filter((h) => h.state !== "room");
  const figures = choices.map(freeWords).filter((w) => w !== "");
  const chosen = withRoom.includes(host) ? host : "";
  const sizes = hosts.state === "ok" && golden.trim() === "" ? (hosts.choices.sizes ?? []) : [];
  const size = hosts.state === "ok" ? (hosts.choices.size ?? "") : "";

  return (
    <Screen>
      <Title>New workspace</Title>
      <Body muted>
        A workspace is restored from its repository&apos;s newest golden, its checkout cloned at the ref you name (the
        default branch when you name none), and its coding agent started in it, asked your task when you give one. It
        runs on the host you choose.
      </Body>
      <Input label="Repository" value={repository} onChange={onRepository} placeholder="owner/name" />
      <Input label="Name" value={name} onChange={setName} placeholder="fix-login" />
      <Input label="Ref (optional)" value={ref} onChange={setRef} placeholder="a branch, a tag or a commit" />
      <Input label="Golden (optional)" value={golden} onChange={onGolden} placeholder="the newest" />
      <Input label="Task (optional)" value={prompt} onChange={onPrompt} multiline />
      {prompt.trim() !== "" ? (
        <>
          <Choice label="Permission mode" options={permissionModes} chosen={[mode]} onChoose={setMode} />
          <Body muted>
            {modesSaid} An agent that crashes is started again to go on with the task.
          </Body>
        </>
      ) : null}
      <Button
        title={current && hosts.state === "loading" ? "Finding hosts…" : current ? "Find hosts again" : "Find hosts"}
        disabled={!repositoryShaped(repository) || (current && hosts.state === "loading")}
        onPress={() => findHosts(hosts.state === "refused" && hosts.refusal.status === 409 ? "" : asked)}
      />
      {current && hosts.state === "refused" ? <Refused refusal={hosts.refusal} /> : null}
      {sizes.length > 0 ? (
        <>
          <Choice
            label="Size"
            options={sizes.map((z) => z.name)}
            chosen={size === "" ? [] : [size]}
            onChoose={(z) => findHosts(z)}
          />
          {sizes.map((z) => (
            <Body muted key={z.name}>
              {sizeWords(z)}
            </Body>
          ))}
        </>
      ) : null}
      {current && hosts.state === "ok" && withRoom.length > 0 ? (
        <Choice label="Host" options={withRoom} chosen={chosen === "" ? [] : [chosen]} onChoose={setHost} />
      ) : null}
      {current && hosts.state === "ok" && withRoom.length === 0 ? (
        <Body muted>No host has room for this workspace now; find hosts again later.</Body>
      ) : null}
      {without.map((h) => (
        <Body muted key={h.name}>
          {hostWords(h)}
        </Body>
      ))}
      {figures.map((w) => (
        <Body muted key={w}>
          {w}
        </Body>
      ))}
      {refusal ? <Refused refusal={refusal} /> : null}
      <Button
        title={busy ? "Creating…" : "Create"}
        kind="primary"
        disabled={busy || repository.trim() === "" || name.trim() === "" || chosen === ""}
        onPress={() => onCreate(createRequestOf({ repository, name, ref, golden, prompt, mode, host: chosen, size }))}
      />
    </Screen>
  );
}
