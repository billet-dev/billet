import { api, ask } from "../api/browser";
import { LogSearchScreen } from "../screens/logsearch";

export default function Logs() {
  return <LogSearchScreen api={api} ask={ask} />;
}
