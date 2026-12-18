import { describe, expect, it } from "vitest";
import { WorkroomChannel, type ChannelHost } from "./workroom-channel.ts";
import type {
  DriverState,
  JoinDelta,
  JoinSnapshot,
  LatestSwitchProjection,
  PlanItem,
  RoomEvent,
  RoomProjection,
  RoomStateUpdated,
  SequencedFrame,
  TokenDelta,
  WorktreeDiffProjection,
} from "./wire-schemas.ts";

const WORKROOM = "0193ad10-0000-7000-8000-0000000000aa";
const USER = "0193ad10-0000-7000-8000-000000000001";
const USER2 = "0193ad10-0000-7000-8000-000000000002";
const RUN_A = "0193ad12-0000-7000-8000-0000000000a1";
const RUN_B = "0193ad12-0000-7000-8000-0000000000b2";
const TURN_A = { run_id: RUN_A, turn_id: "turn-a" };
const TURN_B = { run_id: RUN_B, turn_id: "turn-b" };
const SWITCH = "0193ad13-0000-7000-8000-000000000001";
const AT = "2026-12-10T10:00:00Z";

const eid = (seq: number): string => `0193ad11-0000-7000-8000-${String(seq).padStart(12, "0")}`;
const planItem = (item_key: string, state: PlanItem["state"], ordinal = 0): PlanItem => ({ item_key, title: `Step ${item_key}`, state, ordinal });
const DRIVER: DriverState = { driver_user_id: USER, driver_revision: 1, execution_mode: "interactive", mode_generation: 1 };

function messageEvent(seq: number, opts: { body?: string; agent?: { runId?: string; turnId?: string; profile?: string }; clientMsgId?: string } = {}): RoomEvent {
  const base = {
    schema_version: "symmetry.v2.room_event" as const,
    workroom_id: WORKROOM,
    seq,
    id: eid(seq),
    occurred_at: AT,
    ...(opts.clientMsgId === undefined ? {} : { client_msg_id: opts.clientMsgId }),
    kind: "message" as const,
    payload: { body: opts.body ?? `body ${String(seq)}` },
  };
  if (opts.agent !== undefined) {
    return {
      ...base,
      author_kind: "agent",
      author_agent_profile: opts.agent.profile ?? "codex",
      ...(opts.agent.runId === undefined ? {} : { source_run_id: opts.agent.runId }),
      ...(opts.agent.turnId === undefined ? {} : { source_turn_id: opts.agent.turnId }),
    };
  }
  return { ...base, author_kind: "user", author_user_id: USER };
}

function redactionEvent(seq: number, targetId: string, targetSeq: number, version: number): RoomEvent {
  return {
    schema_version: "symmetry.v2.room_event",
    workroom_id: WORKROOM,
    seq,
    id: eid(seq),
    kind: "redaction_applied",
    author_kind: "system",
    occurred_at: AT,
    payload: { target_event_id: targetId, target_seq: targetSeq, redaction_version: version },
  };
}

function tombstone(seq: number, redactedId: string): SequencedFrame {
  return { seq, id: eid(seq), kind: "quarantined_tombstone", redacted_event_id: redactedId, occurred_at: AT };
}

function planEvent(seq: number, items: readonly PlanItem[]): RoomEvent {
  const first = items[0];
  return {
    schema_version: "symmetry.v2.room_event",
    workroom_id: WORKROOM,
    seq,
    id: eid(seq),
    kind: "plan_updated",
    author_kind: "agent",
    author_agent_profile: "codex",
    occurred_at: AT,
    payload: { items: [...items], updated_item_key: first?.item_key ?? "k1", state: first?.state ?? "pending" },
  };
}

function approvalEvent(seq: number, approvalId: string, status: "pending" | "approved" | "rejected" | "expired"): RoomEvent {
  return {
    schema_version: "symmetry.v2.room_event",
    workroom_id: WORKROOM,
    seq,
    id: eid(seq),
    kind: "approval_state",
    author_kind: "system",
    occurred_at: AT,
    payload: {
      approval_request_id: approvalId,
      status,
      run_id: RUN_A,
      turn_id: TURN_A.turn_id,
      ...(status === "pending" ? { tool_name: "bash", command: "ls" } : {}),
    },
  };
}

function driverEvent(seq: number, next: Partial<{ user: string; revision: number; modeGeneration: number; mode: DriverState["execution_mode"] }>): RoomEvent {
  return {
    schema_version: "symmetry.v2.room_event",
    workroom_id: WORKROOM,
    seq,
    id: eid(seq),
    kind: "driver_changed",
    author_kind: "system",
    occurred_at: AT,
    payload: {
      previous_driver_user_id: USER,
      driver_user_id: next.user ?? USER2,
      driver_revision: next.revision ?? 2,
      mode_generation: next.modeGeneration ?? 1,
      ...(next.mode === undefined ? {} : { execution_mode: next.mode }),
      reason: "takeover",
    },
  };
}

function projection(overrides: Partial<RoomProjection> = {}): RoomProjection {
  return {
    state_version: 1,
    driver: DRIVER,
    worktree_claim: null,
    active_runs: [],
    gdd_stage: null,
    plan: [],
    diff: null,
    pending_approvals: [],
    latest_switch: null,
    ...overrides,
  };
}

function snapshot(roomSeq: number, overrides: Partial<JoinSnapshot> = {}): JoinSnapshot {
  return {
    mode: "snapshot",
    room_seq: roomSeq,
    state_version: 1,
    redaction_version: 0,
    active_turns: [],
    driver: DRIVER,
    worktree_claim: null,
    contract_revision: null,
    plan: [],
    gdd_stage: null,
    active_runs: [],
    pending_approvals: [],
    diff: null,
    artifacts: [],
    recent_events: [],
    finalized_turns: [],
    latest_switch: null,
    ...overrides,
  };
}

function delta(roomSeq: number, overrides: Partial<JoinDelta> = {}): JoinDelta {
  const stateVersion = overrides.state_version ?? 1;
  return {
    mode: "delta",
    room_seq: roomSeq,
    state_version: stateVersion,
    redaction_version: 0,
    active_turns: [],
    events: [],
    projection: projection({ state_version: stateVersion }),
    ...overrides,
  };
}

function stateUpdate(overrides: Partial<RoomStateUpdated> = {}): RoomStateUpdated {
  const stateVersion = overrides.state_version ?? 2;
  return {
    workroom_id: WORKROOM,
    room_seq: 0,
    state_version: stateVersion,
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

class FakeHost implements ChannelHost {
  readonly joins: { afterSeq: number; redactionVersion: number }[] = [];
  snapshots = 0;
  join(afterSeq: number, redactionVersion: number): void {
    this.joins.push({ afterSeq, redactionVersion });
  }
  pullSnapshot(): void {
    this.snapshots += 1;
  }
}

function open(initial: JoinSnapshot = snapshot(0), host = new FakeHost()): { ch: WorkroomChannel; host: FakeHost } {
  const ch = new WorkroomChannel(host);
  ch.connect();
  ch.applyJoinReply(initial);
  return { ch, host };
}

const token = (turn: typeof TURN_A, chunk_seq: number, text: string, extra: Partial<TokenDelta> = {}): TokenDelta => ({ ...turn, chunk_seq, text, ...extra });

describe("WorkroomChannel single watermark", () => {
  it("applies contiguous events, drops duplicates, and replaces the view once on a gap without out-of-order apply", () => {
    const { ch, host } = open();
    ch.receiveFrame(messageEvent(1));
    ch.receiveFrame(messageEvent(2));
    expect(ch.roomSeq).toBe(2);
    expect(ch.entries.map((e) => e.seq)).toEqual([1, 2]);

    ch.receiveFrame(messageEvent(2));
    expect(ch.roomSeq).toBe(2);
    expect(ch.entries).toHaveLength(2);

    ch.receiveFrame(messageEvent(4));
    expect(host.snapshots).toBe(1);
    expect(ch.phase).toBe("joining");
    expect(ch.roomSeq).toBe(2);
    expect(ch.entries).toEqual([]);

    // A burst of frames while the replacement is in flight is buffered and coalesced.
    ch.receiveFrame(messageEvent(5));
    ch.receiveFrame(messageEvent(6));
    ch.receiveUndecodableFrame();
    expect(host.snapshots).toBe(1);
    expect(ch.roomSeq).toBe(2);

    ch.applyJoinReply(
      snapshot(4, {
        recent_events: [messageEvent(1), messageEvent(2), messageEvent(3), messageEvent(4)],
      }),
    );
    expect(ch.phase).toBe("live");
    expect(host.snapshots).toBe(1);
    expect(ch.roomSeq).toBe(6);
    expect(ch.entries.map((e) => e.seq)).toEqual([1, 2, 3, 4, 5, 6]);
  });

  it("requests one replacement for an undecodable frame and coalesces concurrent requests", () => {
    const { ch, host } = open();
    ch.receiveUndecodableFrame();
    expect(host.snapshots).toBe(1);
    expect(ch.phase).toBe("joining");
    ch.receiveUndecodableFrame();
    ch.receiveFrame(messageEvent(1));
    expect(host.snapshots).toBe(1);
    expect(ch.roomSeq).toBe(0);
    ch.applyJoinReply(snapshot(1, { recent_events: [messageEvent(1)] }));
    expect(ch.phase).toBe("live");
    expect(ch.roomSeq).toBe(1);
  });

  it("defers a replacement requested during join until the join reply lands", () => {
    const host = new FakeHost();
    const ch = new WorkroomChannel(host);
    ch.connect();
    ch.receiveUndecodableFrame();
    expect(host.snapshots).toBe(0);
    expect(host.joins).toEqual([{ afterSeq: 0, redactionVersion: 0 }]);
    ch.applyJoinReply(snapshot(2));
    expect(host.snapshots).toBe(1);
    expect(ch.phase).toBe("joining");
    ch.applyJoinReply(snapshot(3));
    expect(ch.phase).toBe("live");
    expect(ch.roomSeq).toBe(3);
  });

  it("requests after_seq 0 on reconnect after a failed snapshot pull and recovers the full timeline", () => {
    const { ch, host } = open(snapshot(3, { recent_events: [messageEvent(1), messageEvent(2), messageEvent(3)] }));
    ch.receiveFrame(messageEvent(5));
    expect(host.snapshots).toBe(1);
    expect(ch.phase).toBe("joining");
    expect(ch.needsSnapshot).toBe(true);
    expect(ch.entries).toEqual([]);

    // The pull never replies and the transport drops; reconnect must force a full snapshot.
    ch.connectionLost();
    expect(ch.phase).toBe("idle");
    ch.connect();
    expect(host.joins.at(-1)).toEqual({ afterSeq: 0, redactionVersion: 0 });

    ch.applyJoinReply(
      snapshot(5, { recent_events: [messageEvent(1), messageEvent(2), messageEvent(3), messageEvent(4), messageEvent(5)] }),
    );
    expect(ch.phase).toBe("live");
    expect(ch.needsSnapshot).toBe(false);
    expect(ch.roomSeq).toBe(5);
    expect(ch.entries.map((entry) => entry.seq)).toEqual([1, 2, 3, 4, 5]);
  });
});

describe("WorkroomChannel redaction and snapshot safety", () => {
  it("evicts a live redacted payload into a tombstone and advances the redaction watermark", () => {
    const target = messageEvent(2, { body: "SECRET-BODY" });
    const { ch, host } = open(snapshot(3, { recent_events: [messageEvent(1), target, messageEvent(3)] }));
    expect(JSON.stringify(ch.entries)).toContain("SECRET-BODY");

    ch.receiveFrame(redactionEvent(4, target.id, 2, 1));
    expect(host.snapshots).toBe(0);
    expect(ch.roomSeq).toBe(4);
    expect(ch.redactionVersion).toBe(1);
    expect(JSON.stringify(ch.entries)).not.toContain("SECRET-BODY");
    expect(ch.entries.find((e) => e.seq === 2)?.type).toBe("tombstone");
    expect(ch.entries.map((e) => e.seq)).toEqual([1, 2, 3, 4]);
  });

  it("replaces from one snapshot when a redaction_version jump arrives, clearing timeline and previews immediately", () => {
    const target = messageEvent(1, { body: "SECRET-ONE" });
    const { ch, host } = open(
      snapshot(2, {
        recent_events: [target, messageEvent(2)],
        active_turns: [TURN_A],
      }),
    );
    expect(ch.receiveTokenDelta(token(TURN_A, 1, "SECRET-PREVIEW"))).toBe("applied");
    ch.receiveFrame(redactionEvent(3, target.id, 1, 2));
    expect(host.snapshots).toBe(1);
    expect(ch.phase).toBe("joining");
    expect(ch.entries).toEqual([]);
    expect(ch.streamingBuffers.size).toBe(0);
    expect(ch.roomSeq).toBe(2);
    expect(ch.redactionVersion).toBe(0);

    ch.applyJoinReply(
      snapshot(3, {
        redaction_version: 2,
        recent_events: [tombstone(1, target.id), messageEvent(2), redactionEvent(3, target.id, 1, 2)],
      }),
    );
    expect(ch.redactionVersion).toBe(2);
    expect(JSON.stringify(ch.entries)).not.toContain("SECRET");
    expect(ch.entries[0]?.type).toBe("tombstone");
  });

  it("clears rendered state when an HTTP receipt reports a newer redaction_version, even while joining", () => {
    const { ch, host } = open(snapshot(2, { recent_events: [messageEvent(1, { body: "SECRET-X" }), messageEvent(2)] }));
    ch.noteRedactionVersion(3);
    expect(host.snapshots).toBe(1);
    expect(ch.entries).toEqual([]);
    expect(ch.phase).toBe("joining");
    ch.noteRedactionVersion(3);
    expect(host.snapshots).toBe(1);
    ch.applyJoinReply(snapshot(4, { redaction_version: 3 }));
    expect(ch.redactionVersion).toBe(3);
    expect(ch.roomSeq).toBe(4);
  });

  it("treats a newer redaction_version on room:state_updated as a replacement, and ignores older state", () => {
    const { ch, host } = open(snapshot(3, { state_version: 4, redaction_version: 1 }));
    ch.receiveRoomStateUpdated(stateUpdate({ state_version: 3, redaction_version: 0, plan: [planItem("stale", "done")] }));
    expect(ch.stateVersion).toBe(4);
    expect(ch.plan).toEqual([]);
    ch.receiveRoomStateUpdated(stateUpdate({ state_version: 5, redaction_version: 2, plan: [planItem("fresh", "done")] }));
    expect(host.snapshots).toBe(1);
    expect(ch.phase).toBe("joining");
    expect(ch.entries).toEqual([]);
    expect(ch.stateVersion).toBe(4);
    expect(ch.plan).toEqual([]);
    ch.applyJoinReply(snapshot(6, { state_version: 6, redaction_version: 2, plan: [planItem("snapshot", "pending")] }));
    expect(ch.stateVersion).toBe(6);
    expect(ch.plan).toEqual([planItem("snapshot", "pending")]);
  });
});

describe("WorkroomChannel projection authority", () => {
  it("applies only newer state_version updates and reconciles projection, switch progress, and active turns", () => {
    const diff: WorktreeDiffProjection = { branch: "main", head: "a".repeat(40), dirty: true, changed_paths: 2, patch_preview: "+x" };
    const latest: LatestSwitchProjection = {
      switch_id: SWITCH,
      from_run_id: RUN_A,
      to_agent_profile: "omp",
      state: "completed",
      fidelity: {
        converted: true,
        installed: true,
        loaded: true,
        resumed: true,
        seeded_target_session_id: "seed-1",
        observed_native_session_id: "native-1",
        losses: { encrypted_thinking_stripped: 0, role_flattened: 0, aborted_partial_tool: 0, truncated_tool_output: 0, fallback_constructed_context: 0 },
      },
    };
    const { ch, host } = open(snapshot(3, { state_version: 4, plan: [planItem("old", "pending")] }));
    ch.receiveRoomStateUpdated(stateUpdate({ state_version: 4, plan: [planItem("same", "done")] }));
    expect(ch.stateVersion).toBe(4);
    expect(ch.plan).toEqual([planItem("old", "pending")]);

    ch.receiveRoomStateUpdated(
      stateUpdate({
        state_version: 6,
        room_seq: 3,
        driver: { ...DRIVER, driver_revision: 2 },
        plan: [planItem("new", "in_progress")],
        diff,
        active_runs: [{ run_id: RUN_A, access_mode: "writer", agent_profile: "codex", active_turn_id: "turn-a", state: "running" }],
        active_turns: [TURN_A],
        latest_switch: latest,
      }),
    );
    expect(host.snapshots).toBe(0);
    expect(ch.stateVersion).toBe(6);
    expect(ch.driver?.driver_revision).toBe(2);
    expect(ch.plan).toEqual([planItem("new", "in_progress")]);
    expect(ch.diff).toEqual(diff);
    expect(ch.activeRuns).toHaveLength(1);
    expect(ch.activeTurns.has(`${RUN_A}:turn-a`)).toBe(true);
    expect(ch.latestSwitch).toEqual(latest);
    expect(ch.switchProgress.get(SWITCH)?.status).toBe("resumed");
    expect(ch.latestSwitchReceipt?.observedNativeSessionId).toBe("native-1");

    ch.receiveRoomStateUpdated(stateUpdate({ state_version: 5, plan: [planItem("older", "done")] }));
    expect(ch.stateVersion).toBe(6);
    expect(ch.plan).toEqual([planItem("new", "in_progress")]);
  });

  it("projects plan, approvals, and driver only from state_version-stamped payloads, never events", () => {
    const { ch } = open();
    const cmdId = "cmd-1";
    ch.beginCommand("post_message", cmdId, { body: "hello" });
    ch.receiveFrame(messageEvent(1, { clientMsgId: cmdId, body: "hello" }));
    expect(ch.commands.get(cmdId)?.status).toBe("synced");
    expect(ch.commands.get(cmdId)?.seq).toBe(1);

    ch.receiveFrame(planEvent(2, [planItem("k1", "in_progress")]));
    expect(ch.plan).toEqual([]);

    const approvalId = "0193ad14-0000-7000-8000-000000000001";
    ch.receiveFrame(approvalEvent(3, approvalId, "pending"));
    expect(ch.pendingApprovals).toEqual([]);
    ch.receiveFrame(approvalEvent(4, approvalId, "approved"));
    expect(ch.pendingApprovals).toEqual([]);

    ch.receiveFrame(driverEvent(5, { user: USER2, revision: 3, modeGeneration: 2, mode: "gdd" }));
    expect(ch.driver).toEqual(DRIVER);
    ch.receiveFrame(driverEvent(6, { user: USER, revision: 2, modeGeneration: 9 }));
    expect(ch.driver).toEqual(DRIVER);
    ch.receiveFrame(driverEvent(7, { user: USER, revision: 3, modeGeneration: 3 }));
    expect(ch.driver).toEqual(DRIVER);

    ch.receiveFrame(tombstone(8, eid(99)));
    expect(ch.roomSeq).toBe(8);
    expect(ch.entries.at(-1)?.type).toBe("tombstone");

    ch.receiveRoomStateUpdated(
      stateUpdate({
        state_version: 2,
        plan: [planItem("k1", "done")],
        pending_approvals: [
          {
            approval_id: approvalId,
            run_id: RUN_A,
            turn_id: TURN_A.turn_id,
            status: "pending",
            payload: { tool_name: "bash", command: "ls" },
          },
        ],
        driver: { driver_user_id: USER2, driver_revision: 3, execution_mode: "gdd", mode_generation: 2 },
      }),
    );
    expect(ch.plan).toEqual([planItem("k1", "done")]);
    expect(ch.pendingApprovals).toHaveLength(1);
    expect(ch.driver).toMatchObject({ driver_user_id: USER2, driver_revision: 3, execution_mode: "gdd", mode_generation: 2 });
  });

  it("applies snapshot latest_switch strictly from projection state", () => {
    const latest: LatestSwitchProjection = {
      switch_id: SWITCH,
      from_run_id: RUN_A,
      to_agent_profile: "claude_code",
      state: "completed",
      fidelity: {
        converted: true,
        installed: true,
        loaded: true,
        resumed: null,
        seeded_target_session_id: "seed",
        losses: { encrypted_thinking_stripped: 0, role_flattened: 0, aborted_partial_tool: 0, truncated_tool_output: 0, fallback_constructed_context: 0 },
      },
    };
    const { ch } = open(snapshot(5, { state_version: 2, latest_switch: latest }));
    expect(ch.latestSwitch).toEqual(latest);
    expect(ch.switchProgress.get(SWITCH)?.status).toBe("completed");
    expect(ch.latestSwitchReceipt?.resumed).toBe("pending");
    expect(ch.switchProgress.size).toBe(1);
  });
});

describe("WorkroomChannel previews and active turns", () => {
  it("admits only contiguous chunks for active turns, drops duplicates, and ends previews on finalization", () => {
    const { ch } = open(snapshot(1, { active_turns: [TURN_A] }));
    expect(ch.receiveTokenDelta(token(TURN_A, 1, "Hel"))).toBe("applied");
    expect(ch.receiveTokenDelta(token(TURN_A, 2, "lo"))).toBe("applied");
    expect(ch.receiveTokenDelta(token(TURN_A, 2, "dup"))).toBe("duplicate");
    expect(ch.receiveTokenDelta(token(TURN_A, 4, "gap"))).toBe("gap");
    expect(ch.streamingBuffers.get(`${RUN_A}:${TURN_A.turn_id}`)).toMatchObject({ text: "Hello", incomplete: true });
    expect(ch.receiveTokenDelta(token(TURN_A, 3, "late"))).toBe("gap");
    expect(ch.streamingBuffers.get(`${RUN_A}:${TURN_A.turn_id}`)?.text).toBe("Hello");

    const before = ch.revision;
    ch.receiveTurnEnded(TURN_A);
    expect(ch.revision).toBeGreaterThan(before);
    expect(ch.streamingBuffers.size).toBe(0);
    expect(ch.receiveTokenDelta(token(TURN_A, 5, "after"))).toBe("finalized");
  });

  it("finalizes on a finalizing room:event and rejects chunks for non-active turns", () => {
    const { ch } = open(snapshot(1, { active_turns: [TURN_A] }));
    expect(ch.receiveTokenDelta(token(TURN_B, 1, "inactive"))).toBe("inactive");
    expect(ch.receiveTokenDelta(token(TURN_A, 1, "draft"))).toBe("applied");
    ch.receiveFrame(
      messageEvent(2, {
        body: "Final answer",
        agent: { runId: RUN_A, turnId: TURN_A.turn_id, profile: "codex" },
      }),
    );
    expect(ch.streamingBuffers.size).toBe(0);
    expect(ch.finalizedTurns.has(`${RUN_A}:${TURN_A.turn_id}`)).toBe(true);
    expect(ch.receiveTokenDelta(token(TURN_A, 2, "late"))).toBe("finalized");
  });

  it("reconciles previews to authoritative active_turns on delta/snapshot and drops stale turns", () => {
    const host = new FakeHost();
    const ch = new WorkroomChannel(host);
    ch.connect();
    ch.applyJoinReply(delta(2, { active_turns: [TURN_A], events: [messageEvent(1), messageEvent(2)] }));
    expect(ch.receiveTokenDelta(token(TURN_A, 1, "live"))).toBe("applied");
    expect(ch.streamingBuffers.size).toBe(1);

    ch.connectionLost();
    ch.connect();
    expect(host.joins.at(-1)).toEqual({ afterSeq: 2, redactionVersion: 0 });
    ch.applyJoinReply(delta(2, { active_turns: [] }));
    expect(ch.streamingBuffers.size).toBe(0);
    expect(ch.receiveTokenDelta(token(TURN_A, 2, "more"))).toBe("inactive");

    ch.connectionLost();
    ch.connect();
    ch.applyJoinReply(snapshot(3, { active_turns: [TURN_A] }));
    expect(ch.receiveTokenDelta(token(TURN_A, 1, "again"))).toBe("applied");
    ch.receiveFrame(messageEvent(4));
    expect(ch.roomSeq).toBe(4);
    ch.receiveFrame(redactionEvent(5, eid(1), 1, 2)); // triggers jump replacement
    expect(host.snapshots).toBe(1);
    expect(ch.streamingBuffers.size).toBe(0);
  });

  it("admits a live run:turn_started announcement unless stale or finalized, and honors listed turn once", () => {
    const { ch, host } = open(snapshot(3, { state_version: 4 }));
    expect(ch.receiveTokenDelta(token(TURN_B, 1, "nope"))).toBe("inactive");
    ch.receiveTurnStarted({ ...TURN_B, room_seq: 3, state_version: 4, redaction_version: 0 });
    expect(ch.receiveTokenDelta(token(TURN_B, 1, "already projected"))).toBe("inactive");
    ch.receiveTurnStarted({ ...TURN_B, room_seq: 3, state_version: 5, redaction_version: 0 });
    expect(ch.activeTurns.has(`${RUN_B}:turn-b`)).toBe(true);
    expect(ch.receiveTokenDelta(token(TURN_B, 1, "ok"))).toBe("applied");
    ch.receiveFrame(
      messageEvent(4, { agent: { runId: RUN_B, turnId: TURN_B.turn_id } }),
    );
    expect(ch.streamingBuffers.size).toBe(0);
    ch.receiveTurnStarted({ ...TURN_B, room_seq: 4, state_version: 5, redaction_version: 0 });
    expect(ch.activeTurns.has(`${RUN_B}:turn-b`)).toBe(false);
    ch.receiveTurnStarted({ ...TURN_B, room_seq: 2, state_version: 3, redaction_version: 0 });
    expect(ch.activeTurns.has(`${RUN_B}:turn-b`)).toBe(false);
    ch.receiveTurnStarted({ ...TURN_A, room_seq: 4, state_version: 99, redaction_version: 1 });
    expect(host.snapshots).toBe(1);
  });
});

describe("WorkroomChannel warm replay, history, hidden tab, commands", () => {
  it("replays a contiguous warm delta with its projection and resnapshots on mismatch", () => {
    const host = new FakeHost();
    const { ch } = open(snapshot(2, { state_version: 3, redaction_version: 1 }), host);
    ch.connectionLost();
    expect(ch.phase).toBe("idle");
    ch.receiveFrame(messageEvent(3));
    expect(ch.roomSeq).toBe(2);
    ch.connect();
    expect(host.joins.at(-1)).toEqual({ afterSeq: 2, redactionVersion: 1 });

    ch.applyJoinReply(
      delta(4, {
        state_version: 5,
        redaction_version: 1,
        events: [messageEvent(3), messageEvent(4)],
        projection: projection({ state_version: 5, plan: [planItem("replayed", "done")] }),
      }),
    );
    expect(ch.roomSeq).toBe(4);
    expect(ch.stateVersion).toBe(5);
    expect(ch.plan).toEqual([planItem("replayed", "done")]);
    expect(ch.entries.map((e) => e.seq)).toEqual([3, 4]);

    for (const bad of [
      delta(4, { redaction_version: 1 }),
      delta(1, { state_version: 5, projection: projection({ state_version: 5 }) }),
      delta(6, { state_version: 5, events: [messageEvent(5), messageEvent(7)], projection: projection({ state_version: 5 }) }),
      delta(4, { state_version: 6, projection: projection({ state_version: 5 }) }),
      delta(4, { state_version: 4, projection: projection({ state_version: 4 }) }),
    ]) {
      const { ch: fresh, host: h } = open(snapshot(4, { state_version: 5 }));
      fresh.connectionLost();
      fresh.connect();
      fresh.applyJoinReply(bad);
      expect(h.snapshots).toBe(1);
      expect(fresh.phase).toBe("joining");
      expect(fresh.entries).toEqual([]);
    }
  });

  it("pages history only as contiguous slices at the current redaction_version", () => {
    const events = Array.from({ length: 200 }, (_, i) => messageEvent(i + 1));
    const { ch } = open(snapshot(200, { recent_events: events.slice(100) }));
    expect(ch.entries.map((e) => e.seq)).toEqual(Array.from({ length: 100 }, (_, i) => i + 101));
    expect(ch.prependHistory({ events: events.slice(0, 100), redaction_version: 0 })).toBe(true);
    expect(ch.entries[0]?.seq).toBe(1);
    expect(ch.entries).toHaveLength(200);
    expect(ch.prependHistory({ events: events.slice(0, 5), redaction_version: 0 })).toBe(false);
    expect(ch.replaceWindow({ events: events.slice(49, 150), redaction_version: 0 })).toBe(true);
    expect(ch.entries[0]?.seq).toBe(50);
    expect(ch.hasNewer).toBe(true);
    expect(ch.appendHistory({ events: events.slice(150, 200), redaction_version: 0 })).toBe(true);
    expect(ch.entries.at(-1)?.seq).toBe(200);
    expect(ch.hasNewer).toBe(false);
    expect(ch.prependHistory({ events: events.slice(0, 38), redaction_version: 0 })).toBe(false);
    expect(ch.replaceWindow({ events: events.slice(0, 10), redaction_version: 1 })).toBe(false);
  });

  it.each(["prependHistory", "appendHistory", "replaceWindow"] as const)("%s replaces stale rendering on a newer redaction version", (apply) => {
    const unredacted = messageEvent(2, { body: "quarantined text" });
    const { ch, host } = open(snapshot(3, { recent_events: [unredacted, messageEvent(3)] }));
    expect(ch.replaceWindow({ events: [unredacted], redaction_version: 0 })).toBe(true);

    const events = apply === "prependHistory" ? [messageEvent(1)] : apply === "appendHistory" ? [messageEvent(3)] : [tombstone(2, eid(2))];
    expect(ch[apply]({ events, redaction_version: 1 })).toBe(false);
    expect(host.snapshots).toBe(1);
    expect(ch.entries).toEqual([]);

    ch.applyJoinReply(snapshot(3, { redaction_version: 1, recent_events: [tombstone(2, eid(2)), messageEvent(3)] }));
    expect(ch.entries.map(({ seq, type }) => [seq, type])).toEqual([[2, "tombstone"], [3, "event"]]);
    expect(ch.replaceWindow({ events: [unredacted], redaction_version: 0 })).toBe(false);
    expect(ch.entries[0]?.type).toBe("tombstone");
    expect(host.snapshots).toBe(1);
  });

  it("coalesces hidden preview chunks, flushes once, and replaces from snapshot on overflow", () => {
    const { ch, host } = open(snapshot(1, { active_turns: [TURN_A] }));
    ch.setHidden(true);
    expect(ch.receiveTokenDelta(token(TURN_A, 1, "a"))).toBe("coalesced");
    expect(ch.receiveTokenDelta(token(TURN_A, 2, "b"))).toBe("coalesced");
    expect(ch.receiveTokenDelta(token(TURN_A, 2, "dup"))).toBe("duplicate");
    expect(ch.hiddenBufferedBytes()).toBe(2);
    expect(ch.hiddenBufferedChunks()).toBe(2);
    ch.setHidden(false);
    expect(ch.streamingBuffers.get(`${RUN_A}:${TURN_A.turn_id}`)?.text).toBe("ab");
    expect(ch.takeDirtyStreams()).toEqual([`${RUN_A}:${TURN_A.turn_id}`]);

    ch.setHidden(true);
    expect(ch.receiveTokenDelta(token(TURN_A, 3, "x".repeat(300_000)))).toBe("overflow");
    expect(ch.needsSnapshotOnVisible).toBe(true);
    expect(ch.receiveTokenDelta(token(TURN_A, 4, "never"))).toBe("overflow");
    ch.setHidden(false);
    expect(host.snapshots).toBe(1);
    expect(ch.phase).toBe("joining");
    expect(ch.streamingBuffers.size).toBe(0);
    expect(ch.entries).toEqual([]);
  });

  it("tracks command lifecycle idempotently without granting authority from pending commands", () => {
    const { ch } = open();
    const id = "cmd-life";
    ch.beginCommand("take_driver", id, { expected_driver_revision: 2 });
    expect(ch.beginCommand("take_driver", id, { expected_driver_revision: 99 })).toEqual(ch.commands.get(id));
    expect(ch.commands.get(id)?.payload).toEqual({ expected_driver_revision: 2 });
    expect(ch.driver?.driver_user_id).toBe(USER);

    ch.commandTimedOut(id);
    expect(ch.commands.get(id)?.status).toBe("unknown");
    const retried = ch.beginCommand("take_driver", id, { expected_driver_revision: 9 });
    expect(retried.status).toBe("pending");
    expect(retried.payload).toEqual({ expected_driver_revision: 2 });

    ch.commandRejected({ client_msg_id: id, error: "driver_revision_mismatch" });
    expect(ch.commands.get(id)?.status).toBe("rejected");
    ch.commandAccepted({ client_msg_id: id, status: "accepted", seq: 3 });
    expect(ch.commands.get(id)?.status).toBe("rejected");
    expect(ch.driver?.driver_revision).toBe(1);

    const acceptId = "cmd-accept";
    ch.beginCommand("switch_agent", acceptId, { from_run_id: RUN_A, to_agent_profile: "omp", expected_driver_revision: 1 });
    ch.commandAccepted({
      client_msg_id: acceptId,
      status: "accepted",
      seq: 4,
      switch_id: SWITCH,
    });
    expect(ch.commands.get(acceptId)).toMatchObject({ status: "synced", seq: 4, switchId: SWITCH });
    expect(ch.driver?.driver_revision).toBe(1);
    ch.receiveRoomStateUpdated(
      stateUpdate({
        state_version: 2,
        driver: { ...DRIVER, driver_user_id: USER2, driver_revision: 2 },
      }),
    );
    expect(ch.driver).toMatchObject({ driver_user_id: USER2, driver_revision: 2 });

    ch.restoreCommand("post_message", "restored", { body: "again" });
    expect(ch.commands.get("restored")).toMatchObject({ status: "unknown", body: "again" });
  });

  it("bounds the timeline window by count and bytes while preserving the newest events", () => {
    const { ch } = open();
    for (let seq = 1; seq <= 700; seq += 1) ch.receiveFrame(messageEvent(seq));
    expect(ch.roomSeq).toBe(700);
    expect(ch.entries).toHaveLength(600);
    expect(ch.entries[0]?.seq).toBe(101);

    const body = "x".repeat(65_536);
    for (let seq = 701; seq <= 840; seq += 1) ch.receiveFrame(messageEvent(seq, { body }));
    expect(ch.windowBytes).toBeLessThanOrEqual(8 * 1024 * 1024);
    expect(ch.entries.length).toBeLessThan(600);
    expect(ch.entries.at(-1)?.seq).toBe(840);
  });
});
