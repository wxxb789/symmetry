import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model WorktreeAck {
  schema_version: "symmetry.v2.worktree_ack";
  instance_id: Uuid;
  worktree_id?: Uuid;
  local_worktree_id: Sha256Hex;
  owner_run_id?: (Uuid | null);
  state: "unclaimed" | "writer";
  @minValue(1)
  @maxValue(9007199254740991)
  lock_version: int64;
  outcome: "created" | "updated" | "retained" | "released";
}
