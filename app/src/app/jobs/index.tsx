import { api, ask } from "../../api/browser";
import { JobsScreen } from "../../screens/jobs";

export default function Jobs() {
  return <JobsScreen api={api} ask={ask} />;
}
