import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model WorktreeHeartbeatWorktreeStateClaimValue {
  state: "unclaimed" | "writer";
  owner_run_id?: (Uuid | null);
  @minLength(0)
  @maxLength(256)
  owner_session_id?: (string | null);
}

model WorktreeHeartbeatReadOnly {
  @minLength(0)
  @maxLength(256)
  branch?: string;
  head: LooseGitOid;
  dirty: boolean;
  @minValue(0)
  @maxValue(1000000)
  changed_paths: int64;
}

model WorktreeHeartbeatWorktreeState {
  local_worktree_id: Sha256Hex;
  claim: WorktreeHeartbeatWorktreeStateClaimValue;
  read_only: WorktreeHeartbeatReadOnly;
  reported_at?: TimestampNano;
}

model WorktreeHeartbeatCapabilities {
  start: boolean;
  stream_events: boolean;
  cancel: boolean;
  steer_mode: "native_mid_turn" | "next_turn" | "unsupported";
  resume: boolean;
  readonly_enforcement: "os_sandbox" | "tool_flag_only" | "none";
  local_ccc_target: boolean;
  approval_bridge: boolean;
  usage_reporting: "exact" | "tokens_only" | "unknown";
}

model WorktreeHeartbeatHarnessReportVerifiedValue {
  executable_resolved: boolean;
  version_responded: boolean;
  local_ccc_resolved: boolean;
}

model WorktreeHeartbeatHarnessReportModelsItemValue {
  @minLength(1)
  @maxLength(64)
  id: string;
  @minLength(1)
  @maxLength(64)
  source: string;
}

model WorktreeHeartbeatHarnessReportProbeErrorsItemValue {
  @minLength(1)
  @maxLength(32)
  stage: string;
  @minLength(1)
  @maxLength(64)
  code: string;
  @minLength(0)
  @maxLength(200)
  detail?: string;
}

model WorktreeHeartbeatHarnessReport {
  kind: HarnessKind;
  @minLength(0)
  @maxLength(1024)
  executable?: string;
  installed: boolean;
  @minLength(0)
  @maxLength(128)
  version?: string;
  version_source: "executable_probe" | "unparsed";
  capabilities: WorktreeHeartbeatCapabilities;
  declared_capabilities: WorktreeHeartbeatCapabilities;
  verified: WorktreeHeartbeatHarnessReportVerifiedValue;
  @maxItems(8)
  limitations?: string[];
  @maxItems(64)
  models: WorktreeHeartbeatHarnessReportModelsItemValue[];
  model_source: "listed" | "not_advertised" | "failed";
  @maxItems(8)
  probe_errors?: WorktreeHeartbeatHarnessReportProbeErrorsItemValue[];
  probed_at: TimestampNano;
  probe_timed_out: boolean;
  output_overflow: boolean;
}

model WorktreeHeartbeatDrift {
  @maxItems(128)
  missing: string[];
  @maxItems(128)
  modified: string[];
  @maxItems(128)
  untracked: string[];
  @maxItems(128)
  pending_approval: string[];
  @maxItems(128)
  merge_required: string[];
}

model WorktreeHeartbeatProvenance {
  @minLength(1)
  @maxLength(128)
  artifact_id: string;
  kind: "skill" | "rule" | "mcp_server" | "profile";
  @minLength(1)
  @maxLength(256)
  scope: string;
  @minLength(1)
  @maxLength(1024)
  target_path: string;
  bundle_revision_id: Uuid;
  content_sha256: Sha256Hex;
  received_at: TimestampNano;
  @minLength(1)
  @maxLength(512)
  summary: string;
}

model WorktreeHeartbeatHarnessProjection {
  bundle_revision_id?: (Uuid | null);
  manifest_sha256?: (Sha256Hex | null);
  drift: WorktreeHeartbeatDrift;
  @minValue(0)
  @maxValue(1000000)
  pending_merge_proposals: int64;
  @maxItems(128)
  provenance?: WorktreeHeartbeatProvenance[];
}

@jsonSchema
model WorktreeHeartbeat {
  schema_version: "symmetry.v2.worktree_heartbeat";
  instance_id: Uuid;
  generated_at: TimestampNano;
  @maxItems(64)
  worktrees: WorktreeHeartbeatWorktreeState[];
  @maxItems(16)
  harnesses: WorktreeHeartbeatHarnessReport[];
  harness: WorktreeHeartbeatHarnessProjection;
}
