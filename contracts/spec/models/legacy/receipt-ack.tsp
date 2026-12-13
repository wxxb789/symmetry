import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model ReceiptAck {
  kind: "stop_proof" | "external_effect";
  @minLength(1)
  @maxLength(256)
  id: string;
  replayed: boolean;
  outcome: "accepted" | "replayed";
}
