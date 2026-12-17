import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model GddStageIntentAdmit {
  ...RunFenceFields;
  schema_version?: "symmetry.v2.gdd_intent_admit";
  run_id: Uuid;
}
