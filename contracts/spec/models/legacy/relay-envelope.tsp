import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model RelayEnvelopeConsentValue {
  approved_by: Uuid;
  approved_at: Timestamp;
}

@jsonSchema
model RelayEnvelope {
  schema_version: "symmetry.v2.relay_envelope";
  relay_id: Uuid;
  workroom_id: Uuid;
  candidate_oid: GitOid;
  destination: "github" | "azure_devops";
  @minValue(0)
  @maxValue(5000)
  file_count: int64;
  expires_at: Timestamp;
  consent: RelayEnvelopeConsentValue;
}
