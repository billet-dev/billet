import { useFocusEffect } from "expo-router";
import { useCallback, useEffect, useRef, useState } from "react";

import { api, ask, signOut } from "../api/browser";
import { Refusal } from "../api/client";
import { noSignOutToken } from "../api/signout";
import { browserPush, pushApi } from "../push/browserpush";
import { turnOffHere, turnOn } from "../push/push";
import { AccountView } from "../screens/account";
import { devicesShown, NotificationsView, turnedOnWords, type Devices, type Listed } from "../screens/notifications";
import { Loading, Refused, Screen } from "../ui/kit";
import { useLoad } from "../ui/load";

// devicesOf is what the control plane said of the person's devices, push turned off being its 501, a refusal
// said rather than thrown, so the account beside it still shows.
async function devicesOf(): Promise<Listed> {
  try {
    const list = await ask(api.GET("/api/v1/push/subscriptions"));

    return { owner: list.github_id, devices: { state: "ok", devices: list.devices ?? [] } };
  } catch (err) {
    if (err instanceof Refusal) {
      return { owner: 0, devices: err.status === 501 ? { state: "off" } : { state: "refused", refusal: err } };
    }
    throw err;
  }
}

export default function Account() {
  const [session, reload] = useLoad(() => ask(api.GET("/api/v1/session")));
  const [listed, reloadDevices] = useLoad(devicesOf);
  const [notice, setNotice] = useState("");
  // WHAT AN ACTION SAID, with the person who asked it: shown only while they are the one signed in.
  const [pushNotice, setPushNotice] = useState({ text: "", person: 0 });
  const [busy, setBusy] = useState(false);

  // READ AGAIN EACH TIME THE SCREEN IS SHOWN, the screen or its window focused or its tab shown again, and nothing of
  // the devices shown until both are read again: the navigator keeps a screen, and another tab can change who is
  // signed in meanwhile. A read the person or the screen began starts the count of retries afresh; one the count
  // itself began does not.
  const [stale, setStale] = useState(false);
  const generation = useRef(0);
  const retried = useRef(0);
  const readBoth = useCallback(
    (fresh: boolean) => {
      if (fresh) {
        retried.current = 0;
      }
      const mine = ++generation.current;
      setStale(true);
      void Promise.allSettled([reload(), reloadDevices()]).then(() => {
        if (mine === generation.current) {
          setStale(false);
        }
      });
    },
    [reload, reloadDevices],
  );
  const readAgain = useCallback(() => readBoth(true), [readBoth]);
  // ONLY WHILE THIS SCREEN IS THE ONE SHOWN: a screen the navigator keeps behind another reads nothing, so it never
  // sends the page in front to sign in again.
  const first = useRef(true);
  useFocusEffect(
    useCallback(() => {
      if (first.current) {
        first.current = false;
      } else {
        readAgain();
      }
      if (typeof document === "undefined") {
        return undefined;
      }
      const shown = () => {
        if (document.visibilityState === "visible") {
          readAgain();
        } else {
          setStale(true);
        }
      };
      // AND WHEN THE WINDOW IS COME BACK TO, which a window left visible beside another says by its focus alone.
      const focused = () => readAgain();
      document.addEventListener("visibilitychange", shown);
      window.addEventListener("focus", focused);

      return () => {
        document.removeEventListener("visibilitychange", shown);
        window.removeEventListener("focus", focused);
      };
    }, [readAgain]),
  );

  const person = session.state === "ok" ? (session.value.github_id ?? 0) : 0;
  const decided = devicesShown(
    { state: session.state, person },
    listed.state === "ok" ? { state: "ok", value: listed.value } : listed.state === "refused" ? { state: "refused", refusal: listed.refusal } : { state: "loading" },
    stale,
    retried.current,
  );
  const again = decided.readAgain;
  useEffect(() => {
    if (again) {
      retried.current++;
      readBoth(false);
    }
  }, [again, readBoth]);

  // act runs one change to the devices and reads them and the session again, saying what failed to the person who
  // asked it, so what is shown is the person's signed in now.
  const act = (change: () => Promise<string>) => {
    const asker = person;
    setBusy(true);
    setPushNotice({ text: "", person: asker });
    change()
      .then(
        (text) => setPushNotice({ text, person: asker }),
        (err: unknown) => setPushNotice({ text: err instanceof Error ? err.message : String(err), person: asker }),
      )
      .finally(() => {
        setBusy(false);
        readAgain();
      });
  };

  switch (session.state) {
    case "loading":
      return <Loading />;
    case "refused":
      return (
        <Screen>
          <Refused refusal={session.refusal} retry={readAgain} />
        </Screen>
      );
    case "ok":
      return (
        <AccountView
          session={session.value}
          notice={notice}
          notifications={
            <NotificationsView
              devices={decided.shown}
              supported={browserPush.supported}
              busy={busy}
              notice={pushNotice.person === person ? pushNotice.text : ""}
              retry={readAgain}
              onTurnOn={() =>
                act(async () => {
                  const r = await turnOn(browserPush, pushApi);

                  return r === "on" ? "" : turnedOnWords[r];
                })
              }
              onRemove={(id) =>
                act(async () => {
                  // THE CONTROL PLANE'S ROW ALONE: a browser holding a subscription with no row is sent nothing, and
                  // its next Turn on keeps it.
                  await ask(api.DELETE("/api/v1/push/subscriptions/{id}", { params: { path: { id } } }));

                  return "";
                })
              }
            />
          }
          onSignOut={() => {
            // THE SIGN-OUT FIRST, never waiting on the browser: the session's end drops its devices, and what this
            // browser showed names nothing of the person's. Ending the subscription and closing what it showed is
            // begun once the sign-out is posted, as far as the page lives to do; a sign-out not posted ends nothing.
            if (!signOut()) {
              setNotice(noSignOutToken);

              return;
            }
            void turnOffHere(browserPush);
          }}
        />
      );
  }
}
