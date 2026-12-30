import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model SwitchCompletionFidelityValueLossesValue {
  @minValue(0)
  @maxValue(2147483647)
  encrypted_thinking_stripped: int64;
  @minValue(0)
  @maxValue(2147483647)
  role_flattened: int64;
  @minValue(0)
  @maxValue(2147483647)
  aborted_partial_tool: int64;
  @minValue(0)
  @maxValue(2147483647)
  truncated_tool_output: int64;
  @minValue(0)
  @maxValue(2147483647)
  fallback_constructed_context: int64;
}

model SwitchCompletionFidelityValue {
  converted: boolean;
  installed: boolean;
  loaded: boolean;
  resumed: (boolean | null);
  @minLength(1)
  @maxLength(256)
  seeded_target_session_id: (string | null);
  losses: SwitchCompletionFidelityValueLossesValue;
}

@jsonSchema
model SwitchCompletion {
  schema_version: "symmetry.v2.switch_completion";
  switch_id: Uuid;
  outcome: "completed" | "aborted";
  stop_proof: StopProof;
  fidelity: SwitchCompletionFidelityValue;
  @minLength(1)
  @maxLength(512)
  error?: string;
}
