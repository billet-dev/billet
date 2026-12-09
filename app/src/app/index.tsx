import { api, ask } from "../api/browser";
import { OverviewScreen } from "../screens/overview";

// The app's first screen: how the jobs a person may see went, over time.
export default function Index() {
  return <OverviewScreen api={api} ask={ask} />;
}
