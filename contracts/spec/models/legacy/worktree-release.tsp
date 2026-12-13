import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model WorktreeReleaseStopProofValue {
  wait_stopped: true;
  os_mechanism: "windows_job_object" | "linux_process_group" | "systemd_scope";
  @minLength(1)
  @maxLength(128)
  launch_id: string;
  @minLength(1)
  @maxLength(128)
  receipt_id: string;
}

@jsonSchema
model WorktreeRelease {
  schema_version: "symmetry.v2.worktree_release";
  local_worktree_id: Sha256Hex;
  owner_run_id: Uuid;
  @minLength(1)
  @maxLength(256)
  owner_session_id: string;
  claim_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  generation: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  runtime_epoch: int64;
  @minLength(1)
  @maxLength(128)
  launch_id: string;
  stop_proof: WorktreeReleaseStopProofValue;
}
