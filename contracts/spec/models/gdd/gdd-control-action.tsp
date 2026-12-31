import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model GddControlAction {
  schema_version: "symmetry.v2.gdd_control_action";
  action: "pause_take_over" | "resume_gdd";
  @minValue(1)
  @maxValue(9007199254740991)
  expected_driver_revision: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  expected_mode_generation: int64;
  @minLength(1)
  @maxLength(255)
  base_branch?: string;
  @maxItems(200)
  consented_paths?: string[];
  @minLength(1)
  @maxLength(128)
  client_command_id?: string;
}
