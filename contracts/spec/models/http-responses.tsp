import "@typespec/json-schema";

using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

// Closed response bodies for every HTTP operation whose payload is not already modelled by a
// legacy DTO. Each model mirrors exactly what the Elixir control plane writes onto the wire, so
// `SymmetryControlWeb.Protocol.json/3` can assert every `:test` response against its operation.

// ---------------------------------------------------------------- health

@jsonSchema
model HealthStatus {
  status: "ok" | "ready" | "unavailable";
  @minLength(1)
  @maxLength(64)
  version: string;
}

// ---------------------------------------------------------------- webhooks

@jsonSchema
model WebhookAck {
  @minLength(1)
  @maxLength(256)
  delivery_id: string;
  @maxLength(256)
  request_id?: (string | null);
  @minLength(1)
  @maxLength(64)
  provider?: string;
  status: "accepted" | "duplicate" | "ignored";
  duplicate?: boolean;
}
