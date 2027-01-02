import * as v from "valibot";
import { beforeEach, describe, expect, it } from "vitest";
import { stubBrowserGlobals } from "../test-support/browser-globals.ts";
import {
  archiveSession,
  archiveTurn,
  authSession,
  board,
  boardTask,
  fleet,
  fleetInstance,
  inbox,
  memoryNote,
  memoryNotes,
  PROJECT,
  sessions,
  sessionTurns,
  workroomOverview,
} from "../test-support/portal.ts";
import { AT, message, RUN_ID, TASK_ID, tombstone, USER_ID, uuid, wireDelta, wireSnapshot, wireStateUpdate, WORKROOM_ID, type RoomOptions } from "../test-support/wire.ts";
import {
  AuthSession,
  BindWorktreeReceipt,
  BoardResponse,
  EventsPage,
  FleetResponse,
  InboxResponse,
  JoinReply,
  MemoryNotesResponse,
  MemoryPinReceipt,
  RoomStateUpdated,
  SequencedFrame,
  SessionsResponse,
  SessionTurnsResponse,
  WorkroomOverview,
  WsGrant,
  type RoomProjection,
} from "./contract.ts";

const accepts = (schema: v.GenericSchema, value: unknown): boolean => v.safeParse(schema, value).success;

const SHA = "a".repeat(64);
const OID = "b".repeat(40);

describe("room event envelope", () => {
  const event = message(5);
  const archived = { ...event, archive_turn_id: uuid(10), archive_session_id: uuid(11), archive_incarnation_seq: 1, archive_turn_seq: 14 };

  it("accepts a sequenced event with complete archive coordinates", () => {
    expect(accepts(SequencedFrame, archived)).toBe(true);
  });

  it.each<[string, object]>([
    ["no schema_version", { ...event, schema_version: undefined }],
    ["another schema_version", { ...event, schema_version: "symmetry.v1.room_event" }],
    ["seq 0", { ...event, seq: 0 }],
    ["an unknown kind", { ...event, kind: "script" }],
    ["an unknown author_kind", { ...event, author_kind: "human" }],
    ["an archive seq past int32", { ...archived, archive_turn_seq: 2 ** 31 }],
    ["partial archive coordinates", { ...archived, archive_turn_seq: undefined }],
    ["too many payload members", { ...event, payload: Object.fromEntries(Array.from({ length: 65 }, (_, i) => [`key_${String(i)}`, "x"])) }],
  ])("rejects %s", (_name, frame) => {
    // A JSON round trip drops the members set to undefined.
    expect(accepts(SequencedFrame, JSON.parse(JSON.stringify(frame)))).toBe(false);
  });
});

describe("room event payload by kind", () => {
  const id = uuid(20);
  const driver = { previous_driver_user_id: null, driver_user_id: USER_ID, driver_revision: 4, mode_generation: 2, reason: "takeover" };
  const redaction = { target_event_id: id, target_seq: 3, redaction_version: 1 };
  const approval = { approval_request_id: id, status: "pending", run_id: RUN_ID, turn_id: "t1" };
  const relay = { relay_kind: "agent_switch", state: "completed", switch_id: id };
  const losses = { encrypted_thinking_stripped: 0, role_flattened: 0, aborted_partial_tool: 0, truncated_tool_output: 0, fallback_constructed_context: 0 };
  const receipt = {
    switch_id: id,
    worktree_id: id,
    from_run_id: RUN_ID,
    to_agent_profile: "omp",
    stop_proof: { run_id: RUN_ID, claim_id: id, wait_stopped: true, os_mechanism: "linux_process_group" },
    fidelity: { converted: true, installed: true, loaded: false, resumed: null, seeded_target_session_id: null, losses },
  };

  it.each<[string, object[], object[]]>([
    [
      "message",
      [{ body: "x", dispositions: { codex: "wake", reviewer: "steer" } }],
      [{ body: 7 }, { body: "x", extra: "y" }, { body: "x", dispositions: { codex: "ignore" } }],
    ],
    [
      "redaction_applied",
      [redaction],
      [{}, { ...redaction, target_event_id: 3 }, { ...redaction, redaction_version: "2" }, { ...redaction, redaction_version: 0 }],
    ],
    [
      "driver_changed",
      [driver, { ...driver, execution_mode: "interactive" }],
      [{ ...driver, reason: "" }, { ...driver, previous_driver_user_id: "u1" }, { ...driver, driver_revision: -1 }, { ...driver, execution_mode: "root" }],
    ],
    [
      "system_notice",
      [{}, { body: "Waiting for a human" }, { notice: "agent_hop_budget_exhausted", skipped_targets: ["codex"] }],
      [{ body: 123 }, { notice: 7 }, { notice: "agent_hop_budget_exhausted", skipped_targets: "codex" }],
    ],
    ["contract_updated", [{ revision: 3, summary: "tightened" }], [{ revision: "3" }, { contract_rev: 3 }]],
    ["relay_state", [relay], [{ state: 5 }, { ...relay, state: "unknown" }]],
    ["approval_state", [approval], [{ ...approval, status: { granted: true } }, { ...approval, body: ["x"] }]],
    ["plan_updated", [{ items: [], updated_item_key: "k1", state: "done" }], [{ steps: "all" }]],
    ["switch_receipt", [receipt], [{ turns_total: "many" }, { ...receipt, stop_proof: undefined }]],
    ["held_draft", [{ body: "x", observed_room_seq: 1, room_seq: 2, turn_id: "t1" }], [{}]],
  ])("checks the %s payload", (kind, valid, invalid) => {
    const frame = (payload: object): unknown => JSON.parse(JSON.stringify({ ...message(5), kind, payload }));
    for (const payload of valid) expect(accepts(SequencedFrame, frame(payload)), JSON.stringify(payload)).toBe(true);
    for (const payload of invalid) expect(accepts(SequencedFrame, frame(payload)), JSON.stringify(payload)).toBe(false);
  });
});

describe("tombstones and event pages", () => {
  const frames = [message(1), tombstone(2, 1)];
  const page = { workroom_id: WORKROOM_ID, redaction_version: 2, cut_seq: 2, events: frames };

  it("decodes a quarantined tombstone in sequence and keeps the page's redaction version", () => {
    expect(v.parse(EventsPage, page)).toEqual({ events: frames, redaction_version: 2 });
  });

  it("rejects a page that does not say which redaction version it was read at", () => {
    expect(accepts(EventsPage, { workroom_id: WORKROOM_ID, cut_seq: 2, events: frames })).toBe(false);
  });
});

describe("join reply and state update normalization", () => {
  const projection = {
    plan: [{ item_key: "k1", title: "Step 1", state: "done" as const, ordinal: 0 }],
    diff: { head: OID, dirty: true, changed_paths: 1, patch_preview: "@@ -1 +1 @@\n-a\n+b\n" },
    gdd_stage: { stage: "review", state: "running", mode_generation: 3, subject_commit_oid: OID },
    active_runs: [{ run_id: RUN_ID, access_mode: "readonly" as const, state: "running" }],
    pending_approvals: [{ approval_id: uuid(30), run_id: RUN_ID, turn_id: "t1", status: "pending", payload: { tool_name: "bash" } }],
  };
  const carriers: Record<string, (options: RoomOptions) => RoomProjection> = {
    "snapshot join": (options) => {
      const joined = v.parse(JoinReply, wireSnapshot(options));
      if (joined.mode !== "snapshot") throw new Error("expected a snapshot join");
      return joined;
    },
    "delta join": (options) => {
      const joined = v.parse(JoinReply, wireDelta(options));
      if (joined.mode !== "delta") throw new Error("expected a delta join");
      return joined.projection;
    },
    "state update": (options) => v.parse(RoomStateUpdated, wireStateUpdate(options)),
  };
  const fences = { revision: 2, execution_mode: "gdd" as const, mode_generation: 3 };

  it.each(Object.entries(carriers))("flattens a %s", (_name, decode) => {
    const driven = decode({ ...projection, driver: { user_id: USER_ID, ...fences } });
    expect(driven).toMatchObject(projection);
    expect(driven.driver).toEqual({ driver_user_id: USER_ID, driver_revision: 2, execution_mode: "gdd", mode_generation: 3 });
    expect(decode({ driver: { user_id: null, ...fences } }).driver).toMatchObject({ driver_user_id: null, driver_revision: 2 });
    expect(decode({ driver: null }).driver).toBeNull();
  });
});

const named = (display_name: string) => ({ ...authSession(), user: { id: USER_ID, display_name } });

describe("auth session", () => {

  it.each<[string, object, boolean]>([
    ["group revalidation flagged", { ...authSession(), group_revalidation_required: true }, true],
    ["an unknown member", { ...authSession(), unexpected: true }, false],
    ["an unknown user member", { ...authSession(), user: { ...authSession().user, role: "admin" } }, false],
    // 200 astral code points are 400 UTF-16 units; 200 combining pairs are 400 code points.
    ["a name of 200 code points", named("😀".repeat(200)), true],
    ["a name of 201 code points", named("😀".repeat(201)), false],
    ["a name of 400 code points in 200 graphemes", named("e\u0301".repeat(200)), false],
    ["an empty name", named(""), false],
  ])("handles %s", (_name, session, valid) => {
    expect(accepts(AuthSession, session)).toBe(valid);
  });
});

describe("WebSocket grant token", () => {
  const head = "a".repeat(8);
  const tail = "b".repeat(16);

  it.each<[string, string, boolean]>([
    ["shortest segments", `sym_ws_${head}.${tail}`, true],
    ["longest segments", `sym_ws_${"a".repeat(256)}.${"b".repeat(128)}`, true],
    ["base64url punctuation", `sym_ws_${head}-_.${tail}-_`, true],
    ["no signature segment", `sym_ws_${head}`, false],
    ["an empty signature", `sym_ws_${head}.`, false],
    ["a short signature", `sym_ws_${head}.${tail.slice(1)}`, false],
    ["a short head", `sym_ws_${head.slice(1)}.${tail}`, false],
    ["a long head", `sym_ws_${"a".repeat(257)}.${tail}`, false],
    ["a long signature", `sym_ws_${head}.${"b".repeat(129)}`, false],
    ["another prefix", `sym_pat_${head}.${tail}`, false],
    ["an extra segment", `sym_ws_${head}.${tail}.${tail}`, false],
    ["a foreign character", `sym_ws_${head}+.${tail}`, false],
    ["a trailing newline", `sym_ws_${head}.${tail}\n`, false],
  ])("handles %s", (_name, token, valid) => {
    expect(accepts(WsGrant, { token, expires_at: AT })).toBe(valid);
  });
});

const item = (href: string) => ({
  id: "i1",
  kind: "thread_reply",
  title: "Reply",
  detail: "SYM-1",
  href,
  workroom_id: null,
  severity: "info" as const,
  occurred_at: AT,
});

describe("inbox links", () => {
  // The link check resolves against the page origin.
  beforeEach(() => void stubBrowserGlobals());


  it("accepts a view whose links all stay under /portal/", () => {
    expect(accepts(InboxResponse, inbox([item("/portal/workrooms/w1?tab=diff")]))).toBe(true);
  });

  it.each([
    "javascript:alert(1)",
    "https://evil.example/portal/x",
    "//evil.example/portal/x",
    "/elsewhere",
    "/portal/../api",
    "/portal/%2e%2e/api",
    "/portal/.%2E/api",
    "/\\evil.example/portal/x",
  ])("rejects the whole view for %s", (href) => {
    expect(accepts(InboxResponse, inbox([item("/portal/workrooms/w1"), item(href)]))).toBe(false);
  });
});

it("rejects inbox links when there is no page origin to resolve them against", () => {
  expect(accepts(InboxResponse, inbox([item("/portal/%2e%2e/api")]))).toBe(false);
});

const hit = {
  turn_id: uuid(40),
  session_id: uuid(200),
  incarnation_seq: 1,
  turn_seq: 2,
  role: "assistant",
  harness_kind: "codex",
  project_id: PROJECT.id,
  user_id: USER_ID,
  tool_name: null,
  files_touched: [],
  occurred_at: AT,
  snippet: { text: "inode lock", match_spans: [[0, 5] as [number, number]] },
  match_field: "content_text" as const,
  matched_in: "content_text" as const,
  portal_path: "/portal/sessions",
};

const capabilities = {
  start: true,
  stream_events: true,
  cancel: true,
  steer_mode: "unsupported" as const,
  resume: false,
  readonly_enforcement: "none" as const,
  local_ccc_target: false,
  approval_bridge: false,
  usage_reporting: "unknown" as const,
};
const harness = {
  kind: "codex" as const,
  installed: true,
  version: "0.45.0",
  version_source: "executable_probe" as const,
  capabilities,
  declared_capabilities: capabilities,
  verified: { executable_resolved: true, version_responded: true, local_ccc_resolved: true },
  models: [],
  model_source: "not_advertised" as const,
  probed_at: AT,
  probe_timed_out: false,
  output_overflow: false,
};
/** No binary: nothing to take a version from. */
const unversioned: Omit<typeof harness, "version"> & { version?: string } = { ...harness };
delete unversioned.version;
const uninstalled = {
  ...unversioned,
  kind: "claude_code" as const,
  installed: false,
  version_source: "unparsed" as const,
  verified: { executable_resolved: false, version_responded: false, local_ccc_resolved: false },
};

describe("portal views", () => {
  const owned = {
    instance_id: uuid(50),
    hostname: "devbox",
    os: "linux",
    arch: "amd64",
    worktrees: [{ worktree_id: uuid(51), local_worktree_id: SHA, display_path: null, reported_at: null }],
  };

  it.each<[string, v.GenericSchema, unknown]>([
    ["board", BoardResponse, board({ tasks: [boardTask()] })],
    ["session turns", SessionTurnsResponse, sessionTurns([archiveTurn(1)])],
    ["session search", SessionsResponse, { ...sessions({ mode: "search", query: "inode", sessions: [archiveSession()] }), turn_hits: [hit] }],
    ["memory notes", MemoryNotesResponse, memoryNotes([memoryNote()])],
    ["fleet with an uninstalled harness", FleetResponse, fleet({ instances: [fleetInstance({ harnesses: [harness, uninstalled] })] })],
    ["bind receipt", BindWorktreeReceipt, { task_id: TASK_ID, host_instance_id: uuid(50), worktree_id: uuid(51), local_worktree_id: SHA, driver_revision: 2, replayed: false }],
    ["owned instances", WorkroomOverview, workroomOverview({ owned_instances: [owned] })],
  ])("decodes %s", (_name, schema, body) => {
    expect(v.safeParse(schema, body).issues).toBeUndefined();
  });

  it.each(["project_slug", "project_name"])("rejects a board task with a null %s", (field) => {
    expect(accepts(BoardResponse, { ...board(), tasks: [{ ...boardTask(), [field]: null }] })).toBe(false);
  });

  it("requires a pin receipt to say who pinned, even when nobody did", () => {
    const receipt = { note_id: uuid(60), pinned: false, lock_version: 2 };
    expect(accepts(MemoryPinReceipt, { ...receipt, pinned_by_user_id: null })).toBe(true);
    expect(accepts(MemoryPinReceipt, receipt)).toBe(false);
  });
});

const manifest = { entries: [], total_bytes: 0 };
const overview = (value: unknown) => ({
  ...workroomOverview(),
  relay_transfers: [
    {
      transfer_id: uuid(70),
      candidate_oid: OID,
      file_manifest_sha256: SHA,
      manifest: value,
      excluded_paths: [],
      target_instance_id: uuid(71),
      target_hostname: null,
      target_owner_user_id: null,
      target_owner_name: "Han",
      state: "staged",
      expires_at: null,
    },
  ],
});


describe("relay transfer manifest", () => {
  it("decodes a transfer only with a well-formed manifest, so no other one can be consented", () => {
    expect(accepts(WorkroomOverview, overview(manifest))).toBe(true);
    for (const bad of [undefined, null, {}, { entries: [{}], total_bytes: 0 }, { entries: [], total_bytes: -1 }]) {
      expect(accepts(WorkroomOverview, JSON.parse(JSON.stringify(overview(bad)))), JSON.stringify(bad)).toBe(false);
    }
  });
});
