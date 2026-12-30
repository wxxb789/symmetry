import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model WorktreeRelease {
  schema_version: "symmetry.v2.worktree_release";
  local_worktree_id: Sha256Hex;
  stop_proof: StopProof;
}

@jsonSchema
model NoLaunchStop {
  schema_version: "symmetry.v2.no_launch_stop";
  local_worktree_id: Sha256Hex;
  run_id: Uuid;
  claim_id: Uuid;
}
