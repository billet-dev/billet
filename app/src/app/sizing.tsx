import { api, ask } from "../api/browser";
import { SizingScreen } from "../screens/sizing";

export default function Sizing() {
  return <SizingScreen api={api} ask={ask} />;
}
