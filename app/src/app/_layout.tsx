import { Stack, usePathname } from "expo-router";

import { Shell } from "../ui/shell";
import { colors } from "../ui/theme";

// The app's frame around every screen. The navigator keeps each screen it shows, so going back
// to a list finds it as it was left; its own header is the shell's, and its background the page's.
export default function Layout() {
  const path = usePathname();

  return (
    <Shell path={path}>
      <Stack screenOptions={{ headerShown: false, contentStyle: { backgroundColor: colors.page } }} />
    </Shell>
  );
}
