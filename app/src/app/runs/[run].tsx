import { useLocalSearchParams } from "expo-router";

import { api, ask } from "../../api/browser";
import { RunScreen } from "../../screens/runscreen";

export default function Run() {
  const { run, repository } = useLocalSearchParams<{ run: string; repository?: string }>();

  return <RunScreen key={`${repository ?? ""}:${run}`} run={run ?? ""} repository={repository ?? ""} api={api} ask={ask} />;
}
