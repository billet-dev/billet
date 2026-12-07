import { useLocalSearchParams } from "expo-router";

import { api, ask } from "../../api/browser";
import { JobScreen } from "../../screens/jobscreen";

export default function Job() {
  const { lease } = useLocalSearchParams<{ lease: string }>();

  return <JobScreen key={lease} lease={lease ?? ""} api={api} ask={ask} />;
}
