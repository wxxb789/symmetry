import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model TerminalReceipt {
  run_id: Uuid;
  @pattern("^[A-Za-z0-9:_-]{8,128}$")
  transition_id: string;
  state: "succeeded" | "failed" | "stopped";
  replayed: boolean;
  outcome: "accepted" | "replayed";
}
