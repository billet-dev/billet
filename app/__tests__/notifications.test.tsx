import { fireEvent, render, screen } from "@testing-library/react-native";

import { Refusal } from "../src/api/client";
import { NotificationsView, type Devices } from "../src/screens/notifications";

const button = (name: string) => screen.getByRole("button", { name });

function view(devices: Devices, over: { supported?: boolean; notice?: string; onTurnOn?: () => void; onRemove?: (id: string, thisSession: boolean) => void } = {}) {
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

    expect(screen.getByText("Chrome or Android")).toBeTruthy();
    expect(screen.getByText(/, from this session$/)).toBeTruthy();
    expect(screen.getByText("A browser")).toBeTruthy();

    await fireEvent.press(screen.getAllByRole("button", { name: "Turn off" })[1]!);
    expect(onRemove).not.toHaveBeenCalled();
    await fireEvent.press(button("Press again to turn it off"));
    expect(onRemove).toHaveBeenCalledWith("d2", false);

    // A DEVICE THIS SESSION MADE IS SAID TO BE THIS BROWSER, so turning it off ends it here too.
    await fireEvent.press(screen.getAllByRole("button", { name: "Turn off" })[0]!);
    await fireEvent.press(button("Press again to turn it off"));
    expect(onRemove).toHaveBeenLastCalledWith("d1", true);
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
