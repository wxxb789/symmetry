import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model HarnessDriftDrift {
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

model HarnessDriftProvenanceItemValue {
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

model HarnessDriftMergeProposalsItemValue {
  @minLength(1)
  @maxLength(128)
  proposal_id: string;
  @minLength(1)
  @maxLength(128)
  artifact_id: string;
  @minLength(1)
  @maxLength(1024)
  target_path: string;
  state: "pending" | "consented" | "applied" | "superseded";
  preview_sha256: Sha256Hex;
  @minLength(1)
  @maxLength(65536)
  unified_diff: string;
  @maxLength(65536)
  managed_patch: string;
  @pattern("^([0-9a-f]{64}|)$")
  base_content_sha256: string;
  created_at: TimestampNano;
}

@jsonSchema
model HarnessDrift {
  schema_version: "symmetry.v2.harness_drift";
  instance_id: Uuid;
  bundle_revision_id?: (Uuid | null);
  manifest_sha256?: (Sha256Hex | null);
  clean: boolean;
  drift: HarnessDriftDrift;
  @maxItems(128)
  provenance: HarnessDriftProvenanceItemValue[];
  @maxItems(128)
  merge_proposals: HarnessDriftMergeProposalsItemValue[];
  reported_at: TimestampNano;
}
