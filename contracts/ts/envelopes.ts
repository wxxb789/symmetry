import * as v from "valibot";

const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const timestamp = /^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}([.][0-9]{1,6})?Z$/;
const safeInteger = v.pipe(v.number(), v.integer(), v.minValue(-9007199254740991), v.maxValue(9007199254740991));
const positiveInteger = v.pipe(safeInteger, v.minValue(1));
const nonNegativeInteger = v.pipe(safeInteger, v.minValue(0));
const positiveInt32 = v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(2147483647));

// JSON Schema Draft 7 minLength/maxLength count Unicode code points, not UTF-16 code units.
const cpMinLength = (min: number) =>
  v.check((value: string) => [...value].length >= min, `must be at least ${min} code points`);
const cpMaxLength = (max: number) =>
  v.check((value: string) => [...value].length <= max, `must be at most ${max} code points`);

const boundedPayload = v.pipe(
  v.record(v.string(), v.unknown()),
  v.check((payload) => Object.keys(payload).length <= 64, "payload must have at most 64 members"),
);
const uniquePaths = v.pipe(
  v.array(v.pipe(v.string(), cpMinLength(1), cpMaxLength(512))),
  v.maxLength(128),
  v.check((paths) => new Set(paths).size === paths.length, "files_touched must be unique"),
);

export const roomEventSchema = v.pipe(
  v.strictObject({
    schema_version: v.literal("symmetry.v2.room_event"),
    workroom_id: v.pipe(v.string(), v.regex(uuid)),
    seq: positiveInteger,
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
    client_msg_id: v.optional(v.pipe(v.string(), cpMinLength(1), cpMaxLength(128))),
    author_kind: v.picklist(["user", "agent", "system"]),
    author_user_id: v.optional(v.pipe(v.string(), v.regex(uuid))),
    author_agent_profile: v.optional(v.pipe(v.string(), cpMinLength(1), cpMaxLength(128))),
    source_run_id: v.optional(v.pipe(v.string(), v.regex(uuid))),
    source_turn_id: v.optional(v.pipe(v.string(), cpMinLength(1), cpMaxLength(256))),
    archive_turn_id: v.optional(v.pipe(v.string(), v.regex(uuid))),
    archive_session_id: v.optional(v.pipe(v.string(), v.regex(uuid))),
    archive_incarnation_seq: v.optional(positiveInt32),
    archive_turn_seq: v.optional(positiveInt32),
    is_quarantined: v.optional(v.boolean()),
    payload: boundedPayload,
    occurred_at: v.pipe(v.string(), v.regex(timestamp)),
  }),
  v.check((event) => {
    const present = [
      event.archive_turn_id !== undefined,
      event.archive_session_id !== undefined,
      event.archive_incarnation_seq !== undefined,
      event.archive_turn_seq !== undefined,
    ].filter(Boolean).length;
    return present === 0 || present === 4;
  }, "archive coordinate tuple must be all-or-none"),
);

export const archiveTurnSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.archive_turn"),
  turn_id: v.pipe(v.string(), v.regex(uuid)),
  session_id: v.pipe(v.string(), v.regex(uuid)),
  incarnation_seq: positiveInt32,
  turn_seq: positiveInt32,
  native_entry_id: v.optional(v.pipe(v.string(), cpMaxLength(256))),
  is_imported_seed: v.optional(v.boolean()),
  role: v.picklist(["user", "assistant", "tool_call", "tool_result", "compaction"]),
  files_touched: uniquePaths,
  content_text: v.pipe(v.string(), cpMaxLength(32768)),
  truncated: v.boolean(),
});

export const terminalTransitionSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.terminal_transition"),
  generation: positiveInteger,
  claim_id: v.pipe(v.string(), v.regex(uuid)),
  transition_id: v.pipe(v.string(), v.regex(/^[A-Za-z0-9:_-]{8,128}$/)),
  state: v.picklist(["succeeded", "failed", "stopped"]),
  runtime_epoch: v.optional(nonNegativeInteger),
  outcome: v.optional(
    v.strictObject({
      summary: v.optional(v.pipe(v.string(), cpMaxLength(4096))),
      exit_code: v.optional(safeInteger),
      stopped_at: v.optional(v.pipe(v.string(), v.regex(timestamp))),
    }),
  ),
});

export const enrollRequestSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.enroll_request"),
  access_token: v.pipe(v.string(), cpMinLength(64), cpMaxLength(16384)),
  instance_kind: v.picklist(["member", "automation"]),
  hostname: v.pipe(v.string(), cpMinLength(1), cpMaxLength(255)),
  os: v.picklist(["windows", "linux", "darwin"]),
  arch: v.picklist(["amd64", "arm64"]),
  machine_fingerprint: v.pipe(v.string(), v.regex(/^[A-Za-z0-9:_-]{8,256}$/)),
});

export const recallTokenRequestSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.recall_token_request"),
  expires_in_seconds: v.optional(v.pipe(v.number(), v.integer(), v.minValue(60), v.maxValue(43200))),
});

export const authConfigSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.auth_config"),
  authority_url: v.pipe(
    v.string(),
    cpMinLength(1),
    cpMaxLength(512),
    v.regex(/^https:\/\/login[.]microsoftonline[.]com\/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\/v2[.]0$/),
  ),
  client_id: v.pipe(v.string(), v.regex(uuid)),
  tenant_id: v.pipe(v.string(), v.regex(uuid)),
  browser_scopes: v.pipe(
    v.array(v.picklist(["openid", "profile", "email"])),
    v.minLength(1),
    v.maxLength(3),
    v.check((scopes) => new Set(scopes).size === scopes.length, "browser_scopes must be unique"),
  ),
  enroll_scope: v.pipe(
    v.string(),
    cpMaxLength(256),
    v.regex(/^api:\/\/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\/Instance[.]Enroll$/),
  ),
  jwks_url: v.optional(v.pipe(v.string(), cpMaxLength(512), v.regex(/^https:\/\//))),
});

export const authSessionSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.auth_session"),
  expires_at: v.pipe(v.string(), v.regex(timestamp)),
  csrf_token: v.pipe(v.string(), v.regex(/^[A-Za-z0-9_-]{32,128}$/)),
  user: v.strictObject({
    id: v.pipe(v.string(), v.regex(uuid)),
    email: v.optional(v.pipe(v.string(), cpMinLength(3), cpMaxLength(320))),
    display_name: v.pipe(v.string(), cpMinLength(1), cpMaxLength(200)),
  }),
});

export const loginStartResponseSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.login_start_response"),
  state: v.pipe(v.string(), v.regex(/^[A-Za-z0-9_-]{32,128}$/)),
  authorize_url: v.pipe(
    v.string(),
    cpMinLength(1),
    cpMaxLength(2048),
    v.regex(/^https:\/\/login[.]microsoftonline[.]com\//),
  ),
  expires_at: v.pipe(v.string(), v.regex(timestamp)),
});

export const typedEnvelopes = {
  "room-event": roomEventSchema,
  "archive-turn": archiveTurnSchema,
  "terminal-transition": terminalTransitionSchema,
  "enroll-request": enrollRequestSchema,
  "recall-token-request": recallTokenRequestSchema,
  "auth-config": authConfigSchema,
  "auth-session": authSessionSchema,
  "login-start-response": loginStartResponseSchema,
} as const;

export type TypedEnvelopeName = keyof typeof typedEnvelopes;

export type AuthConfig = v.InferOutput<typeof authConfigSchema>;
export type LoginStartResponse = v.InferOutput<typeof loginStartResponseSchema>;
export type AuthSession = v.InferOutput<typeof authSessionSchema>;

export const decodeEnvelope = <Name extends TypedEnvelopeName>(
  name: Name,
  value: unknown,
): v.InferOutput<(typeof typedEnvelopes)[Name]> => {
  const parsed = v.safeParse(typedEnvelopes[name], value);
  if (!parsed.success) {
    throw new Error(`contract_invalid:${name}`);
  }
  return parsed.output as v.InferOutput<(typeof typedEnvelopes)[Name]>;
};
