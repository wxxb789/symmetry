import * as v from "valibot";

const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const timestamp = /^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}([.][0-9]{1,6})?Z$/;
const timestampNano = /^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}([.][0-9]{1,9})?Z$/;
const safeInteger = v.pipe(v.number(), v.integer(), v.minValue(-9007199254740991), v.maxValue(9007199254740991));
const positiveInteger = v.pipe(safeInteger, v.minValue(1));
const nonNegativeInteger = v.pipe(safeInteger, v.minValue(0));
const positiveInt32 = v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(2147483647));

// JSON Schema Draft 7 minLength/maxLength count Unicode code points, not UTF-16 code units.
const cpMinLength = (min: number) =>
  v.check((value: string) => [...value].length >= min, `must be at least ${min} code points`);
const cpMaxLength = (max: number) =>
  v.check((value: string) => [...value].length <= max, `must be at most ${max} code points`);

const sha256 = /^[0-9a-f]{64}$/;
const optionalSha256 = /^([0-9a-f]{64}|)$/;
const gitOid = /^([0-9a-f]{40}|[0-9a-f]{64}|)$/;
const artifactKind = v.picklist(["skill", "rule", "mcp_server", "profile"]);
const artifactFileSchema = v.strictObject({
  path: v.pipe(v.string(), cpMinLength(1), cpMaxLength(1024)),
  mode: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(511)),
  content_base64: v.pipe(
    v.string(),
    cpMinLength(0),
    cpMaxLength(350000),
    v.regex(/^[A-Za-z0-9+/]*={0,2}$/),
  ),
});
const artifactSchema = v.strictObject({
  id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(128)),
  kind: artifactKind,
  scope: v.pipe(v.string(), cpMinLength(1), cpMaxLength(256)),
  target_path: v.pipe(v.string(), cpMinLength(1), cpMaxLength(1024)),
  transport: v.pipe(v.string(), cpMinLength(1), cpMaxLength(64)),
  mixed_config: v.boolean(),
  managed_keys: v.optional(
    v.pipe(v.array(v.pipe(v.string(), cpMinLength(1), cpMaxLength(128))), v.maxLength(64)),
  ),
  credential_references: v.optional(
    v.pipe(
      v.record(v.string(), v.pipe(v.string(), v.regex(uuid))),
      v.check((map) => Object.keys(map).length <= 16, "at most 16 credential references"),
    ),
  ),
  content_sha256: v.pipe(v.string(), v.regex(sha256)),
  files: v.pipe(v.array(artifactFileSchema), v.maxLength(64)),
});
const readOnlySchema = v.strictObject({
  branch: v.optional(v.pipe(v.string(), cpMinLength(0), cpMaxLength(256))),
  head: v.pipe(v.string(), v.regex(gitOid)),
  dirty: v.boolean(),
  changed_paths: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(1000000)),
});
const capabilitiesSchema = v.strictObject({
  start: v.boolean(),
  stream_events: v.boolean(),
  cancel: v.boolean(),
  steer_mode: v.picklist(["native_mid_turn", "next_turn", "unsupported"]),
  resume: v.boolean(),
  readonly_enforcement: v.picklist(["os_sandbox", "tool_flag_only", "none"]),
  local_ccc_target: v.boolean(),
  approval_bridge: v.boolean(),
  usage_reporting: v.picklist(["exact", "tokens_only", "unknown"]),
});
const driftSchema = v.strictObject({
  missing: v.pipe(v.array(v.pipe(v.string(), cpMinLength(1), cpMaxLength(256))), v.maxLength(128)),
  modified: v.pipe(v.array(v.pipe(v.string(), cpMinLength(1), cpMaxLength(256))), v.maxLength(128)),
  untracked: v.pipe(v.array(v.pipe(v.string(), cpMinLength(1), cpMaxLength(256))), v.maxLength(128)),
  pending_approval: v.pipe(
    v.array(v.pipe(v.string(), cpMinLength(1), cpMaxLength(256))),
    v.maxLength(128),
  ),
  merge_required: v.pipe(
    v.array(v.pipe(v.string(), cpMinLength(1), cpMaxLength(256))),
    v.maxLength(128),
  ),
});
const provenanceSchema = v.strictObject({
  artifact_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(128)),
  kind: artifactKind,
  scope: v.pipe(v.string(), cpMinLength(1), cpMaxLength(256)),
  target_path: v.pipe(v.string(), cpMinLength(1), cpMaxLength(1024)),
  bundle_revision_id: v.pipe(v.string(), v.regex(uuid)),
  content_sha256: v.pipe(v.string(), v.regex(sha256)),
  received_at: v.pipe(v.string(), v.regex(timestampNano)),
  summary: v.pipe(v.string(), cpMinLength(1), cpMaxLength(512)),
});
const harnessReportSchema = v.strictObject({
  kind: v.picklist(["claude_code", "codex", "omp", "pi", "omo", "opencode", "dsh", "antigravity"]),
  executable: v.optional(v.pipe(v.string(), cpMinLength(0), cpMaxLength(1024))),
  installed: v.boolean(),
  version: v.optional(v.pipe(v.string(), cpMinLength(0), cpMaxLength(128))),
  version_source: v.picklist(["executable_probe", "unparsed"]),
  capabilities: capabilitiesSchema,
  declared_capabilities: capabilitiesSchema,
  verified: v.strictObject({
    executable_resolved: v.boolean(),
    version_responded: v.boolean(),
    local_ccc_resolved: v.boolean(),
  }),
  limitations: v.optional(
    v.pipe(v.array(v.pipe(v.string(), cpMinLength(1), cpMaxLength(256))), v.maxLength(8)),
  ),
  models: v.pipe(
    v.array(
      v.strictObject({
        id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(64)),
        source: v.pipe(v.string(), cpMinLength(1), cpMaxLength(64)),
      }),
    ),
    v.maxLength(64),
  ),
  model_source: v.picklist(["listed", "not_advertised", "failed"]),
  probe_errors: v.optional(
    v.pipe(
      v.array(
        v.strictObject({
          stage: v.pipe(v.string(), cpMinLength(1), cpMaxLength(32)),
          code: v.pipe(v.string(), cpMinLength(1), cpMaxLength(64)),
          detail: v.optional(v.pipe(v.string(), cpMinLength(0), cpMaxLength(200))),
        }),
      ),
      v.maxLength(8),
    ),
  ),
  probed_at: v.pipe(v.string(), v.regex(timestampNano)),
  probe_timed_out: v.boolean(),
  output_overflow: v.boolean(),
});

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
  runtime_epoch: nonNegativeInteger,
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
  group_revalidation_required: v.optional(v.boolean()),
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

export const harnessBundleSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.harness_bundle"),
  bundle: v.nullable(
    v.strictObject({
      revision_id: v.pipe(v.string(), v.regex(uuid)),
      revision: positiveInteger,
      manifest_sha256: v.pipe(v.string(), v.regex(sha256)),
      git_commit_oid: v.pipe(v.string(), v.regex(gitOid)),
      approved_by_user_id: v.optional(v.nullable(v.pipe(v.string(), v.regex(uuid)))),
      approved_at: v.optional(v.nullable(v.pipe(v.string(), v.regex(timestampNano)))),
      artifacts: v.pipe(v.array(artifactSchema), v.maxLength(64)),
    }),
  ),
});

export const harnessBundlePublishSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.harness_bundle_publish"),
  executable_change_acknowledged: v.boolean(),
  note: v.optional(v.pipe(v.string(), cpMinLength(0), cpMaxLength(500))),
  revision: v.strictObject({
    manifest_sha256: v.pipe(v.string(), v.regex(sha256)),
    git_commit_oid: v.pipe(v.string(), v.regex(gitOid)),
    artifacts: v.pipe(v.array(artifactSchema), v.maxLength(64)),
  }),
});

export const harnessApprovalSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.harness_approval"),
  artifact_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(128)),
  content_sha256: v.pipe(v.string(), v.regex(sha256)),
  executable_change_acknowledged: v.boolean(),
});

export const harnessApprovalsSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.harness_approvals"),
  approvals: v.pipe(
    v.array(
      v.strictObject({
        artifact_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(128)),
        content_sha256: v.pipe(v.string(), v.regex(sha256)),
        approved_by_user_id: v.pipe(v.string(), v.regex(uuid)),
        approved_at: v.pipe(v.string(), v.regex(timestampNano)),
      }),
    ),
    v.maxLength(256),
  ),
});

export const harnessReportEnvelopeSchema = harnessReportSchema;

export const harnessProposalConsentSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.harness_proposal_consent"),
  consent: v.literal(true),
  instance_id: v.pipe(v.string(), v.regex(uuid)),
  proposal_sha256: v.pipe(v.string(), v.regex(sha256)),
});

export const harnessMergeProposalSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.harness_merge_proposal"),
  proposal_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(128)),
  artifact_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(128)),
  target_path: v.pipe(v.string(), cpMinLength(1), cpMaxLength(1024)),
  bundle_revision_id: v.pipe(v.string(), v.regex(uuid)),
  manifest_sha256: v.pipe(v.string(), v.regex(sha256)),
  content_sha256: v.pipe(v.string(), v.regex(sha256)),
  base_content_sha256: v.optional(v.pipe(v.string(), v.regex(optionalSha256))),
  unified_diff: v.pipe(v.string(), cpMinLength(1), cpMaxLength(65536)),
  managed_keys: v.pipe(
    v.array(v.pipe(v.string(), cpMinLength(1), cpMaxLength(128))),
    v.maxLength(64),
  ),
  managed_patch: v.pipe(v.string(), cpMinLength(1), cpMaxLength(65536)),
  preview_sha256: v.pipe(v.string(), v.regex(sha256)),
});

export const harnessMergeProposalAckSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.harness_merge_proposal_ack"),
  proposal_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(128)),
  artifact_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(128)),
  state: v.picklist(["pending", "consented", "applied", "superseded"]),
  preview_sha256: v.optional(v.pipe(v.string(), v.regex(sha256))),
  updated_at: v.pipe(v.string(), v.regex(timestampNano)),
});

export const harnessDriftSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.harness_drift"),
  instance_id: v.pipe(v.string(), v.regex(uuid)),
  bundle_revision_id: v.optional(v.nullable(v.pipe(v.string(), v.regex(uuid)))),
  manifest_sha256: v.optional(v.nullable(v.pipe(v.string(), v.regex(sha256)))),
  clean: v.boolean(),
  drift: driftSchema,
  provenance: v.pipe(v.array(provenanceSchema), v.maxLength(128)),
  merge_proposals: v.pipe(
    v.array(
      v.strictObject({
        proposal_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(128)),
        artifact_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(128)),
        target_path: v.pipe(v.string(), cpMinLength(1), cpMaxLength(1024)),
        state: v.picklist(["pending", "consented", "applied", "superseded"]),
        preview_sha256: v.pipe(v.string(), v.regex(sha256)),
        unified_diff: v.pipe(v.string(), cpMinLength(1), cpMaxLength(65536)),
        managed_patch: v.pipe(v.string(), cpMaxLength(65536)),
        base_content_sha256: v.pipe(v.string(), v.regex(optionalSha256)),
        created_at: v.pipe(v.string(), v.regex(timestampNano)),
      }),
    ),
    v.maxLength(128),
  ),
  reported_at: v.pipe(v.string(), v.regex(timestampNano)),
});

export const harnessTeamCredentialSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.harness_team_credential"),
  name: v.pipe(v.string(), cpMinLength(1), cpMaxLength(128)),
  provider_key: v.pipe(v.string(), v.regex(/^[A-Z][A-Z0-9_]{2,63}$/)),
  value: v.pipe(v.string(), cpMinLength(1), cpMaxLength(8192)),
});

export const worktreeRegistrationSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.worktree_registration"),
  instance_id: v.pipe(v.string(), v.regex(uuid)),
  worktree_id: v.pipe(v.string(), v.regex(sha256)),
  git_dir_fs_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(256)),
  toplevel_fs_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(256)),
  git_common_dir_fs_id: v.optional(v.pipe(v.string(), cpMinLength(0), cpMaxLength(256))),
  toplevel: v.pipe(v.string(), cpMinLength(1), cpMaxLength(1024)),
  git_dir: v.pipe(v.string(), cpMinLength(1), cpMaxLength(1024)),
  display_path: v.optional(v.pipe(v.string(), cpMinLength(0), cpMaxLength(1024))),
  read_only: v.optional(readOnlySchema),
});

export const worktreeAckSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.worktree_ack"),
  instance_id: v.pipe(v.string(), v.regex(uuid)),
  worktree_id: v.optional(v.pipe(v.string(), v.regex(uuid))),
  local_worktree_id: v.pipe(v.string(), v.regex(sha256)),
  owner_run_id: v.optional(v.nullable(v.pipe(v.string(), v.regex(uuid)))),
  owner_session_id: v.optional(v.nullable(v.pipe(v.string(), cpMinLength(0), cpMaxLength(256)))),
  state: v.picklist(["unclaimed", "writer"]),
  lock_version: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)),
  outcome: v.picklist(["created", "updated", "retained", "released"]),
});

export const worktreeClaimSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.worktree_claim"),
  local_worktree_id: v.pipe(v.string(), v.regex(sha256)),
  owner_run_id: v.pipe(v.string(), v.regex(uuid)),
  owner_session_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(256)),
  access_mode: v.literal("writer"),
  claim_id: v.pipe(v.string(), v.regex(uuid)),
  generation: positiveInteger,
  runtime_epoch: nonNegativeInteger,
  launch_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(128)),
  lock_version: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991))),
});

export const worktreeReleaseSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.worktree_release"),
  local_worktree_id: v.pipe(v.string(), v.regex(sha256)),
  owner_run_id: v.pipe(v.string(), v.regex(uuid)),
  owner_session_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(256)),
  claim_id: v.pipe(v.string(), v.regex(uuid)),
  generation: positiveInteger,
  runtime_epoch: nonNegativeInteger,
  launch_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(128)),
  stop_proof: v.strictObject({
    wait_stopped: v.literal(true),
    os_mechanism: v.picklist(["windows_job_object", "linux_process_group", "systemd_scope"]),
    launch_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(128)),
    receipt_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(128)),
  }),
});

export const worktreeHeartbeatSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.worktree_heartbeat"),
  instance_id: v.pipe(v.string(), v.regex(uuid)),
  generated_at: v.pipe(v.string(), v.regex(timestampNano)),
  worktrees: v.pipe(
    v.array(
      v.strictObject({
        local_worktree_id: v.pipe(v.string(), v.regex(sha256)),
        claim: v.strictObject({
          state: v.picklist(["unclaimed", "writer"]),
          owner_run_id: v.optional(v.nullable(v.pipe(v.string(), v.regex(uuid)))),
          owner_session_id: v.optional(
            v.nullable(v.pipe(v.string(), cpMinLength(0), cpMaxLength(256))),
          ),
        }),
        read_only: readOnlySchema,
        reported_at: v.optional(v.pipe(v.string(), v.regex(timestampNano))),
      }),
    ),
    v.maxLength(64),
  ),
  harnesses: v.pipe(v.array(harnessReportSchema), v.maxLength(16)),
  harness: v.strictObject({
    bundle_revision_id: v.optional(v.nullable(v.pipe(v.string(), v.regex(uuid)))),
    manifest_sha256: v.optional(v.nullable(v.pipe(v.string(), v.regex(sha256)))),
    drift: driftSchema,
    pending_merge_proposals: v.pipe(
      v.number(),
      v.integer(),
      v.minValue(0),
      v.maxValue(1000000),
    ),
    provenance: v.optional(v.pipe(v.array(provenanceSchema), v.maxLength(128))),
  }),
});

export const worktreeHeartbeatAckSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.worktree_heartbeat_ack"),
  instance_id: v.pipe(v.string(), v.regex(uuid)),
  accepted_at: v.pipe(v.string(), v.regex(timestampNano)),
  registered_worktrees: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(1000000)),
  bundle: v.nullable(
    v.strictObject({
      revision_id: v.pipe(v.string(), v.regex(uuid)),
      revision: positiveInteger,
      manifest_sha256: v.pipe(v.string(), v.regex(sha256)),
    }),
  ),
});

const nullableUuid = v.nullable(v.pipe(v.string(), v.regex(uuid)));

const quarantinedTombstoneSchema = v.strictObject({
  seq: positiveInteger,
  id: v.pipe(v.string(), v.regex(uuid)),
  kind: v.literal("quarantined_tombstone"),
  redacted_event_id: v.pipe(v.string(), v.regex(uuid)),
  occurred_at: v.pipe(v.string(), v.regex(timestamp)),
});

const workroomTurnSchema = v.strictObject({
  run_id: v.pipe(v.string(), v.regex(uuid)),
  turn_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(256)),
});

const driverSchema = v.nullable(
  v.strictObject({
    user_id: v.pipe(v.string(), v.regex(uuid)),
    revision: positiveInteger,
    execution_mode: v.picklist(["interactive", "gdd", "trigger"]),
    mode_generation: positiveInteger,
  }),
);

const workroomClaimSchema = v.nullable(
  v.strictObject({
    instance_id: v.pipe(v.string(), v.regex(uuid)),
    worktree_id: v.pipe(v.string(), v.regex(uuid)),
    owner_run_id: nullableUuid,
    active_switch_id: nullableUuid,
    fenced_until_stop_of_run_id: nullableUuid,
    lock_version: positiveInteger,
  }),
);

const contractRevisionSchema = v.nullable(
  v.strictObject({
    revision: positiveInt32,
    body: v.pipe(v.string(), cpMaxLength(10000)),
  }),
);

const planItemSchema = v.strictObject({
  item_key: v.pipe(v.string(), cpMinLength(1), cpMaxLength(256)),
  title: v.pipe(v.string(), cpMaxLength(4096)),
  state: v.picklist(["pending", "in_progress", "done", "blocked"]),
  ordinal: nonNegativeInteger,
});

const gddStageSchema = v.nullable(
  v.strictObject({
    stage: v.pipe(v.string(), cpMinLength(1), cpMaxLength(64)),
    state: v.pipe(v.string(), cpMinLength(1), cpMaxLength(64)),
    mode_generation: positiveInteger,
    subject_commit_oid: v.optional(v.nullable(v.pipe(v.string(), v.regex(gitOid)))),
  }),
);

const activeRunSchema = v.strictObject({
  run_id: v.pipe(v.string(), v.regex(uuid)),
  access_mode: v.picklist(["writer", "readonly"]),
  agent_profile: v.optional(v.nullable(v.pipe(v.string(), cpMaxLength(128)))),
  active_turn_id: v.optional(v.nullable(v.pipe(v.string(), cpMaxLength(256)))),
  state: v.pipe(v.string(), cpMinLength(1), cpMaxLength(64)),
});

const pendingApprovalSchema = v.strictObject({
  approval_id: v.pipe(v.string(), v.regex(uuid)),
  run_id: v.pipe(v.string(), v.regex(uuid)),
  turn_id: v.pipe(v.string(), cpMinLength(1), cpMaxLength(256)),
  status: v.pipe(v.string(), cpMinLength(1), cpMaxLength(64)),
  payload: v.record(v.string(), v.unknown()),
  requested_at: v.optional(v.nullable(v.string())),
});

const snapshotDiffSchema = v.nullable(
  v.strictObject({
    branch: v.optional(v.pipe(v.string(), cpMaxLength(256))),
    head: v.pipe(v.string(), v.regex(gitOid)),
    dirty: v.boolean(),
    changed_paths: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(1000000)),
    reported_at: v.optional(v.nullable(v.string())),
    diff_stat: v.optional(v.pipe(v.string(), cpMaxLength(8192))),
    patch_preview: v.optional(v.pipe(v.string(), cpMaxLength(8192))),
  }),
);

const pinnedArtifactSchema = v.strictObject({
  artifact_key: v.pipe(v.string(), cpMinLength(1), cpMaxLength(256)),
  title: v.pipe(v.string(), cpMaxLength(512)),
  kind: v.pipe(v.string(), cpMinLength(1), cpMaxLength(64)),
  uri: v.optional(v.nullable(v.pipe(v.string(), cpMaxLength(2048)))),
  sha256: v.optional(v.nullable(v.pipe(v.string(), v.regex(optionalSha256)))),
});

const joinEventSchema = v.union([roomEventSchema, quarantinedTombstoneSchema]);

const workroomSnapshotSchema = v.strictObject({
  driver: driverSchema,
  worktree_claim: workroomClaimSchema,
  contract_revision: contractRevisionSchema,
  plan: v.pipe(v.array(planItemSchema), v.maxLength(200)),
  gdd_stage: gddStageSchema,
  active_runs: v.optional(v.pipe(v.array(activeRunSchema), v.maxLength(32))),
  pending_approvals: v.optional(v.pipe(v.array(pendingApprovalSchema), v.maxLength(32))),
  diff: v.optional(snapshotDiffSchema),
  artifacts: v.optional(v.pipe(v.array(pinnedArtifactSchema), v.maxLength(100))),
  recent_events: v.pipe(v.array(joinEventSchema), v.maxLength(100)),
  finalized_turns: v.pipe(v.array(workroomTurnSchema), v.maxLength(100)),
  projection_version: v.optional(nonNegativeInteger),
});

const workroomProjectionSchema = v.strictObject({
  projection_version: nonNegativeInteger,
  worktree_claim: workroomClaimSchema,
  active_runs: v.pipe(v.array(activeRunSchema), v.maxLength(32)),
  gdd_stage: gddStageSchema,
  plan: v.pipe(v.array(planItemSchema), v.maxLength(200)),
  diff: v.optional(snapshotDiffSchema),
  pending_approvals: v.pipe(v.array(pendingApprovalSchema), v.maxLength(32)),
});

const joinBase = {
  schema_version: v.literal("symmetry.v2.workroom_join"),
  workroom_id: v.pipe(v.string(), v.regex(uuid)),
  cut_seq: nonNegativeInteger,
  redaction_version: nonNegativeInteger,
  active_turns: v.pipe(v.array(workroomTurnSchema), v.maxLength(256)),
};

export const workroomJoinSchema = v.variant("mode", [
  v.strictObject({
    ...joinBase,
    mode: v.literal("snapshot"),
    snapshot: workroomSnapshotSchema,
  }),
  v.strictObject({
    ...joinBase,
    mode: v.literal("delta"),
    events: v.pipe(v.array(joinEventSchema), v.maxLength(500)),
    projection: v.optional(workroomProjectionSchema),
  }),
]);

const switchLossesSchema = v.strictObject({
  encrypted_thinking_stripped: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(2147483647)),
  role_flattened: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(2147483647)),
  aborted_partial_tool: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(2147483647)),
  truncated_tool_output: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(2147483647)),
  fallback_constructed_context: v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(2147483647)),
});

export const switchCompletionSchema = v.strictObject({
  schema_version: v.literal("symmetry.v2.switch_completion"),
  switch_id: v.pipe(v.string(), v.regex(uuid)),
  worktree_id: v.pipe(v.string(), v.regex(uuid)),
  from_run_id: v.pipe(v.string(), v.regex(uuid)),
  outcome: v.picklist(["completed", "aborted"]),
  stop_proof: v.strictObject({
    wait_stopped: v.literal(true),
    os_mechanism: v.picklist(["windows_job_object", "linux_process_group", "systemd_scope"]),
    launch_id: v.optional(v.pipe(v.string(), cpMinLength(1), cpMaxLength(128))),
    receipt_id: v.optional(v.pipe(v.string(), cpMinLength(1), cpMaxLength(128))),
    owner_session_id: v.optional(v.pipe(v.string(), cpMinLength(1), cpMaxLength(256))),
    claim_id: v.optional(v.pipe(v.string(), v.regex(uuid))),
    generation: v.optional(v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991))),
    runtime_epoch: v.optional(v.pipe(v.number(), v.integer(), v.minValue(0), v.maxValue(9007199254740991))),
  }),
  fidelity: v.strictObject({
    converted: v.boolean(),
    installed: v.boolean(),
    loaded: v.boolean(),
    resumed: v.nullable(v.boolean()),
    seeded_target_session_id: v.nullable(v.pipe(v.string(), cpMinLength(1), cpMaxLength(256))),
    losses: switchLossesSchema,
  }),
  error: v.optional(v.pipe(v.string(), cpMinLength(1), cpMaxLength(512))),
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
  "harness-bundle": harnessBundleSchema,
  "harness-bundle-publish": harnessBundlePublishSchema,
  "harness-approval": harnessApprovalSchema,
  "harness-approvals": harnessApprovalsSchema,
  "harness-report": harnessReportEnvelopeSchema,
  "harness-drift": harnessDriftSchema,
  "harness-merge-proposal": harnessMergeProposalSchema,
  "harness-merge-proposal-ack": harnessMergeProposalAckSchema,
  "harness-proposal-consent": harnessProposalConsentSchema,
  "harness-team-credential": harnessTeamCredentialSchema,
  "worktree-registration": worktreeRegistrationSchema,
  "worktree-ack": worktreeAckSchema,
  "worktree-claim": worktreeClaimSchema,
  "worktree-release": worktreeReleaseSchema,
  "worktree-heartbeat": worktreeHeartbeatSchema,
  "worktree-heartbeat-ack": worktreeHeartbeatAckSchema,
  "workroom-join": workroomJoinSchema,
  "switch-completion": switchCompletionSchema,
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
