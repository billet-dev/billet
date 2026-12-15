import { fireEvent, render, screen } from "@testing-library/react-native";

import { Refusal } from "../src/api/client";
import { changedWhileRead, devicesShown, mismatchRetries, NotificationsView, type Devices } from "../src/screens/notifications";

const button = (name: string) => screen.getByRole("button", { name });

function view(devices: Devices, over: { supported?: boolean; notice?: string; onTurnOn?: () => void; onRemove?: (id: string) => void } = {}) {
  return render(
    <NotificationsView
      devices={devices}
      supported={over.supported ?? true}
      busy={false}
      notice={over.notice ?? ""}
      onTurnOn={over.onTurnOn ?? (() => {})}
      onRemove={over.onRemove ?? (() => {})}
      retry={() => {}}
    />,
  );
}

describe("the account's notifications", () => {
  it("lists the person's devices by their browser, says which this session made, and turns one off once confirmed", async () => {
    const onRemove = jest.fn();
    await view(
      {
        state: "ok",
        devices: [
          { id: "d1", service: "google", created_at: "2026-12-14T12:00:00Z", this_session: true },
          { id: "d2", service: "other", created_at: "2026-12-13T12:00:00Z", this_session: false },
        ],
      },
      { onRemove },
    );

    expect(screen.getByText("Chrome, Chromium or Android")).toBeTruthy();
    expect(screen.getByText(/, from this session$/)).toBeTruthy();
    expect(screen.getByText("A browser")).toBeTruthy();

    await fireEvent.press(screen.getAllByRole("button", { name: "Turn off" })[1]!);
    expect(onRemove).not.toHaveBeenCalled();
    await fireEvent.press(button("Press again to turn it off"));
    expect(onRemove).toHaveBeenCalledWith("d2");
  });

  it("turns this browser on, or says it cannot be", async () => {
    const onTurnOn = jest.fn();
    await view({ state: "ok", devices: [] }, { onTurnOn });
    expect(screen.getByText("No device is turned on.")).toBeTruthy();
    await fireEvent.press(button("Turn on for this browser"));
    expect(onTurnOn).toHaveBeenCalled();

    await view({ state: "ok", devices: [] }, { supported: false });
    expect(screen.queryByRole("button", { name: "Turn on for this browser" })).toBeNull();
    expect(screen.getByText(/cannot be sent notifications/)).toBeTruthy();
  });

  it("says a control plane that sends none, and a read that failed, never an empty list", async () => {
    await view({ state: "off" });
    expect(screen.getByText("This control plane sends no notifications.")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Turn on for this browser" })).toBeNull();

    await view({ state: "refused", refusal: new Refusal(503, "unavailable", "The control plane could not tell; try again.") });
    expect(screen.getByText(/could not tell/)).toBeTruthy();
    expect(screen.queryByText("No device is turned on.")).toBeNull();
    // NO BROWSER IS ASKED ITS LEAVE BEFORE THE CONTROL PLANE SAID IT TAKES DEVICES.
    expect(screen.queryByRole("button", { name: "Turn on for this browser" })).toBeNull();

    await view({ state: "loading" });
    expect(screen.queryByRole("button", { name: "Turn on for this browser" })).toBeNull();
  });
});

describe("what the account shows of the devices", () => {
  const row = { id: "d1", service: "google", created_at: "2026-12-14T12:00:00Z", this_session: true };
  const ok = (owner: number) => ({ state: "ok" as const, value: { owner, devices: { state: "ok" as const, devices: [row] } } });
  const signedIn = (person: number) => ({ state: "ok" as const, person });

  it("shows a list only where its person is the session's, and nothing while either read is pending or stale", () => {
    expect(devicesShown(signedIn(42), ok(42), false, 0)).toEqual({ shown: { state: "ok", devices: [row] }, readAgain: false });
    // AN ID PAST WHAT A NUMBER HOLDS EXACTLY NEVER MATCHES.
    const big = 2 ** 53;
    expect(devicesShown(signedIn(big), ok(big), false, 0).readAgain).toBe(true);
    expect(devicesShown(signedIn(42), ok(42), true, 0)).toEqual({ shown: { state: "loading" }, readAgain: false });
    expect(devicesShown({ state: "loading", person: 0 }, ok(42), false, 0)).toEqual({ shown: { state: "loading" }, readAgain: false });
    expect(devicesShown(signedIn(42), { state: "loading" }, false, 0)).toEqual({ shown: { state: "loading" }, readAgain: false });
  });

  it("reads two that disagree again a few times, then asks the person, and never reads again after that", () => {
    for (let retried = 0; retried < mismatchRetries; retried++) {
      expect(devicesShown(signedIn(42), ok(7), false, retried)).toEqual({ shown: { state: "loading" }, readAgain: true });
    }
    expect(devicesShown(signedIn(42), ok(7), false, mismatchRetries)).toEqual({
      shown: { state: "refused", refusal: changedWhileRead },
      readAgain: false,
    });
    // A LIST NAMING NOBODY IS NOBODY'S, even beside a session naming nobody either (an issuer's, unlinked).
    expect(devicesShown(signedIn(42), ok(0), false, 0).readAgain).toBe(true);
    expect(devicesShown(signedIn(0), ok(0), false, 0).readAgain).toBe(true);
  });

  it("shows push turned off, and a refusal, whoever the session is, since neither names anybody", () => {
    const off = { state: "ok" as const, value: { owner: 0, devices: { state: "off" as const } } };
    expect(devicesShown(signedIn(42), off, false, 0)).toEqual({ shown: { state: "off" }, readAgain: false });
    const refusal = new Refusal(503, "unavailable", "try again");
    expect(devicesShown(signedIn(42), { state: "refused", refusal }, false, 0)).toEqual({ shown: { state: "refused", refusal }, readAgain: false });
    const said = { state: "ok" as const, value: { owner: 0, devices: { state: "refused" as const, refusal } } };
    expect(devicesShown(signedIn(42), said, false, 0)).toEqual({ shown: { state: "refused", refusal }, readAgain: false });
  });
});
