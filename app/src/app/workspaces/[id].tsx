import { useFocusEffect, useLocalSearchParams, useRouter } from "expo-router";
import { useCallback, useState } from "react";

import { api, ask } from "../../api/browser";
import { WorkspaceScreen } from "../../screens/workspacescreen";

export default function Workspace() {
  const { id } = useLocalSearchParams<{ id: string }>();
  const router = useRouter();
  // FOCUSED while it is the screen shown, and not until it is: one a fork's screen covers, or that mounts
  // covered, asks nothing on its own.
  const [focused, setFocused] = useState(false);
  useFocusEffect(
    useCallback(() => {
      setFocused(true);

      return () => setFocused(false);
    }, []),
  );

  return (
    <WorkspaceScreen
      key={id}
      id={id ?? ""}
      api={api}
      ask={ask}
      active={focused}
      open={(fork) => router.push({ pathname: "/workspaces/[id]", params: { id: fork } })}
    />
  );
}
