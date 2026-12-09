import { useLocalSearchParams } from "expo-router";

import { api, ask } from "../../api/browser";
import { JobScreen, partOf } from "../../screens/jobscreen";

export default function Job() {
  const { lease, tab } = useLocalSearchParams<{ lease: string; tab?: string }>();

  // KEYED BY THE TAB TOO, so a link naming another tab of the same job opens on it.
  return <JobScreen key={`${lease}:${partOf(tab) ?? ""}`} lease={lease ?? ""} api={api} ask={ask} initial={partOf(tab)} />;
}
