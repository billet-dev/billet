import { api, ask } from "../api/browser";
import { AlertsScreen } from "../screens/alerts";

export default function Alerts() {
  return <AlertsScreen api={api} ask={ask} />;
}
