import { api, ask } from "../../api/browser";
import { JobStatsScreen } from "../../screens/jobstats";

export default function JobStats() {
  return <JobStatsScreen api={api} ask={ask} />;
}
