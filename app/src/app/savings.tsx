import { api, ask } from "../api/browser";
import { SavingsScreen } from "../screens/savings";

export default function Savings() {
  return <SavingsScreen api={api} ask={ask} />;
}
