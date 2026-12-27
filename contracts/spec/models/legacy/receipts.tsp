import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@maxLength(128)
scalar ReceiptLossNote extends string;

model SwitchReceiptFidelity {
  converted: boolean;
  installed: boolean;
  loaded: boolean;
  resumed?: boolean | null;
  @minLength(1)
  @maxLength(256)
  seeded_target_session_id?: string;
  @maxItems(32)
  losses: ReceiptLossNote[];
}

model SwitchReceipt {
  schema_version: "symmetry.v2.switch_receipt";
  switch_id: Uuid;
  stop_proof: StopProof;
  fidelity: SwitchReceiptFidelity;
}

model GddStageReceipt {
  schema_version: "symmetry.v2.gdd_stage_receipt";
  task_id: Uuid;
  stage: "implement" | "simplify" | "review" | "gates" | "publish";
  subject_commit_oid: GitOid;
  state:
    | "succeeded"
    | "already_issued"
    | "potentially_issued"
    | "aborted_before_send"
    | "failed"
    | "unknown_needs_readback";
  @pattern("^[A-Za-z0-9:_-]{8,256}$")
  action_key: string;
  @maxProperties(64)
  remote_receipt?: unknown;
}

@jsonSchema
union Receipts {
  switch_receipt: SwitchReceipt;
  gdd_stage_receipt: GddStageReceipt;
}

@jsonSchema
union GddEffectReceipt {
  gdd_publication_result: GddPublicationResult;
  gdd_stage_receipt: GddStageReceipt;
}
