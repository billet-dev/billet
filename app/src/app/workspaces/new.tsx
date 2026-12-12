import { useRouter } from "expo-router";
import { useState } from "react";

import { api, ask } from "../../api/browser";
import { Refusal } from "../../api/client";
import { NewWorkspaceView, type CreateRequest } from "../../screens/newworkspace";

export default function NewWorkspace() {
  const router = useRouter();
  const [busy, setBusy] = useState(false);
  const [refusal, setRefusal] = useState<Refusal | null>(null);

  const create = (req: CreateRequest) => {
    setBusy(true);
    setRefusal(null);
    ask(api.POST("/api/v1/workspaces", { body: req })).then(
      (ws) => router.replace({ pathname: "/workspaces/[id]", params: { id: ws.id } }),
      (err: unknown) => {
        setBusy(false);
        setRefusal(err instanceof Refusal ? err : new Refusal(0, "failed", "The workspace could not be asked for."));
      },
    );
  };

  const hostsFor = (repository: string, golden: string, size: string, task: boolean) =>
    ask(
      api.GET("/api/v1/workspace-hosts", {
        params: {
          query: {
            repository,
            ...(golden !== "" ? { golden } : {}),
            ...(size !== "" ? { size } : {}),
            ...(task ? { task: "true" } : {}),
          },
        },
      }),
    );

  return <NewWorkspaceView onCreate={create} busy={busy} refusal={refusal} hostsFor={hostsFor} />;
}
