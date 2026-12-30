import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model PrReviewResultFindingsItemValue {
  @minLength(1)
  @maxLength(512)
  path: string;
  @minValue(1)
  @maxValue(9007199254740991)
  line: int64;
  severity: "info" | "low" | "medium" | "high" | "critical";
  @minLength(1)
  @maxLength(4096)
  body: string;
}

@jsonSchema
model PrReviewResult {
  schema_version: "symmetry.v2.pr_review_result";
  packet_id: Uuid;
  @minLength(1)
  @maxLength(16384)
  summary_markdown: string;
  @maxItems(100)
  findings: PrReviewResultFindingsItemValue[];
}
