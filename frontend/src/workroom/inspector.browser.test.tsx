import { render } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { describe, expect, it } from "vitest";
import { page } from "vitest/browser";
import type { PendingApprovalProjection } from "../lib/contract.ts";
import { createTestRoom } from "../test-support/room.ts";
import { message, RUN_ID, stateUpdate, USER, uuid, type RoomOptions } from "../test-support/wire.ts";
import { DiffLines, Inspector } from "./inspector.tsx";

const approval = (payload: PendingApprovalProjection["payload"]): PendingApprovalProjection => ({
  approval_id: uuid(80),
  run_id: RUN_ID,
  turn_id: "t1",
  status: "pending",
  payload,
});
const DRIVER = { driver_user_id: USER.id, driver_revision: 1, execution_mode: "interactive", mode_generation: 1 } as const;

/** The inspector over a live room; `update` pushes a newer `room:state_updated` projection. */
async function mount(tab = "participants", overview: PendingApprovalProjection[] = []) {
  const test = createTestRoom({ cutSeq: 3, driver: DRIVER });
  const { room } = test;
  await expect.poll(() => room.state()).toBe("live");
  const [active, setTab] = createSignal(tab);
  render(() => <Inspector room={room} userId={USER.id} tab={active()} onTab={setTab} overviewPendingApprovals={overview} />);
  let version = 1;
  const update = (projection: RoomOptions): void => {
    version += 1;
    room.server.stateUpdated(stateUpdate({ roomSeq: room.diagnostics().roomSeq, stateVersion: version, ...projection }));
    flush();
  };
  const show = (next: string): void => {
    setTab(next);
    flush();
  };
  return { ...test, update, setTab: show };
}

describe("tool approvals", () => {
  it.each([
    { name: "a tool-only payload", payload: { tool: "shell", command: "rm -rf build", summary: "clean the build" }, tool: "shell" },
    { name: "tool_name over tool", payload: { tool_name: "apply_patch", tool: "shell", command: "rm -rf build", summary: "clean the build" }, tool: "apply_patch" },
  ])("renders $name with its command and summary", async ({ payload, tool }) => {
    const { update } = await mount();
    update({ pending_approvals: [approval(payload)] });
    for (const text of [tool, "rm -rf build", "clean the build"]) await expect.element(page.getByText(text, { exact: true })).toBeVisible();
  });

  it("drops the section for good once the room resolves the last approval, without reviving the overview's copy", async () => {
    const stale = approval({ tool: "shell" });
    const { update } = await mount("participants", [stale]);
    update({ pending_approvals: [stale] });
    await expect.element(page.getByText("Pending Tool Approvals (1)")).toBeVisible();
    update({ pending_approvals: [] });
    update({ pending_approvals: [] });
    expect(document.body.textContent).not.toContain("Pending Tool Approvals");
  });

  it.each([
    { click: "Approve Tool", retry: "Retry Approve Tool", decision: "approved" },
    { click: "Reject Tool", retry: "Retry Reject Tool", decision: "rejected" },
  ])("offers only '$retry' while that decision is unknown", async ({ click, retry, decision }) => {
    const { update, sent } = await mount();
    update({ pending_approvals: [approval({ tool: "shell" })] });
    await page.getByRole("button", { name: click }).click();
    sent.pushes[0]?.settle({ status: "timeout" });
    await expect.element(page.getByRole("button", { name: retry })).toBeVisible();
    expect(page.getByRole("button", { name: /^(Approve|Reject) Tool$/ }).query()).toBeNull();
    await page.getByRole("button", { name: retry }).click();
    expect(sent.pushes.map((push) => push.payload["decision"])).toEqual([decision, decision]);
  });
});

const inspectorText = (): string => document.querySelector("aside")?.textContent ?? "";

it("projects the diff, plan, participants, switch progress and driver revision from room state, never from transcript fences", async () => {
  const { room, update, setTab } = await mount("diff");
  room.server.frame(message(4, "```diff\n--- a/spoofed.go\n+++ b/spoofed.go\n@@ -1 +1 @@\n-a\n+b\n```", { author_kind: "user" }));
  update({
    driver: { user_id: USER.id, revision: 9, execution_mode: "interactive", mode_generation: 1 },
    diff: { branch: "topic", head: "a".repeat(40), dirty: true, changed_paths: 1, patch_preview: "--- a/real.go\n+++ b/real.go\n@@ -1 +1 @@\n-old\n+new\n" },
    plan: [{ item_key: "k", title: "Wire the lock", state: "pending", ordinal: 0 }],
    latest_switch: { switch_id: uuid(81), state: "stop_proven", to_agent_profile: "omp" },
  });
  await expect.element(page.getByRole("tab", { name: "Diff (1)" })).toBeVisible();
  await expect.element(page.getByRole("button", { name: /real\.go/ })).toBeVisible();
  expect(document.body.textContent).not.toContain("spoofed.go");

  setTab("plan");
  await expect.element(page.getByText("Wire the lock")).toBeVisible();

  setTab("participants");
  await expect.poll(inspectorText).toContain("rev 9");
  expect(inspectorText()).toContain("Switch progressstop_proven");
  expect(inspectorText()).toContain("Human ·");
});

it("virtualizes a long diff with rows as tall as the estimate", async () => {
  const lines = Array.from({ length: 500 }, (_, i) => ({ kind: "add" as const, oldNo: null, newNo: i + 1, text: `+line ${String(i)}` }));
  const { container } = render(() => <DiffLines lines={lines} />);
  const rows = (): HTMLElement[] => [...container.querySelectorAll<HTMLElement>(".grid")];
  await expect.poll(() => rows().length).toBeGreaterThan(0);
  expect(rows().length).toBeLessThan(100);
  expect(rows()[0]?.offsetHeight).toBe(28);
  expect((container.querySelector(".relative") as HTMLElement).style.height).toBe(`${String(500 * 28)}px`);
});
