import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model HarnessMergeProposalAck {
  schema_version: "symmetry.v2.harness_merge_proposal_ack";
  @minLength(1)
  @maxLength(128)
  proposal_id: string;
  @minLength(1)
  @maxLength(128)
  artifact_id: string;
  state: "pending" | "consented" | "applied" | "superseded";
  preview_sha256?: Sha256Hex;
  updated_at: TimestampNano;
}
