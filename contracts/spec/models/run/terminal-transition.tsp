import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model TerminalTransitionOutcomeValue {
  @maxLength(4096)
  summary?: string;
  @minValue(-9007199254740991)
  @maxValue(9007199254740991)
  exit_code?: int64;
  stopped_at?: Timestamp;
}

@jsonSchema
model TerminalTransition {
  schema_version: "symmetry.v2.terminal_transition";
  claim_id: Uuid;
  @pattern("^[A-Za-z0-9:_-]{8,128}$")
  transition_id: string;
  state: "succeeded" | "failed" | "stopped";
  outcome?: TerminalTransitionOutcomeValue;
}
