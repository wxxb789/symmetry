import { describe, expect, it } from "vitest";
import { SWITCH_PROGRESS_CAP } from "./switch-receipt.ts";
import { WorkroomChannel, type ChannelHost } from "./workroom-channel.ts";
import { createWorkroomView } from "./workroom-store.ts";
import type { JoinDelta, JoinSnapshot, RoomEvent } from "./wire-schemas.ts";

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

function liveChannel(cutSeq = 5, overrides: Partial<JoinSnapshot> = {}): WorkroomChannel {
  const host: ChannelHost = {
    join: () => undefined,
    armGapTimer: () => undefined,
    cancelGapTimer: () => undefined,
    fetchGap: () => undefined,
    fetchSwitch: () => undefined,
  };
  const ch = new WorkroomChannel(host);
  ch.connect();
  ch.applyJoinReply({
    mode: "snapshot",
    cut_seq: cutSeq,
    redaction_version: 0,
    recent_events: Array.from({ length: cutSeq }, (_, i) => event(i + 1)),
    finalized_turns: [],
    active_turns: [],
    driver: { driver_user_id: "u1", driver_revision: 1, execution_mode: "interactive", mode_generation: 1 },
    plan: [{ item_key: "p1", title: "Initial", state: "pending", ordinal: 1 }],
    contract_rev: 1,
    worktree_claim: { owner_run_id: "run-old", lock_version: 1 },
    gdd_stage: null,
    active_runs: [],
    pending_approvals: [],
    projection_version: 500,
    ...overrides,
  });
  return ch;
}

describe("Goal 0016 Stage 3 Round 4 reducer & store invariants", () => {
  it("P1-05: Control restart with lower counter on warm delta reconnect resets baseline and updates worktreeClaim", () => {
    const ch = liveChannel(5, { projection_version: 9_000, worktree_claim: { owner_run_id: "run-before-restart", lock_version: 2 } });
    expect(ch.projectionVersion).toBe(9_000);

    // Control restarts -> lower projection_version on warm delta reconnect with empty events
    ch.connectionLost();
    ch.connect();
    const warmDelta: JoinDelta = {
      mode: "delta",
      cut_seq: 5,
      redaction_version: 0,
      active_turns: [],
      events: [],
      projection: {
        projection_version: 3,
        worktree_claim: { owner_run_id: "run-after-restart", lock_version: 3 },
        active_runs: [{ run_id: "run-after-restart", access_mode: "writer", state: "running" }],
        gdd_stage: null,
        plan: [],
        pending_approvals: [],
      },
    };
    ch.applyJoinReply(warmDelta);
    expect(ch.projectionVersion).toBe(3);
    expect((ch.worktreeClaim as { owner_run_id?: string } | null)?.owner_run_id).toBe("run-after-restart");

    // Subsequent live room:state_updated after restart (version 4 < pre-restart 9_000) MUST be accepted!
    ch.receiveRoomStateUpdated({
      projection_version: 4,
      cut_seq: 5,
      worktree_claim: { owner_run_id: "run-live-post-restart", lock_version: 4 },
    });
    expect(ch.projectionVersion).toBe(4);
    expect((ch.worktreeClaim as { owner_run_id?: string } | null)?.owner_run_id).toBe("run-live-post-restart");
  });

  it("P2-02: delayed cut_seq 7 room:state_updated arriving after seq 8 Plan & approval events does NOT undo them", () => {
    const ch = liveChannel(7, { projection_version: 10 });
    // Seq 8 updates Plan and opens approval a-new
    ch.receiveFrame(
      event(8, {
        kind: "plan_updated",
        author_kind: "agent",
        payload: { items: [{ item_key: "p-seq8", title: "Seq 8 Plan", state: "in_progress" }] },
      }),
    );
    ch.receiveFrame(
      event(9, {
        kind: "approval_state",
        author_kind: "system",
        payload: { approval_request_id: "ap-seq9", run_id: "r1", turn_id: "t1", status: "pending", tool: "bash" },
      }),
    );
    expect(ch.contiguousSeq).toBe(9);

    // Delayed room:state_updated from cut_seq: 7 arrives with higher projection_version (11)
    ch.receiveRoomStateUpdated({
      projection_version: 11,
      cut_seq: 7,
      plan: [{ item_key: "p-stale-7", title: "Stale Cut 7 Plan", state: "pending" }],
      pending_approvals: [],
      worktree_claim: { owner_run_id: "run-updated", lock_version: 5 },
    });
    // Claim updates, but seq-8 Plan and seq-9 approval are NOT undone by stale cut_seq 7!
    expect((ch.worktreeClaim as { owner_run_id?: string } | null)?.owner_run_id).toBe("run-updated");
    expect(JSON.stringify(ch.plan)).toContain("Seq 8 Plan");
    expect(ch.pendingApprovals.map((a) => a.approval_id)).toEqual(["ap-seq9"]);
  });

  it("P2-02: stale room:state_updated does NOT erase a turn announced by run:turn_started or overwrite a newer diff", () => {
    const ch = liveChannel(5, { projection_version: 20 });
    ch.receiveTurnStarted({ run_id: "r1", turn_id: "t-live", projection_version: 25 });
    expect(ch.activeTurns.has("r1:t-live")).toBe(true);

    // Older projection_version (24 <= 25) omits r1:t-live -> MUST NOT erase it!
    ch.receiveRoomStateUpdated({
      projection_version: 24,
      cut_seq: 5,
      active_turns: [],
    });
    expect(ch.activeTurns.has("r1:t-live")).toBe(true);

    // Newer projection_version (26 > 25) confirms absence -> reconciles cleanly
    ch.receiveRoomStateUpdated({
      projection_version: 26,
      cut_seq: 5,
      active_turns: [],
    });
    expect(ch.activeTurns.has("r1:t-live")).toBe(false);

    // Diff fencing by projection_version: the live Diff (28) outranks the older full state (27)
    ch.receiveDiffUpdated(
      {
        branch: "main",
        head: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
        dirty: true,
        changed_paths: 4,
        reported_at: "2026-12-10T10:05:00.000Z",
      },
      28,
    );
    ch.receiveRoomStateUpdated({
      projection_version: 27,
      cut_seq: 5,
      diff: {
        branch: "main",
        head: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
        dirty: false,
        changed_paths: 0,
        reported_at: "2026-12-10T10:01:00.000Z",
      },
    });
    expect(ch.diff?.changed_paths).toBe(4);
    expect(ch.diff?.head).toBe("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa");
  });

  it("P1-05: switch completing >100 events before cold snapshot is reconciled via durable latest_switch", () => {
    const ch = liveChannel(10, { projection_version: 10 });
    ch.beginCommand("switch_agent", "cmd-sw-old", { from_run_id: "r1", to_agent_profile: "codex" });
    ch.commandAccepted({ client_msg_id: "cmd-sw-old", status: "accepted", seq: 11, switch_id: "sw-beyond-100" });
    expect(ch.switchProgress.get("sw-beyond-100")?.status).toBe("initiated");

    // Client disconnects; >150 events pass (so sw-beyond-100's receipt is outside recent_events!)
    ch.connectionLost();
    ch.connect();
    ch.applyJoinReply({
      mode: "snapshot",
      cut_seq: 250,
      redaction_version: 0,
      recent_events: Array.from({ length: 100 }, (_, i) => event(151 + i)),
      finalized_turns: [],
      active_turns: [],
      driver: { driver_user_id: "u1", driver_revision: 1, execution_mode: "interactive", mode_generation: 1 },
      plan: [],
      contract_rev: 1,
      worktree_claim: { owner_run_id: "r2", lock_version: 9 },
      gdd_stage: null,
      active_runs: [],
      pending_approvals: [],
      projection_version: 300,
      latest_switch: {
        switch_id: "sw-beyond-100",
        from_run_id: "r1",
        to_agent_profile: "codex",
        state: "completed",
        fidelity: { converted: true, installed: true, loaded: true, resumed: true, observed_native_session_id: "native-99", losses: [] },
        error: null,
        updated_at: "2026-12-10T10:12:00Z",
      },
    });
    expect(ch.switchProgress.get("sw-beyond-100")).toMatchObject({
      switchId: "sw-beyond-100",
      status: "resumed",
    });
    expect(ch.latestSwitchReceipt?.observedNativeSessionId).toBe("native-99");
  });

  it("R4-P3-01: bounds switchProgress map while preserving local commands and avoids store churn on unrelated events", () => {
    const ch = liveChannel(1, { projection_version: 1 });
    const view = createWorkroomView(ch, { scheduleFrame: () => undefined });
    view.sync();

    ch.beginCommand("switch_agent", "cmd-local", { from_run_id: "r1", to_agent_profile: "codex" });
    ch.commandAccepted({ client_msg_id: "cmd-local", status: "accepted", seq: 2, switch_id: "sw-protected" });
    view.sync();

    // Emit 30 unrelated room switches -> map stays bounded (cap + protected) and retains sw-protected
    for (let i = 0; i < 30; i += 1) {
      ch.receiveFrame(
        event(2 + i, {
          kind: "switch_receipt",
          author_kind: "system",
          payload: {
            switch_id: `sw-bg-${String(i)}`,
            to_agent_profile: "omp",
            fidelity: { converted: true, installed: true, loaded: true, resumed: true, losses: [] },
          },
        }),
      );
    }
    view.sync();
    expect(ch.switchProgress.size).toBeLessThanOrEqual(SWITCH_PROGRESS_CAP);
    expect(ch.switchProgress.has("sw-protected")).toBe(true);

    // Unrelated chat message MUST NOT allocate a new switchProgress Map reference in the store!
    const mapBefore = view.switchProgress();
    ch.receiveFrame(event(32, { kind: "message", payload: { body: "unrelated message" } }));
    view.sync();
    expect(view.switchProgress()).toBe(mapBefore);
  });
});
