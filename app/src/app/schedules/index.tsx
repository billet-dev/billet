import { useRouter } from "expo-router";

import { api, ask } from "../../api/browser";
import { ScheduleListView } from "../../screens/schedules";
import { Loading, Refused, Screen } from "../../ui/kit";
import { useLoad } from "../../ui/load";

export default function Schedules() {
  const router = useRouter();
  const [list, reload] = useLoad(() => ask(api.GET("/api/v1/schedules")));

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
      return <ScheduleListView schedules={list.value.schedules} onNew={() => router.push("/schedules/new")} />;
  }
}
