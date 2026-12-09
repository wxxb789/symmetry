import * as v from "valibot";

const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const timestamp = /^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}([.][0-9]{1,6})?Z$/;
const safeInteger = v.pipe(v.number(), v.integer(), v.minValue(-9007199254740991), v.maxValue(9007199254740991));

export const roomEventSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.room_event"),
  workroom_id: v.pipe(v.string(), v.regex(uuid)),
  seq: safeInteger,
  id: v.pipe(v.string(), v.regex(uuid)),
  kind: v.picklist([
    "message",
    "held_draft",
    "redaction_applied",
    "thread_summary",
    "plan_updated",
    "contract_updated",
    "driver_changed",
    "relay_state",
    "switch_receipt",
    "approval_state",
    "system_notice",
  ]),
  thread_id: v.optional(v.pipe(v.string(), v.regex(uuid))),
  client_msg_id: v.optional(v.pipe(v.string(), v.minLength(1), v.maxLength(128))),
  author_kind: v.picklist(["user", "agent", "system"]),
  author_user_id: v.optional(v.pipe(v.string(), v.regex(uuid))),
  author_agent_profile: v.optional(v.pipe(v.string(), v.minLength(1), v.maxLength(128))),
  source_run_id: v.optional(v.pipe(v.string(), v.regex(uuid))),
  source_turn_id: v.optional(v.pipe(v.string(), v.minLength(1), v.maxLength(256))),
  archive_turn_id: v.optional(v.pipe(v.string(), v.regex(uuid))),
  archive_session_id: v.optional(v.pipe(v.string(), v.regex(uuid))),
  archive_incarnation_seq: v.optional(safeInteger),
  archive_turn_seq: v.optional(safeInteger),
  is_quarantined: v.optional(v.boolean()),
  payload: v.record(v.string(), v.unknown()),
  occurred_at: v.pipe(v.string(), v.regex(timestamp)),
});

export const archiveTurnSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.archive_turn"),
  turn_id: v.pipe(v.string(), v.regex(uuid)),
  session_id: v.pipe(v.string(), v.regex(uuid)),
  incarnation_seq: safeInteger,
  turn_seq: safeInteger,
  native_entry_id: v.optional(v.pipe(v.string(), v.maxLength(256))),
  is_imported_seed: v.optional(v.boolean()),
  role: v.picklist(["user", "assistant", "tool_call", "tool_result", "compaction"]),
  files_touched: v.pipe(v.array(v.pipe(v.string(), v.minLength(1), v.maxLength(512))), v.maxLength(128)),
  content_text: v.pipe(v.string(), v.maxLength(32768)),
  truncated: v.boolean(),
});

export const terminalTransitionSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.terminal_transition"),
  generation: safeInteger,
  claim_id: v.pipe(v.string(), v.regex(uuid)),
  transition_id: v.pipe(v.string(), v.regex(/^[A-Za-z0-9:_-]{8,128}$/)),
  state: v.picklist(["succeeded", "failed", "stopped"]),
  outcome: v.optional(
    v.strictObject({
      summary: v.optional(v.pipe(v.string(), v.maxLength(4096))),
      exit_code: v.optional(safeInteger),
      stopped_at: v.optional(v.pipe(v.string(), v.regex(timestamp))),
    }),
  ),
});

export const enrollRequestSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.enroll_request"),
  access_token: v.pipe(v.string(), v.minLength(64), v.maxLength(16384)),
  instance_kind: v.picklist(["member", "automation"]),
  hostname: v.pipe(v.string(), v.minLength(1), v.maxLength(255)),
  os: v.picklist(["windows", "linux", "darwin"]),
  arch: v.picklist(["amd64", "arm64"]),
  machine_fingerprint: v.pipe(v.string(), v.regex(/^[A-Za-z0-9:_-]{8,256}$/)),
});

export const typedEnvelopes = {
  "room-event": roomEventSchema,
  "archive-turn": archiveTurnSchema,
  "terminal-transition": terminalTransitionSchema,
  "enroll-request": enrollRequestSchema,
} as const;

export type TypedEnvelopeName = keyof typeof typedEnvelopes;
