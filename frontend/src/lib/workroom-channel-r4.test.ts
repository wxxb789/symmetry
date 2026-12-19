import { describe, expect, it } from "vitest";
import { createWorkroomView } from "./workroom-store.ts";
import { WorkroomChannel, type ChannelHost, turnKey } from "./workroom-channel.ts";
import { FIXTURE_WORKROOM, FIXTURE_WRITER_RUN, fixtureEvent, fixtureSnapshot } from "../workroom/fixture-data.ts";
import type { DriverState, RoomStateUpdated } from "./wire-schemas.ts";

const TURN = { run_id: FIXTURE_WRITER_RUN, turn_id: "turn-live" };

class Host implements ChannelHost {
  pulls = 0;
  joins: { afterSeq: number; redactionVersion: number }[] = [];
  join(afterSeq: number, redactionVersion: number): void {
    this.joins.push({ afterSeq, redactionVersion });
  }
  pullSnapshot(): void {
    this.pulls += 1;
  }
}

function stateUpdate(overrides: Partial<RoomStateUpdated> = {}): RoomStateUpdated {
  return {
    workroom_id: FIXTURE_WORKROOM,
    room_seq: 2,
    state_version: 2,
    redaction_version: 0,
    driver: { driver_user_id: "0193ad10-0000-7000-8000-0000000000b2", driver_revision: 4, execution_mode: "gdd", mode_generation: 2 },
    worktree_claim: null,
    active_runs: [],
    active_turns: [],
    gdd_stage: { stage: "build", state: "running", mode_generation: 2, subject_commit_oid: "a".repeat(40) },
    plan: [{ item_key: "k1", title: "Ship projection", state: "in_progress", ordinal: 0 }],
    diff: { branch: "feat/projection", head: "b".repeat(40), dirty: true, changed_paths: 1, patch_preview: "+projection" },
    pending_approvals: [],
    latest_switch: null,
    ...overrides,
  };
}

describe("WorkroomView projection store", () => {
  it("projects timeline, streaming text, and typed inspector panels from one channel", () => {
    const host = new Host();
    const channel = new WorkroomChannel(host);
    const view = createWorkroomView(channel, { scheduleFrame: () => undefined });
    channel.connect();
    channel.applyJoinReply(fixtureSnapshot(2, 2, 1, [TURN]));
    view.sync();

    expect(view.entries().map((entry) => entry.seq)).toEqual([1, 2]);
    expect(view.driver()?.execution_mode).toBe("interactive");
    expect(view.plan().length).toBeGreaterThan(0);
    expect(view.worktreeClaim()?.owner_run_id).toBe(FIXTURE_WRITER_RUN);
    expect(view.diff()?.dirty).toBe(true);
    expect(view.activeRuns()).toHaveLength(1);
    expect(view.pendingApprovals()).toEqual([]);
    expect(view.activeTurnCount()).toBe(1);

    const nextEvent = fixtureEvent(3);
    channel.receiveFrame(nextEvent);
    view.sync();
    expect(view.keys()).toContain(nextEvent.id);
    expect(view.row(nextEvent.id)).toMatchObject({ kind: "event", seq: 3 });
    expect(view.entries().at(-1)?.seq).toBe(3);

    const chunk = { ...TURN, chunk_seq: 1, text: "Hello " };
    expect(channel.receiveTokenDelta(chunk)).toBe("applied");
    view.sync();
    view.flushStreams();
    const key = turnKey(TURN.run_id, TURN.turn_id);
    expect(view.keys()).toContain(`stream:${key}`);
    expect(view.row(`stream:${key}`)).toMatchObject({ kind: "stream", runId: TURN.run_id, turnId: TURN.turn_id });
    expect(view.streamText[key]).toBe("Hello ");

    channel.receiveRoomStateUpdated(stateUpdate({ state_version: 2, active_turns: [TURN], plan: stateUpdate().plan }));
    view.sync();
    expect(view.driver()).toMatchObject({ driver_revision: 4, execution_mode: "gdd", mode_generation: 2 });
    expect(view.gddStage()).toMatchObject({ stage: "build", state: "running" });
    expect(view.plan()).toEqual([{ item_key: "k1", title: "Ship projection", state: "in_progress", ordinal: 0 }]);
    expect(view.diff()).toMatchObject({ branch: "feat/projection", dirty: true });
    expect(view.plan()).not.toBeNull();

    channel.receiveTurnEnded(TURN);
    view.sync();
    expect(view.keys()).not.toContain(`stream:${key}`);
    expect(view.streamText[key]).toBeUndefined();
    expect(view.activeTurnCount()).toBe(0);
  });

  it("clears the rendered view immediately on gap resnapshot and replaces it from the new snapshot", () => {
    const host = new Host();
    const channel = new WorkroomChannel(host);
    const view = createWorkroomView(channel, { scheduleFrame: () => undefined });
    channel.connect();
    channel.applyJoinReply(fixtureSnapshot(2, 2, 1, [TURN]));
    view.sync();
    channel.receiveTokenDelta({ ...TURN, chunk_seq: 1, text: "draft" });
    view.sync();
    view.flushStreams();
    expect(view.keys().length).toBeGreaterThan(0);

    const gap = fixtureEvent(10);
    channel.receiveFrame(gap);
    view.sync();
    expect(host.pulls).toBe(1);
    expect(channel.phase).toBe("joining");
    expect(view.keys()).toEqual([]);
    expect(view.entries()).toEqual([]);
    expect(view.streamText[turnKey(TURN.run_id, TURN.turn_id)]).toBeUndefined();
    expect(view.row(gap.id)).toBeUndefined();

    const replacement = fixtureSnapshot(10, 4, 1, []);
    channel.applyJoinReply(replacement);
    view.sync();
    expect(view.entries().map((entry) => entry.seq)).toEqual([7, 8, 9, 10]);
    expect(view.activeTurnCount()).toBe(0);
  });

  it("keeps authoritative empty active_runs/pending_approvals distinct from not-yet-loaded", () => {
    const host = new Host();
    const channel = new WorkroomChannel(host);
    const view = createWorkroomView(channel, { scheduleFrame: () => undefined });
    expect(view.activeRuns()).toBeUndefined();
    expect(view.pendingApprovals()).toBeUndefined();
    channel.connect();
    const snap = fixtureSnapshot(1, 1);
    channel.applyJoinReply({ ...snap, active_runs: [], pending_approvals: [] });
    view.sync();
    expect(view.activeRuns()).toEqual([]);
    expect(view.pendingApprovals()).toEqual([]);

    const update: RoomStateUpdated = stateUpdate({ active_runs: [] });
    const driver: DriverState = { driver_user_id: "0193ad10-0000-7000-8000-0000000000b2", driver_revision: 4, execution_mode: "gdd", mode_generation: 2 };
    channel.receiveRoomStateUpdated({ ...update, driver, state_version: 3 });
    view.sync();
    expect(view.driver()).toEqual(driver);
  });
});
