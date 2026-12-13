import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model HarnessReportCapabilities {
  start: boolean;
  stream_events: boolean;
  cancel: boolean;
  steer_mode: "native_mid_turn" | "next_turn" | "unsupported";
  resume: boolean;
  readonly_enforcement: "os_sandbox" | "tool_flag_only" | "none";
  local_ccc_target: boolean;
  approval_bridge: boolean;
  usage_reporting: "exact" | "tokens_only" | "unknown";
}

model HarnessReportVerifiedValue {
  executable_resolved: boolean;
  version_responded: boolean;
  local_ccc_resolved: boolean;
}

model HarnessReportModelsItemValue {
  @minLength(1)
  @maxLength(64)
  id: string;
  @minLength(1)
  @maxLength(64)
  source: string;
}

model HarnessReportProbeErrorsItemValue {
  @minLength(1)
  @maxLength(32)
  stage: string;
  @minLength(1)
  @maxLength(64)
  code: string;
  @minLength(0)
  @maxLength(200)
  detail?: string;
}

@jsonSchema
model HarnessReport {
  kind: HarnessKind;
  @minLength(0)
  @maxLength(1024)
  executable?: string;
  installed: boolean;
  @minLength(0)
  @maxLength(128)
  version?: string;
  version_source: "executable_probe" | "unparsed";
  capabilities: HarnessReportCapabilities;
  declared_capabilities: HarnessReportCapabilities;
  verified: HarnessReportVerifiedValue;
  @maxItems(8)
  limitations?: string[];
  @maxItems(64)
  models: HarnessReportModelsItemValue[];
  model_source: "listed" | "not_advertised" | "failed";
  @maxItems(8)
  probe_errors?: HarnessReportProbeErrorsItemValue[];
  probed_at: TimestampNano;
  probe_timed_out: boolean;
  output_overflow: boolean;
}
