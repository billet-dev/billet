import { api, ask } from "../api/browser";
import { FleetScreen } from "../screens/fleet";

export default function Fleet() {
  return <FleetScreen api={api} ask={ask} />;
}
