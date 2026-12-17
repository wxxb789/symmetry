import { describe, expect, it } from "vitest";
import { SWITCH_PROGRESS_CAP } from "./switch-receipt.ts";
import { WorkroomChannel, turnKey, type ChannelHost } from "./workroom-channel.ts";
import type { JoinSnapshot, RoomEvent, WorktreeDiffProjection } from "./wire-schemas.ts";

function event(seq: number, overrides: Partial<RoomEvent> = {}): RoomEvent {
  return {
    schema_version: "symmetry.v2.room_event",
    workroom_id: "0193ad10-0000-7000-8000-000000000001",
    id: `ev-${String(seq)}`,
    seq,
    kind: "message",
    author_kind: "user",
    payload: { body: `body-${String(seq)}` },
    occurred_at: "2026-12-10T10:00:00Z",
    ...overrides,
  };
}

function snapshot(cutSeq: number, overrides: Partial<JoinSnapshot> = {}): JoinSnapshot {
  const first = Math.max(1, cutSeq - 99);
  return {
    mode: "snapshot",
    cut_seq: cutSeq,
    redaction_version: 0,
    recent_events: Array.from({ length: cutSeq - first + 1 }, (_, i) => event(first + i)),
    finalized_turns: [],
    active_turns: [],
    driver: { driver_user_id: "u1", driver_revision: 1, execution_mode: "interactive", mode_generation: 1 },
    plan: [],
    contract_rev: 1,
    worktree_claim: null,
    gdd_stage: null,
    active_runs: [],
    pending_approvals: [],
    ...overrides,
  };
}

function diff(head: string, changedPaths: number): WorktreeDiffProjection {
  return { branch: "main", head: head.repeat(40), dirty: changedPaths > 0, changed_paths: changedPaths, reported_at: "2026-12-10T10:00:00.000Z" };
}

function liveChannel(overrides: Partial<JoinSnapshot> = {}): { readonly ch: WorkroomChannel; readonly readbacks: string[] } {
  const readbacks: string[] = [];
  const host: ChannelHost = {
    join: () => undefined,
    armGapTimer: () => undefined,
    cancelGapTimer: () => undefined,
    fetchGap: () => undefined,
    fetchSwitch: (switchId) => readbacks.push(switchId),
  };
  const ch = new WorkroomChannel(host);
  ch.connect();
  ch.applyJoinReply(snapshot(10, { projection_version: 10, ...overrides }));
  return { ch, readbacks };
}

const switchReceipt = (seq: number, switchId: string, resumed: boolean | null = true): RoomEvent =>
  event(seq, {
    kind: "switch_receipt",
    author_kind: "system",
    payload: { switch_id: switchId, to_agent_profile: "omp", fidelity: { converted: true, installed: true, loaded: true, resumed, losses: [] } },
  });

const fallbackReceipt = (seq: number, switchId: string): RoomEvent =>
  event(seq, {
    kind: "switch_receipt",
    author_kind: "system",
    payload: {
      switch_id: switchId,
      to_agent_profile: "omo",
      fidelity: { converted: false, installed: false, loaded: false, resumed: null, losses: ["fallback_constructed_context"] },
    },
  });

describe("Goal 0016 Stage 3 Round 5 reducer invariants", () => {
  it("P1-05: a newer switch B in latest_switch cannot mask tracked switch A; A is read back exactly to its terminal state", () => {
    const { ch, readbacks } = liveChannel();
    ch.beginCommand("switch_agent", "cmd-a", { from_run_id: "r1", to_agent_profile: "codex" });
    ch.commandAccepted({ client_msg_id: "cmd-a", status: "accepted", seq: 11, switch_id: "sw-a" });
    expect(ch.switchProgress.get("sw-a")?.status).toBe("initiated");

    // Disconnect; A completes and another tab starts B; A's receipts fall outside the overflow cold join window.
    ch.connectionLost();
    ch.connect();
    ch.applyJoinReply(
      snapshot(400, {
        projection_version: 500,
        latest_switch: { switch_id: "sw-b", from_run_id: "r2", to_agent_profile: "omp", state: "pending" },
      }),
    );
    expect(ch.switchProgress.get("sw-b")?.status).toBe("initiated");
    expect(ch.switchProgress.get("sw-a")?.status).toBe("initiated");
    expect(readbacks).toEqual(["sw-a"]);

    ch.applySwitchReadback({
      switch_id: "sw-a",
      from_run_id: "r1",
      to_agent_profile: "codex",
      state: "completed",
      fidelity: { converted: true, installed: true, loaded: true, resumed: true, observed_native_session_id: "native-a", losses: [] },
    });
    expect(ch.switchProgress.get("sw-a")).toMatchObject({ status: "resumed", receipt: { observedNativeSessionId: "native-a" } });
    // The tracked switch's readback is not the room's latest receipt.
    expect(ch.latestSwitchReceipt).toBeNull();

    // A stale `pending` readback never regresses the terminal outcome, and a resolved switch is not read back again.
    ch.applySwitchReadback({ switch_id: "sw-a", state: "pending" });
    expect(ch.switchProgress.get("sw-a")?.status).toBe("resumed");
    ch.connectionLost();
    ch.connect();
    ch.applyJoinReply(snapshot(400, { projection_version: 501 }));
    expect(readbacks).toEqual(["sw-a"]);
  });

  it("P1-05: a replayed same-id retry receipt reads the switch back instead of assuming it is still initiated", () => {
    const { ch, readbacks } = liveChannel();
    ch.beginCommand("switch_agent", "cmd-c", { from_run_id: "r1", to_agent_profile: "codex" });
    ch.commandTimedOut("cmd-c");
    ch.beginCommand("switch_agent", "cmd-c");
    ch.commandAccepted({ client_msg_id: "cmd-c", status: "accepted", seq: 5, switch_id: "sw-c", replayed: true });
    expect(readbacks).toEqual(["sw-c"]);
    ch.applySwitchReadback({ switch_id: "sw-c", state: "aborted", error: "stop_timeout" });
    expect(ch.switchProgress.get("sw-c")).toMatchObject({ status: "aborted", error: "stop_timeout" });
  });

  it("P2-02: a late run:turn_started older than the empty-active join baseline does not reopen the turn", () => {
    const { ch } = liveChannel({ projection_version: 51 });
    ch.receiveTurnStarted({ run_id: "r1", turn_id: "t-old", projection_version: 50 });
    expect(ch.activeTurns.has("r1:t-old")).toBe(false);

    // Buffered during a join whose snapshot (v61) is newer than the start (v60).
    ch.connectionLost();
    ch.connect();
    ch.receiveTurnStarted({ run_id: "r1", turn_id: "t-buffered", projection_version: 60 });
    ch.applyJoinReply(snapshot(10, { projection_version: 61 }));
    expect(ch.activeTurns.has("r1:t-buffered")).toBe(false);

    ch.receiveTurnStarted({ run_id: "r1", turn_id: "t-new", projection_version: 62 });
    expect(ch.activeTurns.has("r1:t-new")).toBe(true);
  });

  it("P2-02: an older room:state_updated with diff null cannot erase a newer live Diff, nor can a join snapshot replace a newer pre-ACK Diff", () => {
    const { ch } = liveChannel({ projection_version: 10, diff: diff("a", 1) });
    ch.receiveDiffUpdated(diff("b", 3), 60);
    ch.receiveRoomStateUpdated({ projection_version: 55, cut_seq: 10, diff: null });
    expect(ch.diff?.head).toBe("b".repeat(40));
    ch.receiveDiffUpdated(diff("c", 9), 58);
    expect(ch.diff?.head).toBe("b".repeat(40));
    ch.receiveRoomStateUpdated({ projection_version: 61, cut_seq: 10, diff: null });
    expect(ch.diff).toBeNull();

    // A live Diff that arrives before the join ACK outranks the older snapshot Diff.
    ch.connectionLost();
    ch.connect();
    ch.receiveDiffUpdated(diff("d", 2), 70);
    ch.applyJoinReply(snapshot(10, { projection_version: 65, diff: diff("e", 5) }));
    expect(ch.diff?.head).toBe("d".repeat(40));
    ch.receiveRoomStateUpdated({ projection_version: 69, cut_seq: 10, diff: null });
    expect(ch.diff?.head).toBe("d".repeat(40));
  });

  it("R4-P3-01: resolved local switches age out under the cap while unresolved and displayed ones stay", () => {
    const { ch } = liveChannel();
    ch.beginCommand("switch_agent", "cmd-pending", { from_run_id: "r1", to_agent_profile: "codex" });
    ch.commandAccepted({ client_msg_id: "cmd-pending", status: "accepted", seq: 11, switch_id: "sw-pending" });
    for (let i = 0, seq = 11; i < 18; i += 1, seq += 1) {
      const id = `sw-local-${String(i)}`;
      ch.beginCommand("switch_agent", `cmd-${String(i)}`, { from_run_id: "r1", to_agent_profile: "omp" });
      ch.commandAccepted({ client_msg_id: `cmd-${String(i)}`, status: "accepted", seq, switch_id: id });
      ch.receiveFrame(switchReceipt(seq, id));
    }
    expect(ch.switchProgress.size).toBeLessThanOrEqual(SWITCH_PROGRESS_CAP);
    expect(ch.switchProgress.get("sw-pending")?.status).toBe("initiated");
    expect(ch.switchProgress.get("sw-local-17")?.status).toBe("resumed");
    expect(ch.switchProgress.has("sw-local-0")).toBe(false);
  });

  it("P1-05: a completed switch whose native resume is still pending is read back after a cold join and gains its resume proof", () => {
    const { ch, readbacks } = liveChannel();
    ch.beginCommand("switch_agent", "cmd-a", { from_run_id: "r1", to_agent_profile: "omp" });
    ch.commandAccepted({ client_msg_id: "cmd-a", status: "accepted", seq: 11, switch_id: "sw-a" });
    ch.receiveFrame(switchReceipt(11, "sw-a", null));
    expect(ch.switchProgress.get("sw-a")).toMatchObject({ status: "completed", receipt: { resumed: "pending" } });

    // Disconnect; A verifies its first turn while B becomes latest_switch and A's receipts leave the window.
    ch.connectionLost();
    ch.connect();
    ch.applyJoinReply(
      snapshot(400, { projection_version: 500, latest_switch: { switch_id: "sw-b", from_run_id: "r2", to_agent_profile: "codex", state: "pending" } }),
    );
    expect(readbacks).toEqual(["sw-a"]);
    ch.applySwitchReadback({
      switch_id: "sw-a",
      from_run_id: "r1",
      to_agent_profile: "omp",
      state: "completed",
      fidelity: { converted: true, installed: true, loaded: true, resumed: true, observed_native_session_id: "native-a", losses: [] },
    });
    expect(ch.switchProgress.get("sw-a")).toMatchObject({ status: "resumed", receipt: { resumed: "yes", observedNativeSessionId: "native-a" } });
    expect(ch.pendingSwitchIds.size).toBe(0);
  });

  it("R4-P3-01: 40 settled local switches stay bounded and a later join reads none of them back", () => {
    const { ch, readbacks } = liveChannel();
    for (let i = 0, seq = 11; i < 40; i += 1, seq += 1) {
      const id = `sw-settled-${String(i)}`;
      ch.beginCommand("switch_agent", `cmd-${String(i)}`, { from_run_id: "r1", to_agent_profile: "omp" });
      ch.commandAccepted({ client_msg_id: `cmd-${String(i)}`, status: "accepted", seq, switch_id: id });
      ch.receiveFrame(switchReceipt(seq, id, i % 2 === 0));
    }
    expect(ch.switchProgress.size).toBeLessThanOrEqual(SWITCH_PROGRESS_CAP);
    expect(ch.pendingSwitchIds.size).toBe(0);
    ch.connectionLost();
    ch.connect();
    ch.applyJoinReply(snapshot(400, { projection_version: 500 }));
    expect(readbacks).toEqual([]);
  });

  it("R7-P2-01: 40 completed Constructed Context fallbacks are terminal, stay bounded, and are never read back", () => {
    const { ch, readbacks } = liveChannel();
    for (let i = 0, seq = 11; i < 40; i += 1, seq += 1) {
      const id = `sw-fallback-${String(i)}`;
      ch.beginCommand("switch_agent", `cmd-${String(i)}`, { from_run_id: "r1", to_agent_profile: "omo" });
      ch.commandAccepted({ client_msg_id: `cmd-${String(i)}`, status: "accepted", seq, switch_id: id });
      ch.receiveFrame(fallbackReceipt(seq, id));
    }
    expect(ch.switchProgress.size).toBeLessThanOrEqual(SWITCH_PROGRESS_CAP);
    expect(ch.pendingSwitchIds.size).toBe(0);
    // The displayed fallback keeps its unresolved resume stage rather than a fabricated boolean.
    expect(ch.switchProgress.get("sw-fallback-39")).toMatchObject({
      status: "completed",
      receipt: { converted: "no", installed: "no", loaded: "no", resumed: "pending", losses: ["fallback_constructed_context"] },
    });
    for (let join = 0; join < 3; join += 1) {
      ch.connectionLost();
      ch.connect();
      ch.applyJoinReply(snapshot(400, { projection_version: 500 + join }));
    }
    expect(readbacks).toEqual([]);
  });

  it("F4: recovers from a visible gap when a new incarnation resets while the tab is hidden", () => {
    const ref = { run_id: "0193ad10-0000-7000-8000-0000000000f6", turn_id: "t-f4-hidden-reset" };
    const { ch } = liveChannel({ active_turns: [ref] });
    const key = turnKey(ref.run_id, ref.turn_id);
    expect(ch.receiveTokenDelta({ ...ref, chunk_seq: 1, text: "v1-1 ", producer_incarnation: 1, reset: true })).toBe("applied");
    expect(ch.receiveTokenDelta({ ...ref, chunk_seq: 3, text: "gap", producer_incarnation: 1 })).toBe("gap");
    expect(ch.streamingBuffers.get(key)?.incomplete).toBe(true);

    ch.setHidden(true);
    expect(ch.receiveTokenDelta({ ...ref, chunk_seq: 1, text: "v2-1 ", producer_incarnation: 2, reset: true })).toBe("coalesced");
    expect(ch.receiveTokenDelta({ ...ref, chunk_seq: 2, text: "v2-2", producer_incarnation: 2 })).toBe("coalesced");
    const revBeforeShow = ch.revision;
    ch.setHidden(false);
    expect(ch.streamingBuffers.get(key)?.text).toBe("v2-1 v2-2");
    expect(ch.streamingBuffers.get(key)?.incomplete).toBe(false);
    expect(ch.revision).toBeGreaterThan(revBeforeShow);
  });
});
