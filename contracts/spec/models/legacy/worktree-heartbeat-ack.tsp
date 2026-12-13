import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model WorktreeHeartbeatAckBundleValue {
  revision_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  revision: int64;
  manifest_sha256: Sha256Hex;
}

@jsonSchema
model WorktreeHeartbeatAck {
  schema_version: "symmetry.v2.worktree_heartbeat_ack";
  instance_id: Uuid;
  team_id?: Uuid;
  accepted_at: TimestampNano;
  @minValue(0)
  @maxValue(1000000)
  registered_worktrees: int64;
  bundle: (WorktreeHeartbeatAckBundleValue | null);
}
