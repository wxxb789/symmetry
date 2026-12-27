import { describe, expect, it } from "vitest";
import { createWorkroomView } from "./workroom-store.ts";
import { WorkroomChannel, type ChannelHost } from "./workroom-channel.ts";
import { FIXTURE_WORKROOM, FIXTURE_WRITER_RUN, fixtureSnapshot } from "../workroom/fixture-data.ts";
import type { DriverState, LatestSwitchProjection, RoomStateUpdated, SwitchFidelityProjection } from "./wire-schemas.ts";

const SWITCH_A = "0193ad13-0000-7000-8000-00000000000a";
const SWITCH_B = "0193ad13-0000-7000-8000-00000000000b";
const TURN = { run_id: FIXTURE_WRITER_RUN, turn_id: "turn-switch" };
const DRIVER: DriverState = {
  driver_user_id: "0193ad10-0000-7000-8000-0000000000b2",
  driver_revision: 3,
  execution_mode: "interactive",
  mode_generation: 1,
};

class Host implements ChannelHost {
  pulls = 0;
  join(): void {}
  pullSnapshot(): void {
    this.pulls += 1;
  }
}

const fidelity = (resumed: boolean | null, observed = "native-x"): SwitchFidelityProjection => ({
  converted: true,
  installed: true,
  loaded: true,
  resumed,
  seeded_target_session_id: "seed-x",
  ...(observed === "" ? {} : { observed_native_session_id: observed }),
  losses: {
    encrypted_thinking_stripped: 0,
    role_flattened: 0,
    aborted_partial_tool: 0,
    truncated_tool_output: 0,
    fallback_constructed_context: 0,
  },
});

const latestSwitch = (switch_id: string, state: LatestSwitchProjection["state"], fidelityValue?: SwitchFidelityProjection | null): LatestSwitchProjection => ({
  switch_id,
  from_run_id: FIXTURE_WRITER_RUN,
  to_agent_profile: "omp",
  state,
  ...(fidelityValue === undefined ? {} : { fidelity: fidelityValue }),
});

function stateUpdate(overrides: Partial<RoomStateUpdated> = {}): RoomStateUpdated {
  return {
    workroom_id: FIXTURE_WORKROOM,
    room_seq: 1,
    state_version: 2,
    redaction_version: 0,
    driver: DRIVER,
    worktree_claim: null,
    active_runs: [],
    active_turns: [],
    gdd_stage: null,
    plan: [],
    diff: null,
    pending_approvals: [],
    latest_switch: null,
    ...overrides,
  };
}

describe("WorkroomChannel switch progress from room projection", () => {
  it("derives progress only from latest_switch, replacing older switches and ignoring stale state_version", () => {
    const host = new Host();
    const channel = new WorkroomChannel(host);
    const view = createWorkroomView(channel, { scheduleFrame: () => undefined });
    channel.connect();
    channel.applyJoinReply({
      ...fixtureSnapshot(1, 1),
      state_version: 2,
      latest_switch: latestSwitch(SWITCH_A, "completed", fidelity(false)),
    });
    view.sync();
    expect(channel.switchProgress.get(SWITCH_A)?.status).toBe("completed");
    expect(view.latestSwitchReceipt()?.resumed).toBe("no");
    expect(view.switchProgress().get(SWITCH_A)?.receipt?.loaded).toBe("yes");

    channel.receiveRoomStateUpdated(
      stateUpdate({ state_version: 3, latest_switch: latestSwitch(SWITCH_A, "completed", fidelity(true)) }),
    );
    view.sync();
    expect(channel.switchProgress.get(SWITCH_A)?.status).toBe("resumed");
    expect(view.latestSwitchReceipt()?.observedNativeSessionId).toBe("native-x");

    channel.receiveRoomStateUpdated(
      stateUpdate({ state_version: 4, latest_switch: latestSwitch(SWITCH_B, "aborted", null), driver: { ...DRIVER, driver_revision: 4 } }),
    );
    view.sync();
    expect([...channel.switchProgress.keys()]).toEqual([SWITCH_B]);
    expect(channel.switchProgress.get(SWITCH_B)).toMatchObject({ status: "aborted" });
    expect(channel.latestSwitchReceipt).toBeNull();

    channel.receiveRoomStateUpdated(
      stateUpdate({ state_version: 3, latest_switch: latestSwitch(SWITCH_A, "pending"), driver: DRIVER }),
    );
    view.sync();
    expect(channel.stateVersion).toBe(4);
    expect(view.driver()?.driver_revision).toBe(4);
    expect([...channel.switchProgress.keys()]).toEqual([SWITCH_B]);
    expect(host.pulls).toBe(0);
  });

  it("shows pending/stop_proven latest_switch as initiated and a switch_receipt event does not fabricate projection", () => {
    const host = new Host();
    const channel = new WorkroomChannel(host);
    const view = createWorkroomView(channel, { scheduleFrame: () => undefined });
    channel.connect();
    channel.applyJoinReply({
      ...fixtureSnapshot(1, 1),
      state_version: 2,
      active_turns: [TURN],
      latest_switch: latestSwitch(SWITCH_A, "stop_proven"),
    });
    view.sync();
    expect(channel.switchProgress.get(SWITCH_A)).toMatchObject({ status: "initiated" });

    const event = {
      schema_version: "symmetry.v2.room_event" as const,
      workroom_id: FIXTURE_WORKROOM,
      seq: 2,
      id: "0193ad11-0000-7000-8000-000000000002",
      occurred_at: "2026-12-09T10:00:00Z",
      kind: "switch_receipt" as const,
      author_kind: "system" as const,
      source_run_id: FIXTURE_WRITER_RUN,
      source_turn_id: TURN.turn_id,
      payload: {
        switch_id: SWITCH_A,
        worktree_id: "0193ad10-0000-7000-8000-00000000c001",
        from_run_id: FIXTURE_WRITER_RUN,
        to_agent_profile: "omp",
        stop_proof: {
          run_id: FIXTURE_WRITER_RUN,
          claim_id: "0193ad14-0000-7000-8000-000000000001",
          wait_stopped: true as const,
          os_mechanism: "linux_process_group" as const,
        },
        fidelity: fidelity(true),
      },
    };
    channel.receiveTokenDelta({ ...TURN, chunk_seq: 1, text: "message" });
    expect(channel.streamingBuffers.size).toBe(1);
    channel.receiveFrame(event);
    view.sync();
    expect(channel.streamingBuffers.size).toBe(0);
    expect(channel.switchProgress.get(SWITCH_A)?.status).toBe("initiated");
    expect(channel.latestSwitchReceipt).toBeNull();
  });

  it("keeps a newer diff from a stale state update and clears previews on hidden overflow snapshot replacement", () => {
    const host = new Host();
    const channel = new WorkroomChannel(host);
    const view = createWorkroomView(channel, { scheduleFrame: () => undefined });
    channel.connect();
    channel.applyJoinReply({ ...fixtureSnapshot(1, 1), state_version: 2, active_turns: [TURN] });
    view.sync();
    channel.receiveRoomStateUpdated(
      stateUpdate({
        state_version: 3,
        active_turns: [TURN],
        diff: { head: "c".repeat(40), dirty: true, changed_paths: 3, patch_preview: "+new" },
      }),
    );
    view.sync();
    expect(view.diff()?.changed_paths).toBe(3);
    channel.receiveRoomStateUpdated(stateUpdate({ state_version: 2, diff: { head: "d".repeat(40), dirty: false, changed_paths: 0 } }));
    view.sync();
    expect(view.diff()?.changed_paths).toBe(3);
    expect(view.diff()?.head).toBe("c".repeat(40));

    channel.setHidden(true);
    expect(channel.receiveTokenDelta({ ...TURN, chunk_seq: 1, text: "x".repeat(300_000) })).toBe("overflow");
    expect(channel.needsSnapshotOnVisible).toBe(true);
    channel.setHidden(false);
    view.sync();
    expect(host.pulls).toBe(1);
    expect(view.keys()).toEqual([]);
    expect(view.entries()).toEqual([]);
    channel.applyJoinReply({ ...fixtureSnapshot(2, 2), state_version: 4, latest_switch: latestSwitch(SWITCH_A, "completed", fidelity(null)) });
    view.sync();
    expect(channel.switchProgress.get(SWITCH_A)?.status).toBe("completed");
    expect(view.entries().map((entry) => entry.seq)).toEqual([1, 2]);
  });
});
