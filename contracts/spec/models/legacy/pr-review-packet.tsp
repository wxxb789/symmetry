import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model PrReviewPacketFilesItemValue {
  @minLength(1)
  @maxLength(512)
  path: string;
  blob_sha256: Sha256Hex;
  @minValue(0)
  @maxValue(1048576)
  size: int64;
  @maxLength(65536)
  content: string;
}

model PrReviewPacketDocsItemValue {
  @minLength(1)
  @maxLength(512)
  path: string;
  @maxLength(65536)
  content: string;
}

@jsonSchema
model PrReviewPacket {
  schema_version: "symmetry.v2.pr_review_packet";
  packet_id: Uuid;
  provider: "github" | "azure_devops";
  @minLength(3)
  @maxLength(256)
  repository: string;
  @minValue(1)
  @maxValue(9007199254740991)
  pr_number: int64;
  base_oid: GitOid;
  head_oid: GitOid;
  is_draft: boolean;
  @minValue(1)
  @maxValue(9007199254740991)
  trigger_policy_rev: int64;
  @maxLength(262144)
  diff: string;
  @maxItems(200)
  files: PrReviewPacketFilesItemValue[];
  @maxItems(20)
  docs: PrReviewPacketDocsItemValue[];
  @maxLength(8192)
  untrusted_metadata: string;
  files_truncated?: boolean;
  @minValue(0)
  @maxValue(9007199254740991)
  total_changed_files?: int64;
  total_changed_files_unknown?: boolean;
  @minValue(0)
  @maxValue(200)
  scanned_files?: int64;
  @minValue(0)
  @maxValue(200)
  included_files?: int64;
}
