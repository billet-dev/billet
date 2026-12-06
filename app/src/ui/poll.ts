import { useEffect } from "react";

// usePoll calls reload every interval while active is true, and never while the page is
// hidden, so a workspace on its way somewhere is followed without anyone asking.
export function usePoll(active: boolean, reload: () => void, interval = 5000): void {
  useEffect(() => {
    if (!active) {
      return;
    }
    const timer = setInterval(() => {
      if (typeof document === "undefined" || document.visibilityState !== "hidden") {
        reload();
      }
    }, interval);

    return () => clearInterval(timer);
  }, [active, reload, interval]);
}
