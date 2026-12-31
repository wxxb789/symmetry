import { render } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { describe, expect, it } from "vitest";
import { page } from "vitest/browser";
import type { ApiResult } from "../lib/api.ts";
import type { LatestSwitchProjection } from "../lib/contract.ts";
import { createTestRoom, type TestRoom } from "../test-support/room.ts";
import { message, RUN_ID, stateUpdate, uuid } from "../test-support/wire.ts";
import { SwitchAgentDialog } from "./dialogs.tsx";

const CLAIM = { instance_id: uuid(10), worktree_id: uuid(11), owner_run_id: RUN_ID, active_switch_id: null, fenced_until_stop_of_run_id: null, lock_version: 1 };
const LOSSES = { encrypted_thinking_stripped: 0, role_flattened: 0, aborted_partial_tool: 0, truncated_tool_output: 0, fallback_constructed_context: 0 };
const SWITCH_ID = uuid(50);

const latestSwitch = (switch_id: string, state: LatestSwitchProjection["state"], native: string): LatestSwitchProjection => ({
  switch_id,
  state,
  to_agent_profile: "codex",
  fidelity: { converted: true, installed: true, loaded: true, resumed: true, seeded_target_session_id: "seed", observed_native_session_id: native, losses: LOSSES },
});

const run = () => page.getByRole("button", { name: /^(Drain & Switch|Draining|Retry Switch)/ });

/** The dialog over a live room, with `state_version` updates pushed like Control does. */
async function open(options: { isDriver?: boolean; claimed?: boolean } = {}) {
  const test: TestRoom = createTestRoom({ cutSeq: 3 });
  const { room } = test;
  await expect.poll(() => room.state()).toBe("live");
  let version = 1;
  const update = (projection: Parameters<typeof stateUpdate>[0]): void => {
    version += 1;
    room.server.stateUpdated(stateUpdate({ roomSeq: room.diagnostics().roomSeq, stateVersion: version, ...projection }));
    flush();
  };
  update({ worktree_claim: options.claimed === false ? null : CLAIM });
  render(() => (
    <SwitchAgentDialog
      room={room}
      currentProfile="codex"
      ownerRunId={room.view.worktreeClaim()?.owner_run_id ?? null}
      isDriver={options.isDriver ?? true}
      latestReceipt={room.view.latestSwitchReceipt()}
    />
  ));
  await page.getByRole("button", { name: "Switch Agent" }).click();
  return { ...test, update };
}

const accepted = (): ApiResult<unknown> => ({
  ok: true,
  data: {
    switch_id: SWITCH_ID,
    state: "pending",
    event: message(4),
    replayed: false,
    approval_events: [],
  },
});

describe("Drain & Switch", () => {
  it.each([
    { name: "without the driver seat", options: { isDriver: false }, reason: "Only the current task driver can initiate a same-worktree switch." },
    { name: "without a writer claim", options: { claimed: false }, reason: "No active writer run holds the worktree claim to drain and switch." },
  ])("is disabled $name", async ({ options, reason }) => {
    await open(options);
    await expect.element(run()).toBeDisabled();
    await expect.element(page.getByText(reason)).toBeVisible();
  });

  it("enables live when room state gains the claim and shows Draining while pending", async () => {
    const { update, sent } = await open({ claimed: false });
    update({ worktree_claim: CLAIM });
    await run().click();
    await expect.element(run()).toMatchTextContent("Draining");
    await expect.element(run()).toBeDisabled();
    expect(sent.posts.map((post) => [post.url, post.body["to_agent_profile"], post.body["from_run_id"]])).toEqual([
      [expect.stringMatching(/\/tasks\/[^/]+\/switch$/), "codex", RUN_ID],
    ]);
  });
});

describe("switch progress", () => {
  it("follows only the command's own switch_id until its receipt completes", async () => {
    const { update, sent } = await open();
    update({ worktree_claim: CLAIM, latest_switch: latestSwitch(uuid(49), "completed", "old-native") });
    await run().click();
    await expect.poll(() => sent.posts.length).toBe(1);
    sent.posts[0]?.respond(accepted());
    await expect.element(page.getByRole("status")).toMatchTextContent("awaiting physical WaitStopped proof");
    expect(document.body.textContent).not.toContain("old-native");

    update({ worktree_claim: CLAIM, latest_switch: latestSwitch(SWITCH_ID, "completed", "new-native") });
    await expect.element(page.getByRole("status")).toMatchTextContent("Switch completed & resumed (new-native).");
    await expect.element(page.getByText("Observed native session: new-native")).toBeVisible();
  });

  it("shows a rejection with its code and keeps the dialog open", async () => {
    const { sent } = await open();
    await run().click();
    await expect.poll(() => sent.posts.length).toBe(1);
    sent.posts[0]?.respond({ ok: false, error: { kind: "http", status: 409, body: { error: "driver_revision_mismatch" }, retry: null } });
    await expect.element(page.getByRole("alert")).toMatchTextContent("Switch rejected by Control: driver_revision_mismatch.");
    await expect.element(page.getByRole("dialog")).toBeVisible();
  });
});
