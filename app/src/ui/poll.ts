import { useEffect } from "react";

// usePoll asks reload again interval after its last answer settled, while active is true and
// the page is not hidden: never a new ask over one still unanswered, so a slow answer is
// still the one shown, not dropped for the next.
export function usePoll(active: boolean, reload: () => Promise<void>, interval = 5000): void {
  useEffect(() => {
    if (!active) {
      return;
    }

    let stopped = false;
    let timer: ReturnType<typeof setTimeout> | undefined;

    const next = () => {
      timer = setTimeout(() => {
        if (stopped) {
          return;
        }
        if (typeof document !== "undefined" && document.visibilityState === "hidden") {
          next();

          return;
        }
        reload().finally(() => {
          if (!stopped) {
            next();
          }
        });
      }, interval);
    };
    next();

    return () => {
      stopped = true;
      clearTimeout(timer);
    };
  }, [active, reload, interval]);
}
