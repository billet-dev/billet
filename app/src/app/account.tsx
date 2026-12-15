import { useFocusEffect } from "expo-router";
import { useCallback, useEffect, useRef, useState } from "react";

import { api, ask, signOut } from "../api/browser";
import { Refusal } from "../api/client";
import { noSignOutToken } from "../api/signout";
import { browserPush, pushApi } from "../push/browserpush";
import { turnOffHere, turnOn } from "../push/push";
import { AccountView } from "../screens/account";
import { NotificationsView, turnedOnWords, type Devices } from "../screens/notifications";
import { Loading, Refused, Screen } from "../ui/kit";
import { useLoad } from "../ui/load";

// Listed is what the control plane said of the person's devices, and GitHub's id for the person whose they are
// (0 where it said none).
interface Listed {
  owner: number;
  devices: Devices;
}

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
  const [pushNotice, setPushNotice] = useState("");
  const [busy, setBusy] = useState(false);

  // READ AGAIN EACH TIME THE SCREEN IS SHOWN, the screen focused or its tab shown again, and nothing of the
  // devices shown until both are read again: the navigator keeps a screen, and another tab can change who is
  // signed in meanwhile.
  const [stale, setStale] = useState(false);
  const generation = useRef(0);
  const readAgain = useCallback(() => {
    const mine = ++generation.current;
    setStale(true);
    void Promise.allSettled([reload(), reloadDevices()]).then(() => {
      if (mine === generation.current) {
        setStale(false);
      }
    });
  }, [reload, reloadDevices]);
  const first = useRef(true);
  useFocusEffect(
    useCallback(() => {
      if (first.current) {
        first.current = false;
      } else {
        readAgain();
      }
    }, [readAgain]),
  );
  useEffect(() => {
    if (typeof document === "undefined") {
      return;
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
  }, [readAgain]);

  // THE DEVICES ARE SHOWN ONLY WHERE THEIR PERSON IS THE SESSION'S, and only once both are read afresh: two reads
  // of one browser can be two people's. Two that disagree are read again, a few times at most, then said.
  const person = session.state === "ok" ? (session.value.github_id ?? 0) : 0;
  const mismatched =
    !stale && listed.state === "ok" && listed.value.devices.state === "ok" && (listed.value.owner <= 0 || listed.value.owner !== person);
  const retries = useRef(0);
  useEffect(() => {
    if (!mismatched) {
      retries.current = 0;
    } else if (retries.current < 2) {
      retries.current++;
      readAgain();
    }
  }, [mismatched, readAgain]);

  let shown: Devices = { state: "loading" };
  if (mismatched && retries.current >= 2) {
    shown = { state: "refused", refusal: new Refusal(0, "changed", "Who is signed in here changed while this was read; try again.") };
  } else if (!stale && listed.state === "ok" && !mismatched) {
    shown = listed.value.devices;
  } else if (!stale && listed.state === "refused") {
    shown = { state: "refused", refusal: listed.refusal };
  }

  // WHAT AN ACTION SAID IS THE PERSON'S WHO ASKED IT, cleared once another is signed in.
  useEffect(() => {
    setPushNotice("");
  }, [person]);

  // act runs one change to the devices and reads them and the session again, saying what failed, so what is
  // shown is the person's signed in now.
  const act = (change: () => Promise<string>) => {
    setBusy(true);
    setPushNotice("");
    change()
      .then(setPushNotice, (err: unknown) => setPushNotice(err instanceof Error ? err.message : String(err)))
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
              devices={shown}
              supported={browserPush.supported}
              busy={busy}
              notice={pushNotice}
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
