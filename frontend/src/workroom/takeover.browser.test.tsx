import { flush } from "solid-js";
import { describe, expect, it } from "vitest";
import { page } from "vitest/browser";
import { renderAtRoute } from "../test-support/render.tsx";
import { createTestRoom } from "../test-support/room.ts";
import { stateUpdate, USER } from "../test-support/wire.ts";
import { WorkroomPage } from "./workroom-page.tsx";

describe("an unknown takeover", () => {
  it.each([
    { control: "Pause & Take Over", path: "/portal/workrooms/w", mode: "gdd" as const },
    { control: "Take Driver", path: "/portal/workrooms/w?tab=participants", mode: "interactive" as const },
  ])("keeps its same-request retry from '$control' after room state already shows the takeover", async ({ control, path, mode }) => {
    const { room, sent } = createTestRoom({
      cutSeq: 3,
      driver: { driver_user_id: "0193ad20-0000-7000-8000-0000000000ee", driver_revision: 1, execution_mode: mode, mode_generation: 1 },
    });
    await expect.poll(() => room.state()).toBe("live");
    renderAtRoute(path, () => <WorkroomPage room={room} userId={USER.id} meta={{ repo: "symmetry", reference: "SYM-1", title: "Lock" }} />, { shell: true });

    await page.getByRole("button", { name: control }).click();
    await expect.element(page.getByRole("button", { name: "Requesting takeover…" })).toBeDisabled();
    sent.posts[0]?.fail(new TypeError("network"));
    await expect.element(page.getByRole("button", { name: "Retry takeover" })).toBeVisible();

    room.server.stateUpdated(
      stateUpdate({ roomSeq: room.diagnostics().roomSeq, stateVersion: 2, driver: { user_id: USER.id, revision: 2, execution_mode: "interactive", mode_generation: 2 } }),
    );
    flush();
    expect(document.body.textContent).toContain("No reply from Control");
    await page.getByRole("button", { name: "Retry takeover" }).click();
    await expect.poll(() => sent.posts.length).toBe(2);
    expect(sent.posts[1]?.body).toEqual(sent.posts[0]?.body);
  });
});
