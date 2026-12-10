import { api, ask } from "../api/browser";
import { EnergyScreen } from "../screens/energy";

export default function Energy() {
  return <EnergyScreen api={api} ask={ask} />;
}
