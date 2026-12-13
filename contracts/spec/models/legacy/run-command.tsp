import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model RunCommand {
  schema_version: "symmetry.v2.run_command";
  run_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  command_seq: int64;
  kind: "steer" | "abort" | "approve_tool";
  @minValue(1)
  @maxValue(9007199254740991)
  covered_room_seq?: int64;
  @maxProperties(64)
  payload: unknown;
}
