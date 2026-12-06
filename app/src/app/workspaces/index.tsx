import { useRouter } from "expo-router";
import { useState } from "react";

import { api, ask } from "../../api/browser";
import { WorkspaceListView } from "../../screens/workspaces";
import { Loading, Refused, Screen } from "../../ui/kit";
import { useLoad } from "../../ui/load";
import { usePoll } from "../../ui/poll";
import { moving } from "../../workspaces/words";

export default function Workspaces() {
  const router = useRouter();
  const [shared, setShared] = useState(false);
  const [list, reload] = useLoad(
    () => ask(api.GET("/api/v1/workspaces", { params: { query: shared ? { shared: "true" } : {} } })),
    [shared],
  );

  usePoll(list.state === "ok" && (list.value.workspaces ?? []).some(moving), reload);

  switch (list.state) {
    case "loading":
      return <Loading />;
    case "refused":
      return (
        <Screen>
          <Refused refusal={list.refusal} retry={reload} />
        </Screen>
      );
    case "ok":
      return (
        <WorkspaceListView
          workspaces={list.value.workspaces ?? []}
          shared={shared}
          onShared={setShared}
          onNew={() => router.push("/workspaces/new")}
        />
      );
  }
}
