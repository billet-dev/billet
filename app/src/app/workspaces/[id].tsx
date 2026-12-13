import { useFocusEffect, useLocalSearchParams, useRouter } from "expo-router";
import { useCallback, useState } from "react";

import { api, ask } from "../../api/browser";
import { WorkspaceScreen } from "../../screens/workspacescreen";

export default function Workspace() {
  const { id } = useLocalSearchParams<{ id: string }>();
  const router = useRouter();
  // FOCUSED while it is the screen shown: one a fork's screen covers asks nothing on its own.
  const [focused, setFocused] = useState(true);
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
