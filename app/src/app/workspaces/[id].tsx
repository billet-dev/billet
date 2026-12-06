import { useLocalSearchParams, useRouter } from "expo-router";

import { api, ask } from "../../api/browser";
import { WorkspaceScreen } from "../../screens/workspacescreen";

export default function Workspace() {
  const { id } = useLocalSearchParams<{ id: string }>();
  const router = useRouter();

  return (
    <WorkspaceScreen
      key={id}
      id={id ?? ""}
      api={api}
      ask={ask}
      open={(fork) => router.push({ pathname: "/workspaces/[id]", params: { id: fork } })}
    />
  );
}
