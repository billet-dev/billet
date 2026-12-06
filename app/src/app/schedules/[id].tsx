import { useLocalSearchParams, useRouter } from "expo-router";

import { api, ask } from "../../api/browser";
import { ScheduleScreen } from "../../screens/schedulescreen";

export default function Schedule() {
  const { id } = useLocalSearchParams<{ id: string }>();
  const router = useRouter();

  return <ScheduleScreen key={id} id={id ?? ""} api={api} ask={ask} leave={() => router.replace("/schedules")} />;
}
