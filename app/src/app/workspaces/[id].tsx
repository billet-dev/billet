import { useLocalSearchParams, useRouter } from "expo-router";
import { useEffect, useState } from "react";

import { api, ask } from "../../api/browser";
import { Refusal } from "../../api/client";
import { WorkspaceView } from "../../screens/workspace";
import { Loading, Refused, Screen } from "../../ui/kit";
import { useLoad } from "../../ui/load";
import { usePoll } from "../../ui/poll";
import { moving, startSettled } from "../../workspaces/words";

// How long an agent start is followed, as `billet ws agent start` follows one: past it, its
// guest has not said, and the workspace's agent shows whatever it says later.
const followFor = 210_000;

function asRefusal(err: unknown): Refusal {
  return err instanceof Refusal ? err : new Refusal(0, "failed", "The request could not be made.");
}

export default function WorkspaceScreen() {
  const { id } = useLocalSearchParams<{ id: string }>();
  const router = useRouter();
  const [ws, reload] = useLoad(
    () => ask(api.GET("/api/v1/workspaces/{id}", { params: { path: { id: id ?? "" } } })),
    [id],
  );
  const [busy, setBusy] = useState("");
  const [refusal, setRefusal] = useState<Refusal | null>(null);
  const [offerDiscard, setOfferDiscard] = useState(false);
  const [start, setStart] = useState<{ request: string; until: number } | null>(null);
  const [outcome, setOutcome] = useState("");

  usePoll(ws.state === "ok" && (moving(ws.value) || start !== null), reload, start ? 3000 : 5000);

  // AN AGENT START IS FOLLOWED UNTIL ITS GUEST SAYS WHAT BECAME OF IT, or for followFor.
  useEffect(() => {
    if (start === null || ws.state !== "ok") {
      return;
    }
    const settled = startSettled(ws.value.agent, start.request);
    if (settled !== "") {
      setOutcome(settled);
      setStart(null);
    } else if (Date.now() > start.until) {
      setOutcome("not said yet by its guest");
      setStart(null);
    }
  }, [ws, start]);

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

  // ask runs one request of the workspace's, showing what it is doing meanwhile and its
  // refusal after.
  function ask_<T>(label: string, call: Promise<T>, after: (v: T) => void, refused?: (r: Refusal) => void) {
    setBusy(label);
    setRefusal(null);
    call.then(
      (v) => {
        setBusy("");
        after(v);
      },
      (err: unknown) => {
        const r = asRefusal(err);
        setBusy("");
        setRefusal(r);
        refused?.(r);
      },
    );
  }

  return (
    <WorkspaceView
      ws={ws.value}
      busy={busy}
      refusal={refusal}
      offerDiscard={offerDiscard}
      startOutcome={start ? "starting" : outcome}
      actions={{
        onSuspend: () => ask_("Suspending…", ask(api.POST("/api/v1/workspaces/{id}/suspend", path)), reload),
        onResume: () => ask_("Resuming…", ask(api.POST("/api/v1/workspaces/{id}/resume", path)), reload),
        onFork: (name, branch) =>
          ask_(
            "Forking…",
            ask(api.POST("/api/v1/workspaces/{id}/fork", { ...path, body: branch ? { name, branch } : { name } })),
            (fork) => router.push({ pathname: "/workspaces/[id]", params: { id: fork.id } }),
          ),
        onRemove: (discard) =>
          ask_(
            "Removing…",
            ask(
              api.DELETE("/api/v1/workspaces/{id}", {
                params: { path: { id: ws.value.id }, query: discard ? { discard: "true" } : {} },
              }),
            ),
            () => {
              setOfferDiscard(false);
              reload();
            },
            // ITS CHECKOUT HOLDS WORK THAT IS NOWHERE ELSE, OR COULD NOT BE READ: discarding is
            // the way past either, and only ever asked for by the person, after the refusal.
            (r) => setOfferDiscard(!discard && (r.status === 409 || r.status === 503)),
          ),
        onStartAgent: (restart) =>
          ask_(
            restart ? "Restarting the agent…" : "Starting the agent…",
            ask(api.POST("/api/v1/workspaces/{id}/agent/start", { ...path, body: restart ? { restart } : {} })),
            (started) => {
              setOutcome("");
              setStart({ request: started.request, until: Date.now() + followFor });
              reload();
            },
          ),
      }}
    />
  );
}
