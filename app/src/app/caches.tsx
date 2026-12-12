import { api, ask } from "../api/browser";
import { CachesScreen } from "../screens/caches";

export default function Caches() {
  return <CachesScreen api={api} ask={ask} />;
}
