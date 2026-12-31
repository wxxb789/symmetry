/** Every axe run lives here: one render per surface, checked in both themes by flipping `data-theme`. */
import { render } from "@solidjs/testing-library";
import type { Component } from "solid-js";
import { expect, it } from "vitest";
import { page, userEvent } from "vitest/browser";
import BoardPage from "./board/board-page.tsx";
import InboxPage from "./inbox/inbox-page.tsx";
import InstancesPage from "./instances/instances-page.tsx";
import { PrimitivesFixture } from "./primitives/primitives-fixture.tsx";
import SessionsPage from "./sessions/sessions-page.tsx";
import { LoginPage } from "./shell/login.tsx";
import { SessionContext } from "./shell/session.tsx";
import { fakePhoenix } from "./test-support/fake-phoenix.ts";
import { stubFetch } from "./test-support/http.ts";
import { board, boardTask, fleet, fleetInstance, inbox, memoryNote, memoryNotes, sessions } from "./test-support/portal.ts";
import { renderAtRoute, seriousViolations } from "./test-support/render.tsx";
import { createTestRoom } from "./test-support/room.ts";
import { roomEvent, USER } from "./test-support/wire.ts";
import { FixtureWorkroom } from "./workroom/fixture-workroom.tsx";

/** Asserts no serious or critical violation in either theme, within `context` (the whole page by default). */
async function accessible(context?: Element): Promise<void> {
  for (const theme of ["dark", "light"]) {
    document.documentElement.dataset["theme"] = theme;
    expect(await seriousViolations(context)).toEqual([]);
  }
}

it("workroom: inspector tabs, command palette, held draft in auto mode, collapsed inspector and composer elevation", async () => {
  await page.viewport(1600, 1000);
  // A short transcript keeps each of the axe passes cheap.
  const { room } = createTestRoom({
    cutSeq: 6,
    driver: { driver_user_id: USER.id, driver_revision: 3, execution_mode: "gdd", mode_generation: 1 },
  });
  render(() => <FixtureWorkroom room={() => room} />);
  await expect.poll(() => room.state()).toBe("live");
  room.server.frame(
    roomEvent(7, "held_draft", { body: "Held for review before relay.", observed_room_seq: 6, room_seq: 7, turn_id: "t-held" }, {
      author_kind: "agent",
      author_agent_profile: "codex",
    }),
  );
  await expect.element(page.getByText("held draft", { exact: true })).toBeVisible();
  await expect.element(page.getByRole("button", { name: "Execution mode: GDD Auto" })).toBeVisible();
  // One pass over the whole page; afterwards only what each step changes is sampled again.
  await accessible();
  for (const tab of [/^Diff/, "Plan", "Participants", "Memory"]) {
    await page.getByRole("tab", { name: tab }).click();
    await accessible(page.getByRole("tabpanel").element());
  }

  const composer = document.querySelector("form.dual-shadow") as HTMLElement;
  // The elevated shadow has two layers in dark and adds the bevel inset in light.
  for (const [theme, layers] of [["dark", 2], ["light", 3]] as const) {
    document.documentElement.dataset["theme"] = theme;
    await expect.poll(() => getComputedStyle(composer).boxShadow.match(/rgba?\(|oklch\(|color\(/g)?.length).toBe(layers);
  }

  await userEvent.keyboard("{Control>}k{/Control}");
  await expect.element(page.getByRole("dialog")).toBeVisible();
  await accessible(page.getByRole("dialog").element());
  await userEvent.keyboard("{Escape}");
  await expect.poll(() => page.getByRole("dialog").query()).toBeNull();

  await userEvent.keyboard("{Control>}i{/Control}");
  await expect.element(page.getByRole("separator", { name: "Resize inspector" })).toHaveAttribute("aria-valuetext", "Collapsed");
  await accessible();
});

it("sign-in page", async () => {
  renderAtRoute("/portal/login", LoginPage);
  await expect.element(page.getByRole("button", { name: "Sign in with Microsoft" })).toBeVisible();
  await accessible();
});

it("open dialog", async () => {
  render(() => <PrimitivesFixture />);
  await page.getByRole("button", { name: "Open dialog" }).click();
  await expect.element(page.getByRole("dialog")).toBeVisible();
  await accessible();
});

const surfaces: { name: string; path: string; ui: Component; ready: () => ReturnType<typeof page.getByText> }[] = [
  { name: "inbox", path: "/portal/inbox", ui: InboxPage, ready: () => page.getByRole("link", { name: /Alice replied/ }) },
  { name: "board list", path: "/portal/projects", ui: () => <BoardPage />, ready: () => page.getByRole("table") },
  { name: "board columns", path: "/portal/projects?view=board", ui: () => <BoardPage />, ready: () => page.getByRole("region", { name: "Open" }) },
  { name: "session memory", path: "/portal/sessions?view=memory", ui: SessionsPage, ready: () => page.getByRole("heading", { name: "Worktree identity" }) },
  { name: "fleet", path: "/portal/instances", ui: InstancesPage, ready: () => page.getByRole("button", { name: /Inspect diagnostics/ }) },
];

it.each(surfaces)("$name", async ({ path, ui: Ui, ready }) => {
  fakePhoenix().install();
  stubFetch({
    "GET /portal/api/inbox": inbox([
      { id: "i1", kind: "thread_reply", title: "Alice replied", detail: "about the lock", href: "/portal/workrooms/w1", workroom_id: null, severity: "info", occurred_at: null },
    ]),
    "GET /portal/api/board": board({ tasks: [boardTask()] }),
    "GET /portal/api/archive/sessions": sessions(),
    "GET /portal/api/archive/memory-notes": memoryNotes([memoryNote()]),
    "GET /portal/api/fleet": fleet({ instances: [fleetInstance()] }),
  });
  renderAtRoute(path, () => (
    <SessionContext value={USER}>
      <Ui />
    </SessionContext>
  ), { shell: true });
  await expect.element(ready()).toBeVisible();
  await accessible();
});
