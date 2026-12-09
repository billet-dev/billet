import { useLocalSearchParams } from "expo-router";

import { api, ask } from "../../api/browser";
import { JobScreen, partOf } from "../../screens/jobscreen";

export default function Job() {
  const { lease, tab } = useLocalSearchParams<{ lease: string; tab?: string }>();

  return <JobScreen key={lease} lease={lease ?? ""} api={api} ask={ask} initial={partOf(tab)} />;
}
