import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model HarnessProposalConsent {
  schema_version: "symmetry.v2.harness_proposal_consent";
  consent: true;
  instance_id: Uuid;
  proposal_sha256: Sha256Hex;
}
