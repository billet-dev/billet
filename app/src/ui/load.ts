import { useCallback, useEffect, useRef, useState } from "react";

import { Refusal } from "../api/client";

// Loaded is what a screen holds of an answer: still loading, the answer, or its refusal;
// never an empty answer standing in for one that could not be read.
export type Loaded<T> =
  | { state: "loading" }
  | { state: "ok"; value: T; stale?: Refusal }
  | { state: "refused"; refusal: Refusal };

function asRefusal(err: unknown): Refusal {
  return err instanceof Refusal ? err : new Refusal(0, "failed", "Something in this app failed; reload the page.");
}

// useLoad loads once, again whenever one of deps changes, and again when reload is called; an
// answer that arrives after a newer load began is dropped. reload's promise settles when its
// own answer has, so a poll asks again only once the last ask is answered.
// The third function, refresh, reads again in the background: an answer replaces what is shown,
// and a refusal keeps it, marked stale with why, rather than taking it from a person reading it.
export function useLoad<T>(
  load: () => Promise<T>,
  deps: readonly unknown[] = [],
): [Loaded<T>, () => Promise<void>, () => Promise<void>] {
  const [loaded, setLoaded] = useState<Loaded<T>>({ state: "loading" });
  const generation = useRef(0);
  const current = useRef(load);
  current.current = load;

  const reload = useCallback(() => {
    const mine = ++generation.current;

    return current.current().then(
      (value) => {
        if (mine === generation.current) {
          setLoaded({ state: "ok", value });
        }
      },
      (err: unknown) => {
        if (mine === generation.current) {
          setLoaded({ state: "refused", refusal: asRefusal(err) });
        }
      },
    );
  }, []);

  const refresh = useCallback(() => {
    const mine = ++generation.current;

    return current.current().then(
      (value) => {
        if (mine === generation.current) {
          setLoaded({ state: "ok", value });
        }
      },
      (err: unknown) => {
        if (mine === generation.current) {
          setLoaded((was) => (was.state === "ok" ? { ...was, stale: asRefusal(err) } : { state: "refused", refusal: asRefusal(err) }));
        }
      },
    );
  }, []);

  useEffect(() => {
    // A CHANGED ASK SHOWS NOTHING OF THE LAST ONE'S ANSWER while its own is read.
    setLoaded({ state: "loading" });
    reload();

    return () => {
      generation.current++;
    };
  }, [reload, ...deps]);

  return [loaded, reload, refresh];
}
