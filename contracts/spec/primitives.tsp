import "@typespec/http";
import "@typespec/json-schema";
using TypeSpec.Http;
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
@format("uuid")
@pattern("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
scalar Uuid extends string;

@jsonSchema
@pattern("^[0-9a-f]{64}$")
scalar Sha256Hex extends string;

@jsonSchema
@pattern("^([0-9a-f]{40}|[0-9a-f]{64})$")
scalar GitOid extends string;

@jsonSchema
@pattern("^([0-9a-f]{40}|[0-9a-f]{64}|)$")
scalar LooseGitOid extends string;

@jsonSchema
@pattern("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}([.][0-9]{1,6})?Z$")
scalar Timestamp extends string;

@jsonSchema
@pattern("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}([.][0-9]{1,9})?Z$")
scalar TimestampNano extends string;

@jsonSchema
@pattern("^2[.][0-9]+[.][0-9]+$")
scalar ProtocolVersion extends string;

@jsonSchema
enum HarnessKind {
  claude_code: "claude_code",
  codex: "codex",
  omp: "omp",
  pi: "pi",
  omo: "omo",
  opencode: "opencode",
  dsh: "dsh",
  antigravity: "antigravity",
  copilot: "copilot",
}

@jsonSchema
enum RetryDisposition {
  never_retry: "never",
  after_refresh: "after_refresh",
  backoff: "backoff",
  reconcile: "reconcile",
}

@jsonSchema
model RunFenceTuple {
  authority: [Uuid, int64, Uuid, int64, string, Uuid];
}

@jsonSchema
model PhoenixFrameTuple {
  frame: [string | null, string | null, string, string, unknown];
}

@jsonSchema
model RunFence {
  run_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  generation: int64;
  claim_id: Uuid;
  @minValue(0)
  @maxValue(9007199254740991)
  runtime_epoch: int64;
  @minLength(1)
  @maxLength(256)
  lease_token: string;
  instance_id: Uuid;
}

@jsonSchema
enum SteerOutcome {
  applied: "applied",
  not_applied_proven: "not_applied_proven",
  unknown_outcome: "unknown",
}

@jsonSchema
model RunFenceFields {
  claim_id: Uuid;
  @minValue(1)
  @maxValue(9007199254740991)
  generation: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  runtime_epoch: int64;
}

@jsonSchema
enum ExecutionMode {
  interactive: "interactive",
  gdd: "gdd",
  trigger: "trigger",
}

model ProtocolHeaders {
  @header("X-Symmetry-Protocol-Version")
  protocol_version: ProtocolVersion;
}

model OptionalProtocolHeaders {
  @header("X-Symmetry-Protocol-Version")
  protocol_version?: ProtocolVersion;
}

model OptionalIdempotencyHeader {
  @header("Idempotency-Key")
  idempotency_key?: string;
}
