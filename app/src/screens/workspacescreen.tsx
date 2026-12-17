// One workspace's screen with its asks: what the route mounts, its API client and its
// navigation handed to it, so a test drives it against a fake fetch. Mounted keyed by the
// workspace's id, so nothing of one workspace's asks carries over to another's.
import { useCallback, useEffect, useRef, useState } from "react";

import type { Api } from "../api/client";
import type { components } from "../api/schema";
import { Refusal } from "../api/client";
import { Button, Loading, Refused, Screen } from "../ui/kit";
import { useLoad } from "../ui/load";
import { usePoll } from "../ui/poll";
import { moving, startSettled } from "../workspaces/words";
import { WorkspaceView } from "./workspace";
import { WorkspaceTerminalView } from "./workspaceterminal";

// TaskMode is the API's word for the mode a person chose for a task, which it judges.
type TaskMode = NonNullable<components["schemas"]["apiwire.GiveTaskRequest"]["permission_mode"]>;

// How long an agent start is followed, as `billet ws agent start` follows one: past it, its
// guest has not said, and the workspace's agent shows whatever it says later.
export const followFor = 210_000;

// The two refusals of a removal a discard is the way past (internal/api's CodeUnsavedWork and
// CodeCheckoutUnread): its checkout holds work that is nowhere else, or what it holds could not
// be read. No other refusal offers it.
const discardable = new Set(["unsaved_work", "checkout_unread"]);

type Ask = <T>(call: Promise<{ data?: T; error?: unknown; response: Response }>) => Promise<T>;

function asRefusal(err: unknown): Refusal {
  return err instanceof Refusal ? err : new Refusal(0, "failed", "The request could not be made.");
}

// lostStatus is a read's answer that its reader may no longer see the workspace: shown no longer.
const lostStatus = [401, 403, 404];

// runningEvery is how often a running workspace's page is read again with nothing asked.
export const runningEvery = 30_000;

type Props = {
  id: string;
  api: Api;
  ask: Ask;
  open: (workspace: string) => void;
  // active says the page is the one shown: one another screen covers asks nothing on its own.
  active?: boolean;
};

// WorkspaceScreen is the page, mounted afresh each time the person asks again after a read said they may
// no longer see the workspace: nothing of the page that was denied, its workspace, its reads or its
// actions' answers, reaches the one that asks again.
export function WorkspaceScreen(props: Props) {
  const [attempt, setAttempt] = useState(0);

  return <WorkspacePage key={attempt} {...props} again={() => setAttempt((n) => n + 1)} />;
}

function WorkspacePage({ id, api, ask, open, active = true, again }: Props & { again: () => void }) {
  const mounted = useRef(true);
  // gone is a read that said its reader may no longer see the workspace (401, 403, 404): what was shown
  // is shown no longer, and nothing is read again until the person asks. EVERY READ'S DENIAL COUNTS, said
  // as it is answered, whichever read's answer the page goes on to show.
  const [gone, setGone] = useState<Refusal | null>(null);
  const goneNow = useRef(false);
  const [ws, reload, refresh] = useLoad(
    () =>
      ask(api.GET("/api/v1/workspaces/{id}", { params: { path: { id } } })).catch((err: unknown) => {
        const r = asRefusal(err);
        if (lostStatus.includes(r.status) && mounted.current) {
          goneNow.current = true;
          setGone(r);
        }
        throw err;
      }),
    [id],
  );
  const [busy, setBusy] = useState("");
  const [refusal, setRefusal] = useState<Refusal | null>(null);
  const [offerDiscard, setOfferDiscard] = useState(false);
  const [start, setStart] = useState<{ request: string; before: string } | null>(null);
  const [outcome, setOutcome] = useState("");

  useEffect(() => {
    mounted.current = true;

    return () => {
      mounted.current = false;
    };
  }, []);

  // AN ACTION'S OWN READ, after it is answered, counted so no timed read starts over it and takes its
  // place: the later of two reads is the one shown.
  const following = useRef(0);
  const readAfter = useCallback(() => {
    if (goneNow.current) {
      return Promise.resolve();
    }
    following.current++;

    // IN THE BACKGROUND, as a timed read is: a refusal keeps what is shown, said stale, so a read that
    // failed after an action never takes the page, and an open terminal on it, away. A read that says
    // the workspace may no longer be seen still does (gone, above).
    return refresh().finally(() => {
      following.current--;
    });
  }, [refresh]);
  // AN ACTION IN FLIGHT, set as it is sent and cleared as it is answered, never a render later.
  const busyNow = useRef("");
  // A TIMED READ IS IN THE BACKGROUND: its refusal keeps what is shown, said stale, never takes the page
  // from a person half way through a draft; and none starts while an action or its read is in flight.
  const timed = useCallback(
    () => (goneNow.current || following.current > 0 || busyNow.current !== "" ? Promise.resolve() : refresh()),
    [refresh],
  );

  // READ AGAIN WHILE IT MOVES, and while it runs at a slower pace, since its node may close or restore
  // its network, or its agent change, with nothing asked; never while another screen covers it.
  const running = ws.state === "ok" && ws.value.state === "running";
  usePoll(
    // A STALE PAGE IS READ AGAIN TOO, as its banner says, whatever state it last showed.
    active &&
      gone === null &&
      ws.state === "ok" &&
      (moving(ws.value) || start !== null || running || ws.stale !== undefined),
    timed,
    start ? 3000 : ws.state === "ok" && moving(ws.value) ? 5000 : runningEvery,
  );

  // A DISCARD IS OFFERED FOR THE WORKSPACE AS IT WAS REFUSED: one that moved on since asks again.
  const state = ws.state === "ok" ? `${ws.value.state}/${ws.value.request}` : "";
  useEffect(() => setOfferDiscard(false), [state]);

  // AN AGENT START IS FOLLOWED UNTIL ITS GUEST SAYS WHAT BECAME OF IT, on every answer read...
  useEffect(() => {
    if (start === null || ws.state !== "ok") {
      return;
    }
    const settled = startSettled(ws.value.agent, start.request, start.before);
    if (settled !== "") {
      setOutcome(settled);
      setStart(null);
    }
  }, [ws, start]);

  // ...and for followFor at most, by a clock of its own, whether or not an answer came.
  useEffect(() => {
    if (start === null) {
      return;
    }
    const timer = setTimeout(() => {
      setOutcome("not said by its guest within three and a half minutes");
      setStart(null);
    }, followFor);

    return () => clearTimeout(timer);
  }, [start]);

  // A WORKSPACE ITS READER MAY NO LONGER SEE is shown no longer until the person asks again, which mounts
  // the page afresh.
  if (gone) {
    return (
      <Screen>
        <Refused refusal={gone} />
        <Button title="Read it again" onPress={again} />
      </Screen>
    );
  }
  if (ws.state === "loading") {
    return <Loading />;
  }
  if (ws.state === "refused") {
    return (
      <Screen>
        <Refused refusal={ws.refusal} retry={reload} />
      </Screen>
    );
  }

  const path = { params: { path: { id: ws.value.id } } };

  // run asks one thing of the workspace, showing what it is doing meanwhile and its refusal
  // after; an answer that comes once the screen is gone does nothing.
  function run<T>(label: string, call: () => Promise<T>, after: (v: T) => void, refused?: (r: Refusal) => void) {
    busyNow.current = label;
    setBusy(label);
    setRefusal(null);
    setOfferDiscard(false);
    call().then(
      (v) => {
        busyNow.current = "";
        if (!mounted.current) {
          return;
        }
        setBusy("");
        after(v);
      },
      (err: unknown) => {
        busyNow.current = "";
        if (!mounted.current) {
          return;
        }
        const r = asRefusal(err);
        setBusy("");
        setRefusal(r);
        refused?.(r);
      },
    );
  }

  const before = ws.value.agent?.start_request ?? "";

  return (
    <WorkspaceView
      ws={ws.value}
      stale={ws.stale}
      busy={busy}
      refusal={refusal}
      offerDiscard={offerDiscard}
      startOutcome={start ? "starting" : outcome}
      terminal={<WorkspaceTerminalView id={ws.value.id} api={api} ask={ask} />}
      actions={{
        onSuspend: () => run("Suspending…", () => ask(api.POST("/api/v1/workspaces/{id}/suspend", path)), readAfter),
        onResume: () => run("Resuming…", () => ask(api.POST("/api/v1/workspaces/{id}/resume", path)), readAfter),
        onFork: (name, branch) =>
          run(
            "Forking…",
            () => ask(api.POST("/api/v1/workspaces/{id}/fork", { ...path, body: branch ? { name, branch } : { name } })),
            // NOT ONCE A READ SAID THE PERSON MAY NO LONGER SEE THIS WORKSPACE: the denial stays shown.
            (fork) => {
              if (!goneNow.current) {
                open(fork.id);
              }
            },
          ),
        onRemove: (discard) =>
          run(
            "Removing…",
            () =>
              ask(
                api.DELETE("/api/v1/workspaces/{id}", {
                  params: { path: { id: ws.value.id }, query: discard ? { discard: "true" } : {} },
                }),
              ),
            () => void readAfter(),
            // ITS CHECKOUT HOLDS WORK THAT IS NOWHERE ELSE, OR COULD NOT BE READ: discarding is
            // the way past either, offered only on those refusals and asked for by the person.
            (r) => setOfferDiscard(!discard && discardable.has(r.code)),
          ),
        onStartAgent: (restart) =>
          run(
            restart ? "Restarting the agent…" : "Starting the agent…",
            () => ask(api.POST("/api/v1/workspaces/{id}/agent/start", { ...path, body: restart ? { restart } : {} })),
            (started) => {
              setOutcome("");
              setStart({ request: started.request, before });
              void readAfter();
            },
          ),
        // AN MCP CLIENT'S TASK, ITS RECORDED WORDS ALONE, confirmed by its owner (#1623): riding the
        // first launch, which the workspace's state then shows, or followed as a task's start is.
        onConfirmTask: (task, interrupt) =>
          run(
            "Confirming the task…",
            () =>
              ask(
                api.POST("/api/v1/workspaces/{id}/tasks/{task}/confirm", {
                  params: { path: { id: ws.value.id, task } },
                  body: interrupt ? { interrupt } : {},
                }),
              ),
            (confirmed) => {
              if (confirmed.workspace !== ws.value.id || confirmed.task !== task) {
                setOutcome("answered for another task; whether it was confirmed is not known");
                void readAfter();
                return;
              }
              if (confirmed.rode) {
                setOutcome("rides its first launch");
              } else {
                setOutcome("");
                setStart({ request: confirmed.request, before });
              }
              void readAfter();
            },
            () => void readAfter(),
          ),
        // A SHARE MADE OR CHANGED, OR REVOKED (ADR-051), its owner's; the page read again after.
        onShare: (share) =>
          run(
            "Sharing…",
            () =>
              ask(
                api.PUT("/api/v1/workspaces/{id}/shares", {
                  ...path,
                  body: {
                    role: share.role,
                    ...(share.writers ? { writers: true } : { login: share.login }),
                    ...(share.acknowledge ? { acknowledge_owner_access: true } : {}),
                  },
                }),
              ),
            () => void readAfter(),
          ),
        onUnshare: (share) =>
          run(
            "Stopping the share…",
            () =>
              ask(
                api.DELETE("/api/v1/workspaces/{id}/shares", {
                  params: {
                    path: { id: ws.value.id },
                    query: "writers" in share ? { writers: "true" } : { github_id: String(share.githubID) },
                  },
                }),
              ),
            () => void readAfter(),
          ),
        onDiscardTask: (task) =>
          run(
            "Discarding the task…",
            () =>
              ask(api.POST("/api/v1/workspaces/{id}/tasks/{task}/discard", { params: { path: { id: ws.value.id, task } } })),
            () => void readAfter(),
            () => void readAfter(),
          ),
        // A TASK IS ITS AGENT'S START ON IT, followed as a start is (#1623).
        onGiveTask: (prompt, mode, interrupt) =>
          run(
            "Giving the agent its task…",
            () =>
              ask(
                api.POST("/api/v1/workspaces/{id}/agent/task", {
                  ...path,
                  body: interrupt
                    ? { prompt, permission_mode: mode as TaskMode, interrupt }
                    : { prompt, permission_mode: mode as TaskMode },
                }),
              ),
            (given) => {
              setOutcome("");
              setStart({ request: given.request, before });
              void readAfter();
            },
          ),
      }}
    />
  );
}
