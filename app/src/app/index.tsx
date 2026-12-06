import { Redirect } from "expo-router";

// The app's first screen is a person's workspaces.
export default function Index() {
  return <Redirect href="/workspaces" />;
}
