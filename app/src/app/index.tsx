import { Redirect } from "expo-router";

// The app's first screen is the account until the workspaces land (#519).
export default function Index() {
  return <Redirect href="/account" />;
}
